package scanclient

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const epoch = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func newTestClient(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c, err := New(srv.URL)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return c
}

func TestClient_Healthy(t *testing.T) {
	cases := []struct {
		name string
		code int
		body string
		want bool
		err  bool
	}{
		{"ok", 200, `{"status":"ok","ready":true,"event_epoch":"` + epoch + `"}`, true, false},
		{"degraded history backfill", 200, `{"status":"degraded","ready":false,"history_complete":false,"event_epoch":"` + epoch + `"}`, true, false},
		{"legacy ok without epoch", 200, `{"status":"ok"}`, true, false},
		{"unknown status", 200, `{"status":"starting","event_epoch":"` + epoch + `"}`, false, false},
		{"malformed epoch", 200, `{"status":"ok","event_epoch":"ABC"}`, false, false},
		{"uppercase epoch", 200, `{"status":"ok","event_epoch":"` + strings.ToUpper(epoch) + `"}`, false, false},
		{"db error 500", 500, `db error`, false, false},
		{"bad json", 200, `nope`, false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/health" {
					http.NotFound(w, r)
					return
				}
				w.WriteHeader(tc.code)
				_, _ = w.Write([]byte(tc.body))
			})
			got, err := c.Healthy(context.Background())
			if got != tc.want || (err != nil) != tc.err {
				t.Fatalf("Healthy=%v err=%v want %v err=%v", got, err, tc.want, tc.err)
			}
		})
	}
}

func TestClient_Healthy_NetworkError(t *testing.T) {
	c, err := New("http://127.0.0.1:1")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if ok, err := c.Healthy(context.Background()); ok || err == nil {
		t.Fatalf("Healthy=%v err=%v want false + error", ok, err)
	}
}

func TestClient_Health_Details(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"status":"degraded","ready":false,"event_epoch":"` + epoch + `","scanned_height":10,"node_height":12,"scanner_lag":2,"history_complete":false,"history_pending_wallets":3}`))
	})
	h, err := c.ScannerHealthDetails(context.Background())
	if err != nil {
		t.Fatalf("Health: %v", err)
	}
	if h.Status != "degraded" || h.Ready == nil || *h.Ready || h.EventEpoch != epoch || *h.ScannedHeight != 10 ||
		*h.NodeHeight != 12 || *h.ScannerLag != 2 || *h.HistoryComplete || *h.HistoryPendingWallets != 3 || !h.Connected() {
		t.Fatalf("unexpected health: %+v", h)
	}
}

func TestClient_ListWalletEventsPage_EpochAndNoWalletID(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		// juno-scan v1.5.1 shape: no wallet_id on items.
		_, _ = w.Write([]byte(`{"event_epoch":"` + epoch + `","events":[{"id":3,"kind":"SpendEvent","height":7,"payload":{},"created_at":"2026-12-01T00:00:00Z"}],"next_cursor":3}`))
	})
	page, err := c.ListWalletEventsPage(context.Background(), "w1", 2, 10)
	if err != nil {
		t.Fatalf("ListWalletEventsPage: %v", err)
	}
	if page.EventEpoch != epoch || len(page.Events) != 1 || page.Events[0].ID != 3 || page.Events[0].WalletID != "" || page.NextCursor != 3 {
		t.Fatalf("page=%+v", page)
	}
}

func TestClient_ListWalletEventsPage_Errors(t *testing.T) {
	cases := []struct {
		name string
		code int
		body string
		want error
	}{
		{"cursor exceeds journal", 409, "event cursor exceeds durable journal; verify event_epoch and reset cursor\n", ErrCursorInvalidated},
		{"journal changed", 409, "event journal changed; retry\n", ErrEventJournalChanged},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				http.Error(w, strings.TrimSpace(tc.body), tc.code)
			})
			_, err := c.ListWalletEventsPage(context.Background(), "w1", 99, 10)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err=%v want %v", err, tc.want)
			}
		})
	}

	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"event_epoch":"bad","events":[],"next_cursor":0}`))
	})
	if _, err := c.ListWalletEventsPage(context.Background(), "w1", 0, 10); err == nil {
		t.Fatalf("expected invalid event_epoch error")
	}

	c = newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "db error", 500)
	})
	if _, err := c.ListWalletEventsPage(context.Background(), "w1", 0, 10); err == nil || errors.Is(err, ErrCursorInvalidated) {
		t.Fatalf("500: err=%v", err)
	}
}

func TestClient_UpsertWallet_Conflict(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "store: ufvk already registered", http.StatusConflict)
	})
	err := c.UpsertWallet(context.Background(), "w1", "jview1x")
	if !errors.Is(err, ErrWalletConflict) || !strings.Contains(err.Error(), "ufvk already registered") {
		t.Fatalf("err=%v want ErrWalletConflict", err)
	}
}
