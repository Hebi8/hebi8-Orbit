package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	_ "github.com/ncruces/go-sqlite3/driver"
	"github.com/oklog/ulid/v2"
)

var (
	ErrNotFound      = errors.New("not found")
	ErrInvalidInput  = errors.New("invalid input")
	ErrConflict      = errors.New("conflict")
	ErrForbidden     = errors.New("forbidden")
	ErrMailboxClosed = errors.New("mailbox is closed")
)

// WakeSignalHub broadcasts wake-queue updates per host_id with zero missed signals.
// Callers MUST obtain WaitCh(hostID) before querying SQLite so any concurrent commit
// closes the held channel.
type WakeSignalHub struct {
	mu    sync.Mutex
	hosts map[string]chan struct{}
}

func NewWakeSignalHub() *WakeSignalHub {
	return &WakeSignalHub{
		hosts: make(map[string]chan struct{}),
	}
}

func (h *WakeSignalHub) WaitCh(hostID string) <-chan struct{} {
	h.mu.Lock()
	defer h.mu.Unlock()
	ch, ok := h.hosts[hostID]
	if !ok {
		ch = make(chan struct{})
		h.hosts[hostID] = ch
	}
	return ch
}

func (h *WakeSignalHub) Notify(hostID string) {
	if hostID == "" {
		return
	}
	h.mu.Lock()
	ch, ok := h.hosts[hostID]
	if ok {
		close(ch)
		h.hosts[hostID] = make(chan struct{})
	}
	h.mu.Unlock()
}

// Store owns the single-writer SQLite WAL pool (MaxOpenConns=1, _txlock=immediate)
// and an independent read-only pool (mode=ro, query_only(1)).
type Store struct {
	path        string
	rw          *sql.DB
	ro          *sql.DB
	wakeSignals *WakeSignalHub

	clockMu sync.RWMutex
	nowFn   func() time.Time

	schedNotifyMu sync.Mutex
	schedNotify   chan struct{}

	rssNotifyMu sync.Mutex
	rssNotify   chan struct{}

	changeMu   sync.Mutex
	changeCh   chan struct{}
	busSeq     atomic.Int64
	txBusSeqMu sync.Mutex
	txBusSeq   map[*sql.Tx]int64
}

