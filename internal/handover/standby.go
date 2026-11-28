package handover

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
)

// Standby serves only a generation-bound database health probe until the target
// runner atomically publishes this generation. No public mutations reach next.
type Standby struct {
	Dir, Pointer, DiscoveryID string
	DB                        *sql.DB
}

func (g Standby) Active() bool {
	if g.Pointer == "" {
		return true
	}
	b, err := os.ReadFile(g.Pointer)
	return err == nil && string(b) == g.Dir
}
func (g Standby) Handler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if g.Pointer != "" && r.Method == "POST" && r.URL.Path == "/api/network/handover/commit/"+filepath.Base(g.Dir) {
			g.commit(w, r)
			return
		}
		if g.Pointer != "" && r.Method == "GET" && r.URL.Path == "/api/health" {
			var n int
			if err := g.DB.QueryRowContext(r.Context(), "SELECT count(*) FROM schema_migrations").Scan(&n); err != nil || n == 0 {
				http.Error(w, "database unavailable", 503)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "service": "hebi8-orbit-hub", "discoveryId": g.DiscoveryID, "active": g.Active(), "handoverId": filepath.Base(g.Dir)})
			return
		}
		if !g.Active() {
			http.Error(w, "standby", 503)
			return
		}
		next.ServeHTTP(w, r)
	})
}
func IsRetired(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, Retired))
	return !os.IsNotExist(err)
}
