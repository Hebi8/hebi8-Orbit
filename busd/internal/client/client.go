package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Hebi8/hebi8-Orbit/busd/internal/model"
)

const (
	EnvBusSock    = "ORBIT_BUS_SOCK"
	EnvBusURL     = "ORBIT_BUS_URL"
	EnvBusToken   = "ORBIT_BUS_TOKEN"
	EnvBusMailbox = "ORBIT_BUS_MAILBOX"
)

// DefaultDataDir returns ~/.local/share/hebi8-orbit/busd.
func DefaultDataDir() string {
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return filepath.Join(".", "busd-data")
	}
	return filepath.Join(home, ".local", "share", "hebi8-orbit", "busd")
}

// DefaultDBPath returns ~/.local/share/hebi8-orbit/busd/bus.db.
func DefaultDBPath() string {
	return filepath.Join(DefaultDataDir(), "bus.db")
}

// DefaultSocketPath returns ~/.local/share/hebi8-orbit/busd/busd.sock.
func DefaultSocketPath() string {
	return filepath.Join(DefaultDataDir(), "busd.sock")
}

// ExpandPath expands leading ~/ to the user's home directory.
func ExpandPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			if p == "~" {
				return home
			}
			return filepath.Join(home, p[2:])
		}
	}
	return p
}

// Config selects either Unix socket or HTTP URL transport for Client.
type Config struct {
	SocketPath string
	BaseURL    string
	Token      string
	Timeout    time.Duration
}

// ResolveConfigFromEnv merges explicit overrides with ORBIT_BUS_* environment variables.
func ResolveConfigFromEnv(socketOverride, urlOverride, tokenOverride string, timeout time.Duration) Config {
	cfg := Config{
		Token:   strings.TrimSpace(tokenOverride),
		Timeout: timeout,
	}
	if cfg.Token == "" {
		cfg.Token = strings.TrimSpace(os.Getenv(EnvBusToken))
	}

	sock := strings.TrimSpace(socketOverride)
	baseURL := strings.TrimSpace(urlOverride)

	switch {
	case baseURL != "":
		cfg.BaseURL = strings.TrimRight(baseURL, "/")
	case sock != "":
		cfg.SocketPath = ExpandPath(sock)
	case strings.TrimSpace(os.Getenv(EnvBusURL)) != "":
		cfg.BaseURL = strings.TrimRight(strings.TrimSpace(os.Getenv(EnvBusURL)), "/")
	case strings.TrimSpace(os.Getenv(EnvBusSock)) != "":
		cfg.SocketPath = ExpandPath(os.Getenv(EnvBusSock))
	default:
		cfg.SocketPath = DefaultSocketPath()
	}
	return cfg
}

// Client talks to h8o-busd over Unix domain socket or HTTP with optional Bearer token.
type Client struct {
	baseURL    string
	token      string
	httpClient *http.Client
}

// New creates a new busd Client.
func New(cfg Config) *Client {
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 35 * time.Second
	}

	if strings.TrimSpace(cfg.BaseURL) != "" {
		return &Client{
			baseURL: strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/"),
			token:   strings.TrimSpace(cfg.Token),
			httpClient: &http.Client{
				Timeout: timeout,
			},
		}
	}

	sockPath := ExpandPath(cfg.SocketPath)
	if sockPath == "" {
		sockPath = DefaultSocketPath()
	}
	return &Client{
		baseURL: "http://busd.local",
		token:   strings.TrimSpace(cfg.Token),
		httpClient: &http.Client{
			Timeout:   timeout,
			Transport: newUnixTransport(sockPath),
		},
	}
}

// APIError represents a non-2xx HTTP response returned by h8o-busd.
type APIError struct {
	StatusCode int
	Message    string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("busd API error (%d): %s", e.StatusCode, e.Message)
}

func (c *Client) doJSON(ctx context.Context, method, path string, reqBody any, respOut any) error {
	var bodyReader io.Reader
	if reqBody != nil {
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(reqBody); err != nil {
			return err
		}
		bodyReader = bytes.NewReader(bytes.TrimRight(buf.Bytes(), "\n"))
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, bodyReader)
	if err != nil {
		return err
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	const maxClientResponseBytes = 64 << 20 // 64 MiB (> worst-case JSON expansion of 4 MiB ingress item)
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxClientResponseBytes+1))
	if err != nil {
		return err
	}
	if len(raw) > maxClientResponseBytes {
		return fmt.Errorf("response %s exceeded %d byte safety limit", path, maxClientResponseBytes)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var errPayload struct {
			Error string `json:"error"`
		}
		msg := strings.TrimSpace(string(raw))
		if json.Unmarshal(raw, &errPayload) == nil && errPayload.Error != "" {
			msg = errPayload.Error
		}
		if msg == "" {
			msg = resp.Status
		}
		return &APIError{StatusCode: resp.StatusCode, Message: msg}
	}
	if respOut != nil && len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, respOut); err != nil {
			return fmt.Errorf("decode response %s: %w", path, err)
		}
	}
	return nil
}