// Open initializes (or opens) the SQLite WAL database at dbPath.
func Open(ctx context.Context, dbPath string) (*Store, error) {
	absPath, err := filepath.Abs(dbPath)
	if err != nil {
		return nil, fmt.Errorf("resolve db path: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(absPath), 0o700); err != nil {
		return nil, fmt.Errorf("create db parent dir: %w", err)
	}

	rwDSN := buildFileURI(absPath, map[string]string{
		"_txlock": "immediate",
	}, []string{
		"busy_timeout(5000)",
		"journal_mode(WAL)",
		"synchronous(NORMAL)",
		"foreign_keys(ON)",
		"temp_store(MEMORY)",
		"cache_size(-16000)",
	})

	rw, err := sql.Open("sqlite3", rwDSN)
	if err != nil {
		return nil, fmt.Errorf("open write sqlite pool: %w", err)
	}
	rw.SetMaxOpenConns(1)
	rw.SetMaxIdleConns(1)

	if err := rw.PingContext(ctx); err != nil {
		_ = rw.Close()
		return nil, fmt.Errorf("ping write sqlite pool: %w", err)
	}

	if _, err := rw.ExecContext(ctx, `
		PRAGMA journal_mode = WAL;
		PRAGMA synchronous = NORMAL;
		PRAGMA foreign_keys = ON;
		PRAGMA busy_timeout = 5000;
		PRAGMA temp_store = MEMORY;
		PRAGMA cache_size = -16000;
	`); err != nil {
		_ = rw.Close()
		return nil, fmt.Errorf("apply write pragmas: %w", err)
	}

	if err := applySchema(ctx, rw); err != nil {
		_ = rw.Close()
		return nil, fmt.Errorf("apply schema: %w", err)
	}

	roDSN := buildFileURI(absPath, map[string]string{
		"mode": "ro",
	}, []string{
		"busy_timeout(5000)",
		"query_only(1)",
		"foreign_keys(ON)",
		"temp_store(MEMORY)",
		"cache_size(-16000)",
	})

	ro, err := sql.Open("sqlite3", roDSN)
	if err != nil {
		_ = rw.Close()
		return nil, fmt.Errorf("open read sqlite pool: %w", err)
	}
	ro.SetMaxOpenConns(4)
	ro.SetMaxIdleConns(2)

	if err := ro.PingContext(ctx); err != nil {
		_ = ro.Close()
		_ = rw.Close()
		return nil, fmt.Errorf("ping read sqlite pool: %w", err)
	}

	var initialBusSeq int64
	_ = rw.QueryRowContext(ctx, `SELECT CAST(value AS INTEGER) FROM meta WHERE key = 'bus_seq'`).Scan(&initialBusSeq)

	st := &Store{
		path:        absPath,
		rw:          rw,
		ro:          ro,
		wakeSignals: NewWakeSignalHub(),
		nowFn:       time.Now,
		schedNotify: make(chan struct{}, 1),
		rssNotify:   make(chan struct{}, 1),
		changeCh:    make(chan struct{}),
		txBusSeq:    make(map[*sql.Tx]int64),
	}
	st.busSeq.Store(initialBusSeq)
	return st, nil
}

// buildFileURI builds a SQLite file: URI without an authority section ("file:<escaped-path>?...").
// Passing no "//" authority ensures ncruces/go-sqlite3 (WASM SQLite) preserves Windows drive paths
// ("C:/orbit/bus.db" without injecting a leading "/C:/...") while host-separator conversion via
// filepath.ToSlash preserves valid literal backslashes inside Unix directory names (percent-encoded as %5C).
func buildFileURI(rawPath string, params map[string]string, pragmas []string) string {
	return buildFileURIForSeparator(rawPath, filepath.Separator, params, pragmas)
}

func buildFileURIForSeparator(rawPath string, sep rune, params map[string]string, pragmas []string) string {
	slashed := rawPath
	if sep == '\\' {
		slashed = strings.ReplaceAll(rawPath, "\\", "/")
	}
	var escapedPath string
	if strings.HasPrefix(slashed, "/") {
		// Prevent leading "//" from being parsed as a URI authority host.
		trimmed := "/" + strings.TrimLeft(slashed, "/")
		escapedPath = (&url.URL{Path: trimmed}).EscapedPath()
	} else {
		// Relative or Windows drive path ("C:/orbit/bus.db"): escape via temporary leading "/"
		// and strip it so WASM SQLite does not prepend "/" onto "C:/...".
		escapedPath = strings.TrimPrefix((&url.URL{Path: "/" + slashed}).EscapedPath(), "/")
	}
	q := url.Values{}
	for k, v := range params {
		q.Set(k, v)
	}
	for _, p := range pragmas {
		q.Add("_pragma", p)
	}
	if encoded := q.Encode(); encoded != "" {
		return "file:" + escapedPath + "?" + encoded
	}
	return "file:" + escapedPath
}

func applySchema(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, SchemaDDL); err != nil {
		return err
	}
	if err := ensureColumnTx(ctx, tx, "wake_tickets", "lease_seq", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		return err
	}
	now := time.Now().UnixMilli()
	if _, err := tx.ExecContext(ctx, `
		INSERT OR IGNORE INTO schema_migrations (version, applied_at) VALUES (1, ?)
	`, now); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT OR IGNORE INTO meta (key, value) VALUES ('bus_seq', '0')
	`); err != nil {
		return err
	}
	return tx.Commit()
}

func ensureColumnTx(ctx context.Context, tx *sql.Tx, table, column, colDef string) error {
	rows, err := tx.QueryContext(ctx, fmt.Sprintf(`PRAGMA table_info(%s)`, table))
	if err != nil {
		return fmt.Errorf("pragma table_info(%s): %w", table, err)
	}
	found := false
	for rows.Next() {
		var cid int
		var name, colType string
		var notNull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk); err != nil {
			rows.Close()
			return err
		}
		if name == column {
			found = true
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	if !found {
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`ALTER TABLE %s ADD COLUMN %s %s`, table, column, colDef)); err != nil {
			return fmt.Errorf("alter table %s add column %s: %w", table, column, err)
		}
	}
	return nil
}

// Close closes the read-only and read-write SQLite pools cleanly.
func (s *Store) Close() error {
	var err1, err2 error
	if s.ro != nil {
		err1 = s.ro.Close()
	}
	if s.rw != nil {
		err2 = s.rw.Close()
	}
	return errors.Join(err1, err2)
}

func (s *Store) Path() string                 { return s.path }
func (s *Store) WriteDB() *sql.DB             { return s.rw }
func (s *Store) ReadDB() *sql.DB              { return s.ro }
func (s *Store) WakeSignals() *WakeSignalHub     { return s.wakeSignals }
func (s *Store) ScheduleNotify() <-chan struct{} { return s.schedNotify }
func (s *Store) RSSNotify() <-chan struct{}      { return s.rssNotify }
func (s *Store) NotifyScheduleChanged()          { s.notifyScheduleChanged() }
func (s *Store) NotifyRSSChanged()               { s.notifyRSSChanged() }

// CurrentBusSeq returns the latest committed monotonic meta.bus_seq high-water mark.
func (s *Store) CurrentBusSeq(_ context.Context) (int64, error) {
	return s.busSeq.Load(), nil
}

// ChangeWaitCh returns a broadcast channel that is closed on the next committed
// bus_seq increment. Callers MUST acquire ChangeWaitCh before checking CurrentBusSeq
// so no concurrent commit can be missed.
func (s *Store) ChangeWaitCh() <-chan struct{} {
	s.changeMu.Lock()
	ch := s.changeCh
	s.changeMu.Unlock()
	return ch
}

func (s *Store) notifyBusChanged() {
	s.changeMu.Lock()
	close(s.changeCh)
	s.changeCh = make(chan struct{})
	s.changeMu.Unlock()
}

func (s *Store) advanceBusSeq(seq int64) {
	for {
		cur := s.busSeq.Load()
		if seq <= cur {
			return
		}
		if s.busSeq.CompareAndSwap(cur, seq) {
			return
		}
	}
}

// bumpBusSeqTx atomically increments meta.bus_seq inside the active write transaction.
// WithWriteTx publishes the new sequence and notifies ChangeWaitCh listeners only after Commit succeeds.
func (s *Store) bumpBusSeqTx(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO meta (key, value) VALUES ('bus_seq', '1')
		ON CONFLICT(key) DO UPDATE SET value = CAST(CAST(value AS INTEGER) + 1 AS TEXT)
	`); err != nil {
		return err
	}
	var newSeq int64
	if err := tx.QueryRowContext(ctx, `SELECT CAST(value AS INTEGER) FROM meta WHERE key = 'bus_seq'`).Scan(&newSeq); err != nil {
		return err
	}
	s.txBusSeqMu.Lock()
	if s.txBusSeq == nil {
		s.txBusSeq = make(map[*sql.Tx]int64)
	}
	if newSeq > s.txBusSeq[tx] {
		s.txBusSeq[tx] = newSeq
	}
	s.txBusSeqMu.Unlock()
	return nil
}

