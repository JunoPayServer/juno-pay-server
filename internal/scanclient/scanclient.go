package scanclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// EventEpochHexLength is the length of a juno-scan event_epoch (32 random bytes, lowercase hex).
const EventEpochHexLength = 64

var (
	// ErrCursorInvalidated is returned when juno-scan rejects a cursor that is beyond its durable
	// event journal (HTTP 409). The caller must reset its cursor for the wallet and replay from 0.
	ErrCursorInvalidated = errors.New("scanclient: event cursor invalidated")
	// ErrEventJournalChanged is returned when juno-scan's event journal changed (event_epoch rotated)
	// while serving the request (HTTP 409). The request can be retried.
	ErrEventJournalChanged = errors.New("scanclient: event journal changed")
	// ErrWalletConflict is returned when juno-scan refuses a wallet registration (HTTP 409), e.g.
	// the UFVK is already registered to another wallet_id or the wallet_id is bound to another UFVK.
	ErrWalletConflict = errors.New("scanclient: wallet conflict")
)

const maxErrorBodyBytes = 4 << 10

type Client struct {
	baseURL string
	http    *http.Client
}

func New(baseURL string) (*Client, error) {
	baseURL = strings.TrimSpace(baseURL)
	baseURL = strings.TrimRight(baseURL, "/")
	if baseURL == "" {
		return nil, errors.New("scanclient: base url is required")
	}
	u, err := url.Parse(baseURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, errors.New("scanclient: invalid base url")
	}
	return &Client{
		baseURL: baseURL,
		http: &http.Client{
			Timeout: 10 * time.Second,
		},
	}, nil
}

// HealthStatus is the subset of juno-scan GET /v1/health that the pay server consumes.
// Optional fields are nil when the scanner does not report them (older scanners, or no tip yet).
type HealthStatus struct {
	Status                string `json:"status"`
	Ready                 *bool  `json:"ready,omitempty"`
	EventEpoch            string `json:"event_epoch,omitempty"`
	ScannedHeight         *int64 `json:"scanned_height,omitempty"`
	NodeHeight            *int64 `json:"node_height,omitempty"`
	ScannerLag            *int64 `json:"scanner_lag,omitempty"`
	HistoryComplete       *bool  `json:"history_complete,omitempty"`
	HistoryPendingWallets *int64 `json:"history_pending_wallets,omitempty"`
}

// Connected reports whether the scanner is reachable and serving: "ok" and "degraded" both mean
// the scanner is up (degraded covers normal states such as wallet history backfill in progress).
func (h HealthStatus) Connected() bool {
	switch strings.TrimSpace(h.Status) {
	case "ok", "degraded":
	default:
		return false
	}
	// juno-scan >= v1.5 always reports a 64-char lowercase hex event_epoch; older scanners omit it.
	if h.EventEpoch != "" && !IsValidEventEpoch(h.EventEpoch) {
		return false
	}
	return true
}