func (c *Client) Healthz(ctx context.Context) (model.HealthResponse, error) {
	var out model.HealthResponse
	err := c.doJSON(ctx, http.MethodGet, "/v1/healthz", nil, &out)
	return out, err
}

func (c *Client) UpsertMailbox(ctx context.Context, req model.UpsertMailboxRequest) (model.UpsertMailboxResponse, error) {
	var out model.UpsertMailboxResponse
	err := c.doJSON(ctx, http.MethodPost, "/v1/mailboxes/upsert", req, &out)
	return out, err
}

func (c *Client) ListMailboxes(ctx context.Context, hostID, lifecycle string) ([]model.Mailbox, error) {
	q := url.Values{}
	if hostID != "" {
		q.Set("host_id", hostID)
	}
	if lifecycle != "" {
		q.Set("lifecycle", lifecycle)
	}
	path := "/v1/mailboxes/list"
	if encoded := q.Encode(); encoded != "" {
		path += "?" + encoded
	}
	var out struct {
		Mailboxes []model.Mailbox `json:"mailboxes"`
	}
	err := c.doJSON(ctx, http.MethodGet, path, nil, &out)
	return out.Mailboxes, err
}

func (c *Client) UpdatePresence(ctx context.Context, req model.UpdatePresenceRequest) (model.UpdatePresenceResponse, error) {
	var out model.UpdatePresenceResponse
	err := c.doJSON(ctx, http.MethodPost, "/v1/mailboxes/presence", req, &out)
	return out, err
}

func (c *Client) Say(ctx context.Context, req model.SayRequest) (model.SayResponse, error) {
	var out model.SayResponse
	err := c.doJSON(ctx, http.MethodPost, "/v1/messages/say", req, &out)
	return out, err
}

func (c *Client) ReadMessages(ctx context.Context, req model.ReadMessagesRequest) (model.ReadMessagesResponse, error) {
	var out model.ReadMessagesResponse
	err := c.doJSON(ctx, http.MethodPost, "/v1/messages/read", req, &out)
	return out, err
}

func (c *Client) AckMessages(ctx context.Context, req model.AckMessagesRequest) (model.AckMessagesResponse, error) {
	var out model.AckMessagesResponse
	err := c.doJSON(ctx, http.MethodPost, "/v1/messages/ack", req, &out)
	return out, err
}

func (c *Client) HookCheck(ctx context.Context, mailboxID string, peek bool) (model.HookCheckResponse, error) {
	if strings.TrimSpace(mailboxID) == "" {
		return model.HookCheckResponse{}, errors.New("mailbox_id is required")
	}
	q := url.Values{}
	q.Set("mailbox_id", mailboxID)
	if peek {
		q.Set("peek", "1")
	}
	var out model.HookCheckResponse
	err := c.doJSON(ctx, http.MethodGet, "/v1/hook/check?"+q.Encode(), nil, &out)
	return out, err
}

func (c *Client) PullNews(ctx context.Context, req model.PullNewsRequest) (model.PullNewsResponse, error) {
	var out model.PullNewsResponse
	err := c.doJSON(ctx, http.MethodPost, "/v1/news/pull", req, &out)
	return out, err
}

func (c *Client) UpsertSubscription(ctx context.Context, req model.UpsertSubscriptionRequest) (model.UpsertSubscriptionResponse, error) {
	var out model.UpsertSubscriptionResponse
	err := c.doJSON(ctx, http.MethodPost, "/v1/subscriptions/upsert", req, &out)
	return out, err
}

func (c *Client) DeleteSubscription(ctx context.Context, req model.DeleteSubscriptionRequest) error {
	return c.doJSON(ctx, http.MethodPost, "/v1/subscriptions/delete", req, nil)
}

func (c *Client) ListSubscriptions(ctx context.Context, mailboxID string, includeInactive bool) (model.ListSubscriptionsResponse, error) {
	q := url.Values{}
	q.Set("mailbox_id", mailboxID)
	if includeInactive {
		q.Set("include_inactive", "1")
	}
	var out model.ListSubscriptionsResponse
	err := c.doJSON(ctx, http.MethodGet, "/v1/subscriptions/list?"+q.Encode(), nil, &out)
	return out, err
}

func (c *Client) IngestEvent(ctx context.Context, req model.IngestEventRequest) (model.IngestEventResponse, error) {
	var out model.IngestEventResponse
	err := c.doJSON(ctx, http.MethodPost, "/v1/events/ingest", req, &out)
	return out, err
}

func (c *Client) UpsertRSSSource(ctx context.Context, req model.UpsertRSSSourceRequest) (model.UpsertRSSSourceResponse, error) {
	var out model.UpsertRSSSourceResponse
	err := c.doJSON(ctx, http.MethodPost, "/v1/rss/upsert", req, &out)
	return out, err
}

func (c *Client) ListRSSSources(ctx context.Context, enabledOnly bool) (model.ListRSSSourcesResponse, error) {
	path := "/v1/rss/list"
	if enabledOnly {
		path += "?enabled_only=1"
	}
	var out model.ListRSSSourcesResponse
	err := c.doJSON(ctx, http.MethodGet, path, nil, &out)
	return out, err
}