func (s *Store) notifyScheduleChanged() {
	s.schedNotifyMu.Lock()
	defer s.schedNotifyMu.Unlock()
	select {
	case s.schedNotify <- struct{}{}:
	default:
	}
}

func (s *Store) notifyRSSChanged() {
	s.rssNotifyMu.Lock()
	defer s.rssNotifyMu.Unlock()
	select {
	case s.rssNotify <- struct{}{}:
	default:
	}
}

// SetClock overrides the wall clock used by Store (for deterministic tests).
func (s *Store) SetClock(fn func() time.Time) {
	s.clockMu.Lock()
	if fn == nil {
		s.nowFn = time.Now
	} else {
		s.nowFn = fn
	}
	s.clockMu.Unlock()
}

func (s *Store) now() time.Time {
	s.clockMu.RLock()
	fn := s.nowFn
	s.clockMu.RUnlock()
	return fn()
}

func (s *Store) nowMs() int64 {
	return s.now().UnixMilli()
}

// HealthCheck actively probes both the single-writer RW pool and the RO pool with SELECT 1.
func (s *Store) HealthCheck(ctx context.Context) error {
	var rwOne int
	if err := s.rw.QueryRowContext(ctx, `SELECT 1`).Scan(&rwOne); err != nil {
		return fmt.Errorf("rw pool health check failed: %w", err)
	}
	if rwOne != 1 {
		return fmt.Errorf("rw pool unexpected probe value: %d", rwOne)
	}
	var roOne int
	if err := s.ro.QueryRowContext(ctx, `SELECT 1`).Scan(&roOne); err != nil {
		return fmt.Errorf("ro pool health check failed: %w", err)
	}
	if roOne != 1 {
		return fmt.Errorf("ro pool unexpected probe value: %d", roOne)
	}
	return nil
}

