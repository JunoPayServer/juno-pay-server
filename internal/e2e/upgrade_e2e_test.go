//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/JunoPayServer/juno-pay-server/internal/domain"
	"github.com/JunoPayServer/juno-pay-server/internal/scanclient"
	"github.com/JunoPayServer/juno-pay-server/internal/testutil"
	"github.com/JunoPayServer/juno-pay-server/internal/testutil/containers"
)

// TestPayServer_InPlaceUpgrade_E2E reproduces the production upgrade on preserved volumes:
// juno-scan 7e4a2819 (RocksDB schema v2) + pay server v1.2 (f595096) settle Invoice #1, then both are
// replaced in place by juno-scan v1.5.1 (055ed4a1, schema v5) and this build.
//
// Opt-in: JUNO_TEST_UPGRADE_FROM_SCAN_BIN (old juno-scan) and JUNO_TEST_UPGRADE_FROM_PAY_BIN (old pay
// server). JUNO_TEST_JUNO_SCAN_BIN is the new juno-scan; bin/juno-pay-server is the new pay server.
// With JUNO_TEST_NU62_HEIGHT set, Invoice #2 and #3 are paid after NU6.2 activation.
func TestPayServer_InPlaceUpgrade_E2E(t *testing.T) {
	oldScanBin := strings.TrimSpace(os.Getenv("JUNO_TEST_UPGRADE_FROM_SCAN_BIN"))
	oldPayBin := strings.TrimSpace(os.Getenv("JUNO_TEST_UPGRADE_FROM_PAY_BIN"))
	newScanBin := strings.TrimSpace(os.Getenv("JUNO_TEST_JUNO_SCAN_BIN"))
	if oldScanBin == "" || oldPayBin == "" || newScanBin == "" {
		t.Skip("set JUNO_TEST_UPGRADE_FROM_SCAN_BIN, JUNO_TEST_UPGRADE_FROM_PAY_BIN and JUNO_TEST_JUNO_SCAN_BIN")
	}
	newPayBin := filepath.Join("..", "..", "bin", "juno-pay-server")
	for _, p := range []string{oldScanBin, oldPayBin, newScanBin, newPayBin} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("missing binary %s: %v", p, err)
		}
	}
	nu62Height := int64(0)
	if v := strings.TrimSpace(os.Getenv("JUNO_TEST_NU62_HEIGHT")); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			t.Fatalf("JUNO_TEST_NU62_HEIGHT: %v", err)
		}
		nu62Height = n
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()

	jd, err := containers.StartJunocashd(ctx)
	if err != nil {
		t.Fatalf("StartJunocashd: %v", err)
	}
	defer func() { _ = jd.Terminate(context.Background()) }()

	_, merchantUA, merchantUFVK := mustCreateWalletAndUFVK(t, ctx, jd)
	uaHRP := strings.SplitN(merchantUA, "1", 2)[0]
	_, fundUA, fundUFVK := mustCreateWalletAndUFVK(t, ctx, jd)

	// Persistent "volumes".
	volume := t.TempDir()
	scanDBPath := filepath.Join(volume, "juno-scan", "db")
	payDataDir := filepath.Join(volume, "pay")

	scanPort, err := testutil.FreePort()
	if err != nil {
		t.Fatalf("FreePort: %v", err)
	}
	scanURL := "http://127.0.0.1:" + strconv.Itoa(scanPort)
	scanArgs := []string{
		"-listen", "127.0.0.1:" + strconv.Itoa(scanPort),
		"-db-driver", "rocksdb",
		"-db-path", scanDBPath,
		"-rpc-url", jd.RPCURL,
		"-rpc-user", jd.RPCUser,
		"-rpc-pass", jd.RPCPassword,
		"-ua-hrp", uaHRP,
		"-poll-interval", "100ms",
		"-confirmations", "100",
	}
	payPort, err := testutil.FreePort()
	if err != nil {
		t.Fatalf("FreePort: %v", err)
	}
	payURL := "http://127.0.0.1:" + strconv.Itoa(payPort)
	var keyRaw [32]byte
	if _, err := rand.Read(keyRaw[:]); err != nil {
		t.Fatalf("rand: %v", err)
	}
	payEnv := map[string]string{
		"JUNO_PAY_ADDR":           "127.0.0.1:" + strconv.Itoa(payPort),
		"JUNO_PAY_ADMIN_PASSWORD": "pw",
		"JUNO_PAY_DATA_DIR":       payDataDir,
		"JUNO_PAY_STORE_DRIVER":   "sqlite",
		"JUNO_PAY_STORE_PREFIX":   "",
		"JUNO_PAY_TOKEN_KEY_HEX":  hex.EncodeToString(keyRaw[:]),
		"JUNO_CASHD_RPC_URL":      jd.RPCURL,
		"JUNO_CASHD_RPC_USER":     jd.RPCUser,
		"JUNO_CASHD_RPC_PASS":     jd.RPCPassword,
		"JUNO_SCAN_URL":           scanURL,
		"JUNO_PAY_SCAN_POLL_MS":   "200",
	}

	var (
		scanProc *testutil.Process
		payProc  *testutil.Process
	)
	defer func() {
		if payProc != nil {
			_ = payProc.Terminate(context.Background())
		}
		if scanProc != nil {
			_ = scanProc.Terminate(context.Background())
		}
	}()
	startScan := func(bin string) {
		t.Helper()
		p, err := testutil.StartProcess(ctx, bin, scanArgs, nil)
		if err != nil {
			t.Fatalf("StartProcess(%s): %v", bin, err)
		}
		scanProc = p
		readyCtx, cancel := context.WithTimeout(ctx, 120*time.Second)
		defer cancel()
		if err := testutil.WaitForHTTP200(readyCtx, scanURL+"/v1/health"); err != nil {
			t.Fatalf("juno-scan (%s) not ready: %v\n%s", bin, err, p.Logs())
		}
	}
	stopScan := func() {
		t.Helper()
		if err := scanProc.Terminate(ctx); err != nil {
			t.Fatalf("stop juno-scan: %v", err)
		}
		scanProc = nil
	}
	startPay := func(bin string) {
		t.Helper()
		p, err := testutil.StartProcess(ctx, bin, nil, payEnv)
		if err != nil {
			t.Fatalf("StartProcess(%s): %v", bin, err)
		}
		payProc = p
		readyCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
		defer cancel()
		if err := testutil.WaitForHTTP200(readyCtx, payURL+"/v1/status"); err != nil {
			t.Fatalf("pay server (%s) not ready: %v\n%s", bin, err, p.Logs())
		}
	}
	stopPay := func() {
		t.Helper()
		if err := payProc.Terminate(ctx); err != nil {
			t.Fatalf("stop pay server: %v", err)
		}
		payProc = nil
	}

	// Webhook receiver: verifies HMAC and counts successful deliveries per CloudEvent id.
	const webhookSecret = "upgrade-webhook-secret"
	var (
		whMu        sync.Mutex
		whDelivered = map[string]int{}             // event id -> deliveries
		whByType    = map[string]map[string]bool{} // type -> invoice subject -> seen
		whEvents    = map[string]domain.CloudEvent{}
	)
	webhook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mac := hmac.New(sha256.New, []byte(webhookSecret))
		_, _ = mac.Write(body)
		if r.Header.Get("X-Juno-Signature") != "sha256="+hex.EncodeToString(mac.Sum(nil)) {
			t.Errorf("invalid webhook signature")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var ev domain.CloudEvent
		if err := json.Unmarshal(body, &ev); err != nil {
			t.Errorf("decode webhook: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		whMu.Lock()
		whDelivered[ev.ID]++
		whEvents[ev.ID] = ev
		if whByType[ev.Type] == nil {
			whByType[ev.Type] = map[string]bool{}
		}
		whByType[ev.Type][ev.Subject] = true
		whMu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer webhook.Close()
	webhookSeen := func(typ, invoiceID string) bool {
		whMu.Lock()
		defer whMu.Unlock()
		return whByType[typ]["invoice/"+invoiceID]
	}
	assertNoDuplicateWebhooks := func(stage string) int {
		t.Helper()
		whMu.Lock()
		defer whMu.Unlock()
		for id, n := range whDelivered {
			if n != 1 {
				t.Fatalf("%s: webhook event %s (%s %s) delivered %d times", stage, id, whEvents[id].Type, whEvents[id].Subject, n)
			}
		}
		return len(whDelivered)
	}

	client := mustClient(t)
	type outbound struct {
		Events []domain.CloudEvent `json:"events"`
	}
	countOutbound := func(merchantID string) map[string]int {
		t.Helper()
		mustAdminLogin(t, ctx, client, payURL, "pw")
		var out outbound
		mustPayJSON(t, ctx, client, http.MethodGet, payURL+"/v1/admin/events?merchant_id="+merchantID+"&limit=500", nil, http.StatusOK, &out)
		counts := map[string]int{}
		for _, e := range out.Events {
			counts[e.Type+" "+e.Subject]++
		}
		return counts
	}
	type scannerStatus struct {
		Connected       bool    `json:"connected"`
		Cursor          int64   `json:"last_cursor_applied"`
		LastEventAt     *string `json:"last_event_at"`
		Status          *string `json:"status"`
		Ready           *bool   `json:"ready"`
		ScannedHeight   *int64  `json:"scanned_height"`
		EventEpoch      *string `json:"event_epoch"`
		HistoryComplete *bool   `json:"history_complete"`
	}
	// getStatus reads the public /v1/status scanner block.
	getStatus := func() scannerStatus {
		t.Helper()
		var st struct {
			Scanner scannerStatus `json:"scanner"`
		}
		mustPayJSON(t, ctx, client, http.MethodGet, payURL+"/v1/status", nil, http.StatusOK, &st)
		return st.Scanner
	}
	// assertPublicStatusMinimal checks the upgraded public /v1/status exposes only the v1.2 scanner fields.
	assertPublicStatusMinimal := func() scannerStatus {
		t.Helper()
		var st struct {
			Scanner map[string]json.RawMessage `json:"scanner"`
		}
		mustPayJSON(t, ctx, client, http.MethodGet, payURL+"/v1/status", nil, http.StatusOK, &st)
		for k := range st.Scanner {
			switch k {
			case "connected", "last_cursor_applied", "last_event_at":
			default:
				t.Fatalf("public /v1/status scanner leaks %q: %v", k, st.Scanner)
			}
		}
		return getStatus()
	}
	// getAdminStatus reads the authenticated /v1/admin/status scanner block (with health details).
	getAdminStatus := func() scannerStatus {
		t.Helper()
		mustAdminLogin(t, ctx, client, payURL, "pw")
		var st struct {
			Scanner scannerStatus `json:"scanner"`
		}
		mustPayJSON(t, ctx, client, http.MethodGet, payURL+"/v1/admin/status", nil, http.StatusOK, &st)
		return st.Scanner
	}
	payInvoice := func(addr string) {
		t.Helper()
		opid := mustSendMany(t, ctx, jd, fundUA, addr, "0.01")
		mustWaitOpSuccess(t, ctx, jd, opid)
		mustCLI(t, ctx, jd, "generate", "1")
	}
	blockCount := func() int64 {
		t.Helper()
		n, err := strconv.ParseInt(strings.TrimSpace(string(mustCLIBytes(t, ctx, jd, "getblockcount"))), 10, 64)
		if err != nil {
			t.Fatalf("getblockcount: %v", err)
		}
		return n
	}

	// ---- Baseline: juno-scan 7e4a2819 + pay server v1.2 ----
	startScan(oldScanBin)
	startPay(oldPayBin)
	mustAdminLogin(t, ctx, client, payURL, "pw")
	merchantID := mustAdminCreateMerchant(t, ctx, client, payURL, "acme")
	mustAdminSetWallet(t, ctx, client, payURL, merchantID, "w1", merchantUFVK, uaHRP)
	apiKey := mustAdminCreateAPIKey(t, ctx, client, payURL, merchantID)
	var sink struct {
		SinkID string `json:"sink_id"`
	}
	mustPayJSON(t, ctx, client, http.MethodPost, payURL+"/v1/admin/event-sinks", map[string]any{
		"merchant_id": merchantID,
		"kind":        "webhook",
		"config":      map[string]any{"url": webhook.URL, "secret": webhookSecret},
	}, http.StatusCreated, &sink)

	inv1, tok1, addr1 := mustCreateInvoiceOrder(t, ctx, payURL, apiKey, "order-1")
	mustWaitScannerWallet(t, ctx, scanURL, "w1")
	mustCLI(t, ctx, jd, "generate", "101")
	fromTAddr := mustCoinbaseAddress(t, ctx, jd)
	opid := mustCLIStringOrOpID(t, ctx, jd, "z_shieldcoinbase", fromTAddr, fundUA)
	mustWaitOpSuccess(t, ctx, jd, opid)
	mustCLI(t, ctx, jd, "generate", "2")
	mustWaitOrchardBalanceForViewingKey(t, ctx, jd, fundUFVK, 2)

	payInvoice(addr1) // Invoice #1 = first address (AddressIndex 0)
	mustCLI(t, ctx, jd, "generate", "4")
	mustWaitInvoiceConfirmed(t, ctx, payURL, inv1, tok1, 1_000_000)
	mustEventually(t, ctx, "invoice #1 webhooks (baseline)", func() bool {
		return webhookSeen(string(domain.InvoiceEventDepositConfirmed), inv1) && webhookSeen(string(domain.InvoiceEventInvoicePaid), inv1)
	})
	baselineOutbound := countOutbound(merchantID)
	baselineStatus := getStatus()
	if baselineStatus.LastEventAt == nil || baselineStatus.Cursor <= 0 {
		t.Fatalf("baseline scanner status: %+v", baselineStatus)
	}
	time.Sleep(2 * time.Second) // let the outbox settle
	baselineWebhooks := assertNoDuplicateWebhooks("baseline")
	t.Logf("baseline: cursor=%d last_event_at=%s outbound=%v webhooks=%d", baselineStatus.Cursor, *baselineStatus.LastEventAt, baselineOutbound, baselineWebhooks)

	// ---- In-place upgrade on preserved volumes ----
	stopPay()
	stopScan()
	startScan(newScanBin) // RocksDB v2 -> v5 migration + event_epoch rotation
	sc, err := scanclient.New(scanURL)
	if err != nil {
		t.Fatalf("scanclient.New: %v", err)
	}
	health, err := sc.Health(ctx)
	if err != nil || !health.Connected() || !scanclient.IsValidEventEpoch(health.EventEpoch) {
		t.Fatalf("juno-scan v1.5.1 health after migration: %+v err=%v\n%s", health, err, scanProc.Logs())
	}
	historyComplete := "unknown"
	if health.HistoryComplete != nil {
		historyComplete = strconv.FormatBool(*health.HistoryComplete)
	}
	t.Logf("juno-scan v1.5.1 health after migration: status=%s history_complete=%s", health.Status, historyComplete)
	epochAfterMigration := health.EventEpoch

	startPay(newPayBin)
	var upgraded scannerStatus
	mustEventually(t, ctx, "pay server reconnects and adopts the new event_epoch", func() bool {
		upgraded = getAdminStatus()
		return upgraded.Connected && upgraded.EventEpoch != nil && *upgraded.EventEpoch == epochAfterMigration &&
			strings.Contains(payProc.Logs(), "resetting scan cursor")
	})
	if upgraded.LastEventAt == nil || mustParseTime(t, *upgraded.LastEventAt).Before(mustParseTime(t, *baselineStatus.LastEventAt)) {
		t.Fatalf("last_event_at regressed across upgrade: before=%s after=%v", *baselineStatus.LastEventAt, upgraded.LastEventAt)
	}
	// No history backfill after the v2->v5 migration: juno-scan stays degraded, and that must still
	// read as connected on both status endpoints.
	if upgraded.Status == nil || *upgraded.Status != "degraded" || upgraded.HistoryComplete == nil || *upgraded.HistoryComplete ||
		upgraded.ScannedHeight == nil {
		t.Fatalf("admin status after upgrade: want connected degraded history_complete=false with scanned_height: %+v", upgraded)
	}
	if pub := assertPublicStatusMinimal(); !pub.Connected {
		t.Fatalf("public /v1/status: degraded scanner must be connected: %+v", pub)
	}
	t.Logf("after upgrade: /v1/admin/status scanner connected=%v status=%s history_complete=%v scanned_height=%d",
		upgraded.Connected, *upgraded.Status, *upgraded.HistoryComplete, *upgraded.ScannedHeight)
	mustWaitInvoiceConfirmed(t, ctx, payURL, inv1, tok1, 1_000_000)
	time.Sleep(3 * time.Second) // give a replay a chance to (wrongly) emit
	if got := countOutbound(merchantID); !sameCounts(got, baselineOutbound) {
		t.Fatalf("upgrade changed invoice #1 events: before=%v after=%v", baselineOutbound, got)
	}
	if n := assertNoDuplicateWebhooks("after upgrade"); n != baselineWebhooks {
		t.Fatalf("upgrade delivered new webhooks: before=%d after=%d", baselineWebhooks, n)
	}

	// ---- Invoice #2 on the upgraded stack (post-NU6.2 when enabled) ----
	if nu62Height > 0 {
		if h := blockCount(); h < nu62Height {
			mustCLI(t, ctx, jd, "generate", strconv.FormatInt(nu62Height-h, 10))
		}
	}
	inv2, tok2, addr2 := mustCreateInvoiceOrder(t, ctx, payURL, apiKey, "order-2")
	payInvoice(addr2)
	mustCLI(t, ctx, jd, "generate", "4")
	mustWaitInvoiceConfirmed(t, ctx, payURL, inv2, tok2, 1_000_000)
	mustEventually(t, ctx, "invoice #2 webhooks", func() bool {
		return webhookSeen(string(domain.InvoiceEventDepositConfirmed), inv2) && webhookSeen(string(domain.InvoiceEventInvoicePaid), inv2)
	})

	// ---- juno-scan v1.5.1 restart: RotateEventEpoch on every start ----
	before := getStatus()
	stopScan()
	startScan(newScanBin)
	health, err = sc.Health(ctx)
	if err != nil || health.EventEpoch == "" || health.EventEpoch == epochAfterMigration {
		t.Fatalf("expected a rotated event_epoch after restart: %+v err=%v", health, err)
	}
	mustEventually(t, ctx, "pay server follows the rotated event_epoch", func() bool {
		s := getAdminStatus()
		return s.Connected && s.EventEpoch != nil && *s.EventEpoch == health.EventEpoch && s.Cursor >= before.Cursor
	})
	if pub := assertPublicStatusMinimal(); !pub.Connected {
		t.Fatalf("public /v1/status after juno-scan restart: %+v", pub)
	}
	inv3, tok3, addr3 := mustCreateInvoiceOrder(t, ctx, payURL, apiKey, "order-3")
	payInvoice(addr3)
	mustCLI(t, ctx, jd, "generate", "4")
	mustWaitInvoiceConfirmed(t, ctx, payURL, inv3, tok3, 1_000_000)
	mustEventually(t, ctx, "invoice #3 webhooks", func() bool {
		return webhookSeen(string(domain.InvoiceEventDepositConfirmed), inv3) && webhookSeen(string(domain.InvoiceEventInvoicePaid), inv3)
	})
	for _, inv := range []struct{ id, tok string }{{inv1, tok1}, {inv2, tok2}} {
		mustWaitInvoiceConfirmed(t, ctx, payURL, inv.id, inv.tok, 1_000_000)
	}

	time.Sleep(3 * time.Second)
	final := countOutbound(merchantID)
	for _, inv := range []string{inv1, inv2, inv3} {
		for _, typ := range []domain.InvoiceEventType{domain.InvoiceEventDepositDetected, domain.InvoiceEventDepositConfirmed, domain.InvoiceEventInvoicePaid} {
			if n := final[string(typ)+" invoice/"+inv]; n != 1 {
				t.Fatalf("invoice %s: %s events=%d want 1 (all=%v)\npay logs:\n%s", inv, typ, n, final, payProc.Logs())
			}
		}
	}
	total := 0
	for _, n := range final {
		total += n
	}
	if n := assertNoDuplicateWebhooks("final"); n != total {
		t.Fatalf("webhooks delivered=%d outbound events=%d", n, total)
	}
	if h := blockCount(); nu62Height > 0 && h <= nu62Height {
		t.Fatalf("NU6.2 not crossed: height=%d activation=%d", h, nu62Height)
	}
}

func mustParseTime(t *testing.T, v string) time.Time {
	t.Helper()
	ts, err := time.Parse(time.RFC3339Nano, v)
	if err != nil {
		t.Fatalf("parse time %q: %v", v, err)
	}
	return ts
}

func sameCounts(a, b map[string]int) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func mustCreateInvoiceOrder(t *testing.T, ctx context.Context, baseURL, apiKey, orderID string) (invoiceID, token, addr string) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"external_order_id": orderID, "amount_zat": 1_000_000})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/v1/invoices", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+apiKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("create invoice: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("create invoice status=%d body=%s", resp.StatusCode, b)
	}
	var out struct {
		Data struct {
			Invoice struct {
				InvoiceID string `json:"invoice_id"`
				Address   string `json:"address"`
			} `json:"invoice"`
			InvoiceToken string `json:"invoice_token"`
		} `json:"data"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	if out.Data.Invoice.InvoiceID == "" || out.Data.Invoice.Address == "" || out.Data.InvoiceToken == "" {
		t.Fatalf("invalid invoice response: %+v", out)
	}
	return out.Data.Invoice.InvoiceID, out.Data.InvoiceToken, out.Data.Invoice.Address
}