func (c *Client) PollRSSNow(ctx context.Context, sourceID string) (model.PollRSSResponse, error) {
	var out model.PollRSSResponse
	err := c.doJSON(ctx, http.MethodPost, "/v1/rss/poll-now", model.PollRSSRequest{SourceID: sourceID}, &out)
	return out, err
}

func (c *Client) CreateSchedule(ctx context.Context, req model.CreateScheduleRequest) (model.CreateScheduleResponse, error) {
	var out model.CreateScheduleResponse
	err := c.doJSON(ctx, http.MethodPost, "/v1/schedules/create", req, &out)
	return out, err
}

func (c *Client) ListSchedules(ctx context.Context, ownerMailboxID, targetID, state string) (model.ListSchedulesResponse, error) {
	q := url.Values{}
	if ownerMailboxID != "" {
		q.Set("owner_mailbox_id", ownerMailboxID)
	}
	if targetID != "" {
		q.Set("target_id", targetID)
	}
	if state != "" {
		q.Set("state", state)
	}
	path := "/v1/schedules/list"
	if encoded := q.Encode(); encoded != "" {
		path += "?" + encoded
	}
	var out model.ListSchedulesResponse
	err := c.doJSON(ctx, http.MethodGet, path, nil, &out)
	return out, err
}

func (c *Client) CancelSchedule(ctx context.Context, req model.CancelScheduleRequest) (model.CancelScheduleResponse, error) {
	var out model.CancelScheduleResponse
	err := c.doJSON(ctx, http.MethodPost, "/v1/schedules/cancel", req, &out)
	return out, err
}

func (c *Client) ClaimWake(ctx context.Context, req model.ClaimWakeRequest) (model.ClaimWakeResponse, error) {
	var out model.ClaimWakeResponse
	err := c.doJSON(ctx, http.MethodPost, "/v1/wake/claim", req, &out)
	return out, err
}

func (c *Client) ListWake(ctx context.Context, hostID, mailboxID, state string) ([]model.WakeTicket, error) {
	q := url.Values{}
	if hostID != "" {
		q.Set("host_id", hostID)
	}
	if mailboxID != "" {
		q.Set("mailbox_id", mailboxID)
	}
	if state != "" {
		q.Set("state", state)
	}
	path := "/v1/wake/list"
	if encoded := q.Encode(); encoded != "" {
		path += "?" + encoded
	}
	var out struct {
		Tickets []model.WakeTicket `json:"tickets"`
	}
	err := c.doJSON(ctx, http.MethodGet, path, nil, &out)
	return out.Tickets, err
}

func (c *Client) InspectWake(ctx context.Context, req model.InspectWakeRequest) (model.InspectWakeResponse, error) {
	var out model.InspectWakeResponse
	err := c.doJSON(ctx, http.MethodPost, "/v1/wake/inspect", req, &out)
	return out, err
}

func (c *Client) AckWake(ctx context.Context, req model.AckWakeRequest) (model.AckWakeResponse, error) {
	var out model.AckWakeResponse
	err := c.doJSON(ctx, http.MethodPost, "/v1/wake/ack", req, &out)
	return out, err
}

func (c *Client) NackWake(ctx context.Context, req model.NackWakeRequest) (model.NackWakeResponse, error) {
	var out model.NackWakeResponse
	err := c.doJSON(ctx, http.MethodPost, "/v1/wake/nack", req, &out)
	return out, err
}

func (c *Client) Snapshot(ctx context.Context, destPath string) (model.SnapshotResponse, error) {
	var out model.SnapshotResponse
	err := c.doJSON(ctx, http.MethodPost, "/v1/admin/snapshot", model.SnapshotRequest{DestPath: destPath}, &out)
	return out, err
}

func (c *Client) SetFence(ctx context.Context, fenced bool) (model.FenceResponse, error) {
	var out model.FenceResponse
	err := c.doJSON(ctx, http.MethodPost, "/v1/admin/fence", model.FenceRequest{Fenced: fenced}, &out)
	return out, err
}

func (c *Client) DownloadSnapshot(ctx context.Context, dst io.Writer) (int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/v1/admin/snapshot", nil)
	if err != nil {
		return 0, err
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return 0, &APIError{StatusCode: resp.StatusCode, Message: strings.TrimSpace(string(raw))}
	}
	return io.Copy(dst, resp.Body)
}

// WaitEvents long-polls GET /v1/events/wait until bus_seq exceeds afterSeq, waitMs elapses, or ctx cancels.
func (c *Client) WaitEvents(ctx context.Context, afterSeq int64, waitMs int) (int64, error) {
	if afterSeq < 0 {
		afterSeq = 0
	}
	if waitMs < 0 {
		waitMs = 0
	}
	if waitMs > 25000 {
		waitMs = 25000
	}
	q := url.Values{}
	q.Set("after_seq", fmt.Sprintf("%d", afterSeq))
	q.Set("wait_ms", fmt.Sprintf("%d", waitMs))
	var out struct {
		BusSeq int64 `json:"bus_seq"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/v1/events/wait?"+q.Encode(), nil, &out); err != nil {
		return 0, err
	}
	return out.BusSeq, nil
}