// Snapshot writes a consistent, standalone, WAL-free SQLite snapshot to destPath via VACUUM INTO.
// Executing directly on the single-writer pool (MaxOpenConns=1) serializes cleanly with concurrent writers.
func (s *Store) Snapshot(ctx context.Context, destPath string) (int64, error) {
	destPath = strings.TrimSpace(destPath)
	if destPath == "" {
		return 0, fmt.Errorf("%w: dest_path is required", ErrInvalidInput)
	}
	absDest, err := filepath.Abs(destPath)
	if err != nil {
		return 0, fmt.Errorf("%w: resolve dest_path: %v", ErrInvalidInput, err)
	}
	if absDest == s.path {
		return 0, fmt.Errorf("%w: dest_path must differ from live db path", ErrInvalidInput)
	}
	if err := os.MkdirAll(filepath.Dir(absDest), 0o700); err != nil {
		return 0, fmt.Errorf("create snapshot parent dir: %w", err)
	}
	if err := os.Remove(absDest); err != nil && !errors.Is(err, os.ErrNotExist) {
		return 0, fmt.Errorf("remove existing snapshot target: %w", err)
	}
	if _, err := s.rw.ExecContext(ctx, `VACUUM INTO ?`, absDest); err != nil {
		_ = os.Remove(absDest)
		return 0, fmt.Errorf("vacuum into snapshot: %w", err)
	}
	fi, err := os.Stat(absDest)
	if err != nil {
		return 0, err
	}
	return fi.Size(), nil
}

// WithWriteTx runs fn inside a single-writer BEGIN IMMEDIATE transaction.
func (s *Store) WithWriteTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	tx, err := s.rw.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() {
		tx.Rollback()
		s.txBusSeqMu.Lock()
		delete(s.txBusSeq, tx)
		s.txBusSeqMu.Unlock()
	}()
	if err := fn(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.txBusSeqMu.Lock()
	seq := s.txBusSeq[tx]
	delete(s.txBusSeq, tx)
	s.txBusSeqMu.Unlock()
	if seq > 0 {
		s.advanceBusSeq(seq)
		s.notifyBusChanged()
	}
	return nil
}

// WithReadTx runs fn inside a consistent read-only snapshot transaction.
func (s *Store) WithReadTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	tx, err := s.ro.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	return fn(tx)
}

func newULID() string {
	return ulid.Make().String()
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