// IsValidEventEpoch reports whether s is a well-formed juno-scan event_epoch.
func IsValidEventEpoch(s string) bool {
	if len(s) != EventEpochHexLength {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// Health fetches GET /v1/health. A non-200 response is returned as an error.
func (c *Client) Health(ctx context.Context) (HealthStatus, error) {
	if c == nil || c.baseURL == "" || c.http == nil {
		return HealthStatus{}, errors.New("scanclient: not initialized")
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/v1/health", nil)
	if err != nil {
		return HealthStatus{}, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return HealthStatus{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return HealthStatus{}, &statusError{op: "health", code: resp.StatusCode, body: readErrorBody(resp.Body)}
	}
	var out HealthStatus
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return HealthStatus{}, err
	}
	out.Status = strings.TrimSpace(out.Status)
	return out, nil
}

// Healthy reports whether the scanner is connected: HTTP 200 with status "ok" or "degraded".
func (c *Client) Healthy(ctx context.Context) (bool, error) {
	h, err := c.Health(ctx)
	if err != nil {
		var se *statusError
		if errors.As(err, &se) {
			// Reachable but not serving (e.g. HTTP 500 on scanner DB error).
			return false, nil
		}
		return false, err
	}
	return h.Connected(), nil
}

// ScannerHealthDetails satisfies the optional api.ScannerHealthDetailer interface.
func (c *Client) ScannerHealthDetails(ctx context.Context) (HealthStatus, error) {
	return c.Health(ctx)
}

type statusError struct {
	op   string
	code int
	body string
}

func (e *statusError) Error() string {
	if e.body == "" {
		return fmt.Sprintf("scanclient: %s: http %d", e.op, e.code)
	}
	return fmt.Sprintf("scanclient: %s: http %d: %s", e.op, e.code, e.body)
}

func readErrorBody(r io.Reader) string {
	b, _ := io.ReadAll(io.LimitReader(r, maxErrorBodyBytes))
	return strings.TrimSpace(string(b))
}

type walletUpsertRequest struct {
	WalletID string `json:"wallet_id"`
	UFVK     string `json:"ufvk"`
}

func (c *Client) UpsertWallet(ctx context.Context, walletID, ufvk string) error {
	walletID = strings.TrimSpace(walletID)
	ufvk = strings.TrimSpace(ufvk)
	if walletID == "" || ufvk == "" {
		return errors.New("scanclient: wallet_id and ufvk are required")
	}

	body, _ := json.Marshal(walletUpsertRequest{WalletID: walletID, UFVK: ufvk})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/v1/wallets", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		return nil
	case http.StatusConflict:
		return fmt.Errorf("%w: wallet_id=%s: %s", ErrWalletConflict, walletID, readErrorBody(resp.Body))
	default:
		return &statusError{op: "upsert wallet", code: resp.StatusCode, body: readErrorBody(resp.Body)}
	}
}

// WalletEvent is one juno-scan wallet journal event. juno-scan >= v1.5 omits wallet_id on items.
type WalletEvent struct {
	ID        int64           `json:"id"`
	Kind      string          `json:"kind"`
	WalletID  string          `json:"wallet_id,omitempty"`
	Height    int64           `json:"height"`
	Payload   json.RawMessage `json:"payload"`
	CreatedAt time.Time       `json:"created_at"`
}

// EventPage is one page of GET /v1/wallets/{wallet_id}/events.
// EventEpoch is empty for scanners that predate event epochs.
type EventPage struct {
	EventEpoch string        `json:"event_epoch"`
	Events     []WalletEvent `json:"events"`
	NextCursor int64         `json:"next_cursor"`
}

// ListWalletEventsPage lists wallet events after afterID, including the journal's event_epoch.
func (c *Client) ListWalletEventsPage(ctx context.Context, walletID string, afterID int64, limit int) (EventPage, error) {
	walletID = strings.TrimSpace(walletID)
	if walletID == "" {
		return EventPage{}, errors.New("scanclient: wallet_id is required")
	}
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	if afterID < 0 {
		afterID = 0
	}

	u := c.baseURL + "/v1/wallets/" + url.PathEscape(walletID) + "/events?cursor=" + strconv.FormatInt(afterID, 10) + "&limit=" + strconv.Itoa(limit)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return EventPage{}, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return EventPage{}, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusConflict:
		msg := readErrorBody(resp.Body)
		if strings.Contains(strings.ToLower(msg), "journal changed") {
			return EventPage{}, fmt.Errorf("%w: wallet_id=%s: %s", ErrEventJournalChanged, walletID, msg)
		}
		// "event cursor exceeds durable journal; verify event_epoch and reset cursor" (and any other
		// cursor conflict) means our cursor no longer refers to this journal.
		return EventPage{}, fmt.Errorf("%w: wallet_id=%s cursor=%d: %s", ErrCursorInvalidated, walletID, afterID, msg)
	default:
		return EventPage{}, &statusError{op: "list wallet events", code: resp.StatusCode, body: readErrorBody(resp.Body)}
	}

	var out EventPage
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return EventPage{}, err
	}
	out.EventEpoch = strings.TrimSpace(out.EventEpoch)
	if out.EventEpoch != "" && !IsValidEventEpoch(out.EventEpoch) {
		return EventPage{}, fmt.Errorf("scanclient: list wallet events: invalid event_epoch %q", out.EventEpoch)
	}
	if out.NextCursor < afterID {
		out.NextCursor = afterID
	}
	return out, nil
}

// ListWalletEvents is the legacy form of ListWalletEventsPage (no event_epoch).
func (c *Client) ListWalletEvents(ctx context.Context, walletID string, afterID int64, limit int) (events []WalletEvent, nextCursor int64, err error) {
	page, err := c.ListWalletEventsPage(ctx, walletID, afterID, limit)
	if err != nil {
		return nil, 0, err
	}
	return page.Events, page.NextCursor, nil
}
