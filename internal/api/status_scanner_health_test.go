package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/JunoPayServer/juno-pay-server/internal/scanclient"
	"github.com/JunoPayServer/juno-pay-server/internal/store"
)

const testEpoch = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// fakeScanHealth serves juno-scan v1.5.1 GET /v1/health.
func fakeScanHealth(t *testing.T, code *atomic.Int32, body *atomic.Value) *scanclient.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/health" {
			http.NotFound(w, r)
			return
		}
		c := int(code.Load())
		if c != http.StatusOK {
			http.Error(w, "db error", c)
			return
		}
		_, _ = w.Write([]byte(body.Load().(string)))
	}))
	t.Cleanup(srv.Close)
	sc, err := scanclient.New(srv.URL)
	if err != nil {
		t.Fatalf("scanclient.New: %v", err)
	}
	return sc
}

type scannerBlock struct {
	Connected       bool    `json:"connected"`
	LastCursor      int64   `json:"last_cursor_applied"`
	LastEventAt     *string `json:"last_event_at"`
	Status          *string `json:"status"`
	Ready           *bool   `json:"ready"`
	ScannedHeight   *int64  `json:"scanned_height"`
	ScannerLag      *int64  `json:"scanner_lag"`
	EventEpoch      *string `json:"event_epoch"`
	HistoryComplete *bool   `json:"history_complete"`
}

func getScannerBlock(t *testing.T, s *Server, path string, cookie *http.Cookie) (scannerBlock, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("%s: expected 200, got %d: %s", path, rec.Code, rec.Body.String())
	}
	var resp struct {
		Data struct {
			Scanner json.RawMessage `json:"scanner"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	var sb scannerBlock
	var raw map[string]any
	if err := json.Unmarshal(resp.Data.Scanner, &sb); err != nil {
		t.Fatalf("unmarshal scanner: %v", err)
	}
	_ = json.Unmarshal(resp.Data.Scanner, &raw)
	return sb, raw
}

func TestStatus_ScannerDegradedStaysConnected(t *testing.T) {
	st := store.NewMem()
	var code atomic.Int32
	var body atomic.Value
	code.Store(http.StatusOK)
	// Normal right after a juno-scan v2->v5 migration: wallet history backfill pending.
	body.Store(`{"status":"degraded","ready":false,"event_epoch":"` + testEpoch + `","scanned_height":1234,"node_height":1240,"scanner_lag":6,"history_complete":false,"history_pending_wallets":1,"pending_spends_ready":true}`)
	sc := fakeScanHealth(t, &code, &body)

	now := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	s, err := New(st, fakeDeriver{}, &mutableTip{height: 1240, hash: "h", uptimeS: 10}, fixedClock{t: now}, fixedTokenGen{token: "tok"},
		WithScannerHealth(sc), WithAdminPassword("pw"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	cookie := adminLogin(t, s, "pw")

	for _, path := range []string{"/v1/status", "/v1/admin/status"} {
		var c *http.Cookie
		if path == "/v1/admin/status" {
			c = cookie
		}
		sb, raw := getScannerBlock(t, s, path, c)
		if !sb.Connected {
			t.Fatalf("%s: degraded scanner must report connected=true: %+v", path, raw)
		}
		if sb.Status == nil || *sb.Status != "degraded" || sb.Ready == nil || *sb.Ready ||
			sb.ScannedHeight == nil || *sb.ScannedHeight != 1234 || sb.ScannerLag == nil || *sb.ScannerLag != 6 ||
			sb.EventEpoch == nil || *sb.EventEpoch != testEpoch || sb.HistoryComplete == nil || *sb.HistoryComplete {
			t.Fatalf("%s: unexpected scanner block: %+v", path, raw)
		}
		if _, ok := raw["last_event_at"]; !ok {
			t.Fatalf("%s: last_event_at must stay present (null): %+v", path, raw)
		}
	}

	// ok
	body.Store(`{"status":"ok","ready":true,"event_epoch":"` + testEpoch + `","scanned_height":1240,"scanner_lag":0,"history_complete":true}`)
	if sb, _ := getScannerBlock(t, s, "/v1/status", nil); !sb.Connected || *sb.Status != "ok" {
		t.Fatalf("ok scanner: %+v", sb)
	}

	// HTTP 500 (scanner DB error): disconnected, no extra fields.
	code.Store(http.StatusInternalServerError)
	sb, raw := getScannerBlock(t, s, "/v1/status", nil)
	if sb.Connected || sb.Status != nil || sb.EventEpoch != nil {
		t.Fatalf("500 scanner: %+v", raw)
	}

	// Unknown status / malformed epoch / bad JSON: disconnected.
	code.Store(http.StatusOK)
	for _, b := range []string{
		`{"status":"starting","event_epoch":"` + testEpoch + `"}`,
		`{"status":"ok","event_epoch":"NOTHEX"}`,
		`not json`,
	} {
		body.Store(b)
		if sb, raw := getScannerBlock(t, s, "/v1/status", nil); sb.Connected {
			t.Fatalf("body %q: expected connected=false: %+v", b, raw)
		}
	}
}

func TestStatus_ScannerHealthLegacyInterface(t *testing.T) {
	st := store.NewMem()
	now := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	s, err := New(st, fakeDeriver{}, &mutableTip{height: 1, hash: "h"}, fixedClock{t: now}, fixedTokenGen{token: "tok"}, WithScannerHealth(alwaysHealthy{ok: true}))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	sb, raw := getScannerBlock(t, s, "/v1/status", nil)
	if !sb.Connected || len(raw) != 3 {
		t.Fatalf("legacy health: expected exactly connected/last_cursor_applied/last_event_at: %+v", raw)
	}
}

func TestAdminSetWallet_RejectsWalletBoundToAnotherMerchant(t *testing.T) {
	st := store.NewMem()
	now := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	s, err := New(st, fakeDeriver{}, &mutableTip{height: 1, hash: "h"}, fixedClock{t: now}, fixedTokenGen{token: "tok"}, WithAdminPassword("pw"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	cookie := adminLogin(t, s, "pw")
	ctx := context.Background()
	m1, _ := st.CreateMerchant(ctx, "m1", defaultMerchantSettings())
	m2, _ := st.CreateMerchant(ctx, "m2", defaultMerchantSettings())

	set := func(merchantID, walletID, ufvk string) *httptest.ResponseRecorder {
		b, _ := json.Marshal(map[string]any{"wallet_id": walletID, "ufvk": ufvk, "chain": "regtest", "ua_hrp": "jregtest", "coin_type": 8135})
		req := httptest.NewRequest(http.MethodPost, "/v1/admin/merchants/"+merchantID+"/wallet", bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		return rec
	}
	if rec := set(m1.MerchantID, "wallet-a", "jview1shared"); rec.Code != http.StatusOK {
		t.Fatalf("m1: %d %s", rec.Code, rec.Body.String())
	}
	rec := set(m2.MerchantID, "wallet-b", "jview1shared")
	if rec.Code != http.StatusConflict {
		t.Fatalf("duplicate ufvk: expected 409, got %d %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if resp.Error.Code != "conflict" {
		t.Fatalf("unexpected error body: %s", rec.Body.String())
	}
	if _, ok, _ := st.GetMerchantWallet(ctx, m2.MerchantID); ok {
		t.Fatalf("m2 wallet must not be stored")
	}
}
