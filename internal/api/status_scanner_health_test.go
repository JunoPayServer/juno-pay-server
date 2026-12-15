package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/JunoPayServer/juno-pay-server/internal/scanclient"
	"github.com/JunoPayServer/juno-pay-server/internal/store"
)

const testEpoch = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// stepClock is a mutable test clock for the scanner health cache TTL.
type stepClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *stepClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *stepClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// fakeScan serves juno-scan v1.5.1 GET /v1/health and counts upstream calls. When gate is non-nil
// each call blocks until it is closed; upstreamCanceled records calls whose context ended early.
type fakeScan struct {
	code             atomic.Int32
	body             atomic.Value
	calls            atomic.Int64
	upstreamCanceled atomic.Int64
	gate             atomic.Pointer[chan struct{}]
	entered          chan struct{}
}

func (f *fakeScan) setGate()  { g := make(chan struct{}); f.gate.Store(&g) }
func (f *fakeScan) openGate() { close(*f.gate.Load()) }

func newFakeScan(t *testing.T, f *fakeScan) *scanclient.Client {
	t.Helper()
	if f.code.Load() == 0 {
		f.code.Store(http.StatusOK)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/health" {
			http.NotFound(w, r)
			return
		}
		f.calls.Add(1)
		if f.entered != nil {
			select {
			case f.entered <- struct{}{}:
			default:
			}
		}
		if g := f.gate.Load(); g != nil {
			select {
			case <-*g:
			case <-r.Context().Done():
				f.upstreamCanceled.Add(1)
				return
			}
		}
		c := int(f.code.Load())
		if c != http.StatusOK {
			http.Error(w, "db error", c)
			return
		}
		_, _ = w.Write([]byte(f.body.Load().(string)))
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
		t.Errorf("%s: expected 200, got %d: %s", path, rec.Code, rec.Body.String())
		return scannerBlock{}, nil
	}
	var resp struct {
		Data struct {
			Scanner json.RawMessage `json:"scanner"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Errorf("unmarshal: %v", err)
		return scannerBlock{}, nil
	}
	var sb scannerBlock
	var raw map[string]any
	if err := json.Unmarshal(resp.Data.Scanner, &sb); err != nil {
		t.Errorf("unmarshal scanner: %v", err)
	}
	_ = json.Unmarshal(resp.Data.Scanner, &raw)
	return sb, raw
}

// assertPublicScannerMinimal checks that public /v1/status exposes only the v1.2 scanner fields.
func assertPublicScannerMinimal(t *testing.T, raw map[string]any) {
	t.Helper()
	want := map[string]bool{"connected": true, "last_cursor_applied": true, "last_event_at": true}
	if len(raw) != len(want) {
		t.Fatalf("/v1/status scanner must have exactly connected/last_cursor_applied/last_event_at: %+v", raw)
	}
	for k := range raw {
		if !want[k] {
			t.Fatalf("/v1/status scanner leaks %q: %+v", k, raw)
		}
	}
}

const (
	degradedBody = `{"status":"degraded","ready":false,"event_epoch":"` + testEpoch + `","scanned_height":1234,"node_height":1240,"scanner_lag":6,"history_complete":false,"history_pending_wallets":1,"pending_spends_ready":true}`
	okBody       = `{"status":"ok","ready":true,"event_epoch":"` + testEpoch + `","scanned_height":1240,"scanner_lag":0,"history_complete":true}`
)

func newScannerHealthServer(t *testing.T, f *fakeScan, opts ...Option) (*Server, *stepClock, *http.Cookie) {
	t.Helper()
	sc := newFakeScan(t, f)
	clk := &stepClock{t: time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)}
	opts = append([]Option{WithScannerHealth(sc), WithAdminPassword("pw")}, opts...)
	s, err := New(store.NewMem(), fakeDeriver{}, &mutableTip{height: 1240, hash: "h", uptimeS: 10}, clk, fixedTokenGen{token: "tok"}, opts...)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return s, clk, adminLogin(t, s, "pw")
}

func TestStatus_ScannerDegradedStaysConnected(t *testing.T) {
	f := &fakeScan{}
	// Normal after a juno-scan v2->v5 migration and for every new wallet: no history backfill.
	f.body.Store(degradedBody)
	s, clk, cookie := newScannerHealthServer(t, f)

	sb, raw := getScannerBlock(t, s, "/v1/status", nil)
	if !sb.Connected {
		t.Fatalf("/v1/status: degraded scanner must report connected=true: %+v", raw)
	}
	assertPublicScannerMinimal(t, raw)

	sb, raw = getScannerBlock(t, s, "/v1/admin/status", cookie)
	if !sb.Connected {
		t.Fatalf("/v1/admin/status: degraded scanner must report connected=true: %+v", raw)
	}
	if sb.Status == nil || *sb.Status != "degraded" || sb.Ready == nil || *sb.Ready ||
		sb.ScannedHeight == nil || *sb.ScannedHeight != 1234 || sb.ScannerLag == nil || *sb.ScannerLag != 6 ||
		sb.EventEpoch == nil || *sb.EventEpoch != testEpoch || sb.HistoryComplete == nil || *sb.HistoryComplete {
		t.Fatalf("/v1/admin/status: unexpected scanner block: %+v", raw)
	}
	if _, ok := raw["last_event_at"]; !ok {
		t.Fatalf("/v1/admin/status: last_event_at must stay present (null): %+v", raw)
	}
	if n := f.calls.Load(); n != 1 {
		t.Fatalf("public + admin within TTL: upstream health calls=%d want 1", n)
	}

	// Within the TTL a changed upstream is not observed (cached), and nothing is called upstream.
	f.code.Store(http.StatusInternalServerError)
	clk.Advance(4 * time.Second)
	if sb, _ := getScannerBlock(t, s, "/v1/status", nil); !sb.Connected || f.calls.Load() != 1 {
		t.Fatalf("within TTL: connected=%v calls=%d", sb.Connected, f.calls.Load())
	}

	// ok
	f.code.Store(http.StatusOK)
	f.body.Store(okBody)
	clk.Advance(2 * time.Second)
	sb, raw = getScannerBlock(t, s, "/v1/status", nil)
	if !sb.Connected {
		t.Fatalf("ok scanner: %+v", raw)
	}
	assertPublicScannerMinimal(t, raw)
	if sb, raw := getScannerBlock(t, s, "/v1/admin/status", cookie); !sb.Connected || sb.Status == nil || *sb.Status != "ok" {
		t.Fatalf("ok scanner (admin): %+v", raw)
	}
	if n := f.calls.Load(); n != 2 {
		t.Fatalf("after TTL expiry: upstream health calls=%d want 2", n)
	}

	// HTTP 500 (scanner DB error): disconnected, no detail fields anywhere.
	f.code.Store(http.StatusInternalServerError)
	clk.Advance(5 * time.Second)
	sb, raw = getScannerBlock(t, s, "/v1/status", nil)
	if sb.Connected {
		t.Fatalf("500 scanner: %+v", raw)
	}
	assertPublicScannerMinimal(t, raw)
	if sb, raw := getScannerBlock(t, s, "/v1/admin/status", cookie); sb.Connected || sb.Status != nil || sb.EventEpoch != nil {
		t.Fatalf("500 scanner (admin): %+v", raw)
	}

	// Unknown status / malformed epoch / bad JSON: disconnected.
	f.code.Store(http.StatusOK)
	for _, b := range []string{
		`{"status":"starting","event_epoch":"` + testEpoch + `"}`,
		`{"status":"ok","event_epoch":"NOTHEX"}`,
		`not json`,
	} {
		f.body.Store(b)
		clk.Advance(5 * time.Second)
		sb, raw := getScannerBlock(t, s, "/v1/status", nil)
		if sb.Connected {
			t.Fatalf("body %q: expected connected=false: %+v", b, raw)
		}
		assertPublicScannerMinimal(t, raw)
		if sb, raw := getScannerBlock(t, s, "/v1/admin/status", cookie); sb.Connected {
			t.Fatalf("body %q (admin): expected connected=false: %+v", b, raw)
		}
	}

	// Network error: juno-scan unreachable.
	unreachable, err := scanclient.New("http://127.0.0.1:1")
	if err != nil {
		t.Fatalf("scanclient.New: %v", err)
	}
	s2, err := New(store.NewMem(), fakeDeriver{}, &mutableTip{height: 1, hash: "h"}, clk, fixedTokenGen{token: "tok"}, WithScannerHealth(unreachable))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if sb, raw := getScannerBlock(t, s2, "/v1/status", nil); sb.Connected {
		t.Fatalf("unreachable scanner: %+v", raw)
	}
}

// A burst of public and admin status requests must trigger at most one upstream juno-scan health
// call per TTL window (juno-scan v1.5.1 health walks a full index on every call).
func TestStatus_ScannerHealthCoalescesBursts(t *testing.T) {
	for _, tc := range []struct {
		name string
		code int
	}{{"ok", http.StatusOK}, {"error", http.StatusInternalServerError}} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeScan{entered: make(chan struct{}, 1)}
			f.setGate()
			f.code.Store(int32(tc.code))
			f.body.Store(degradedBody)
			s, clk, cookie := newScannerHealthServer(t, f)

			burst := func(n int) []scannerBlock {
				var wg sync.WaitGroup
				out := make([]scannerBlock, n)
				for i := 0; i < n; i++ {
					wg.Add(1)
					go func(i int) {
						defer wg.Done()
						path, c := "/v1/status", (*http.Cookie)(nil)
						if i%2 == 1 {
							path, c = "/v1/admin/status", cookie
						}
						out[i], _ = getScannerBlock(t, s, path, c)
					}(i)
				}
				// Hold the single upstream call open until the burst has piled up behind it.
				<-f.entered
				time.Sleep(50 * time.Millisecond)
				f.openGate()
				wg.Wait()
				return out
			}

			res := burst(40)
			if n := f.calls.Load(); n != 1 {
				t.Fatalf("burst of 40: upstream health calls=%d want 1", n)
			}
			for i, sb := range res {
				if sb.Connected != (tc.code == http.StatusOK) {
					t.Fatalf("request %d: connected=%v", i, sb.Connected)
				}
			}

			// Still within the TTL: served from cache (errors are cached too).
			for i := 0; i < 20; i++ {
				getScannerBlock(t, s, "/v1/status", nil)
			}
			if n := f.calls.Load(); n != 1 {
				t.Fatalf("within TTL: upstream health calls=%d want 1", n)
			}

			// TTL expiry: exactly one refresh for the next burst.
			clk.Advance(defaultScannerHealthCacheTTL)
			f.setGate()
			burst(30)
			if n := f.calls.Load(); n != 2 {
				t.Fatalf("after TTL expiry: upstream health calls=%d want 2", n)
			}
		})
	}
}

// A caller that disconnects while the shared probe runs must not cancel it for the other waiters.
func TestStatus_ScannerHealthCanceledCallerDoesNotPoisonWaiters(t *testing.T) {
	f := &fakeScan{entered: make(chan struct{}, 1)}
	f.setGate()
	f.body.Store(okBody)
	s, _, _ := newScannerHealthServer(t, f)

	ctx1, cancel1 := context.WithCancel(context.Background())
	first := make(chan scannerHealthSnapshot, 1)
	go func() { first <- s.scannerHealth(ctx1) }()
	<-f.entered // caller #1 started the shared upstream probe

	second := make(chan scannerHealthSnapshot, 1)
	go func() { second <- s.scannerHealth(context.Background()) }()
	time.Sleep(20 * time.Millisecond)

	cancel1()
	if snap := <-first; snap.connected {
		t.Fatalf("canceled caller must get a disconnected snapshot")
	}
	time.Sleep(20 * time.Millisecond)
	f.openGate()

	snap := <-second
	if !snap.connected || snap.details == nil || snap.details.Status != "ok" {
		t.Fatalf("waiter poisoned by canceled caller: %+v", snap)
	}
	if n := f.calls.Load(); n != 1 {
		t.Fatalf("upstream health calls=%d want 1", n)
	}
	if n := f.upstreamCanceled.Load(); n != 0 {
		t.Fatalf("upstream probe was canceled %d times", n)
	}
	// The completed probe is cached for later callers.
	if snap := s.scannerHealth(context.Background()); !snap.connected || f.calls.Load() != 1 {
		t.Fatalf("cached snapshot: connected=%v calls=%d", snap.connected, f.calls.Load())
	}
}

func TestStatus_ScannerHealthCacheTTLOption(t *testing.T) {
	f := &fakeScan{}
	f.body.Store(okBody)
	s, _, _ := newScannerHealthServer(t, f, WithScannerHealthCacheTTL(0))
	for i := 0; i < 3; i++ {
		getScannerBlock(t, s, "/v1/status", nil)
	}
	if n := f.calls.Load(); n != 3 {
		t.Fatalf("ttl=0: upstream health calls=%d want 3", n)
	}
	if _, err := New(store.NewMem(), fakeDeriver{}, &mutableTip{}, fixedClock{}, fixedTokenGen{token: "tok"}, WithScannerHealthCacheTTL(-time.Second)); err == nil {
		t.Fatalf("negative ttl must be rejected")
	}
}

func TestStatus_ScannerHealthLegacyInterface(t *testing.T) {
	st := store.NewMem()
	now := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	s, err := New(st, fakeDeriver{}, &mutableTip{height: 1, hash: "h"}, fixedClock{t: now}, fixedTokenGen{token: "tok"}, WithScannerHealth(alwaysHealthy{ok: true}), WithAdminPassword("pw"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	sb, raw := getScannerBlock(t, s, "/v1/status", nil)
	if !sb.Connected {
		t.Fatalf("legacy health: %+v", raw)
	}
	assertPublicScannerMinimal(t, raw)
	cookie := adminLogin(t, s, "pw")
	if sb, raw := getScannerBlock(t, s, "/v1/admin/status", cookie); !sb.Connected || sb.Status != nil || sb.EventEpoch != nil {
		t.Fatalf("legacy health (admin) must not invent detail fields: %+v", raw)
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
