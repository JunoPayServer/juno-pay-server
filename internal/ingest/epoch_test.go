package ingest

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Abdullah1738/juno-sdk-go/types"
	"github.com/JunoPayServer/juno-pay-server/internal/domain"
	"github.com/JunoPayServer/juno-pay-server/internal/scanclient"
	"github.com/JunoPayServer/juno-pay-server/internal/store"
	"github.com/JunoPayServer/juno-pay-server/internal/storetest"
)

const epochC = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"

type fakeEvent struct {
	ID        int64           `json:"id"`
	Kind      string          `json:"kind"`
	Height    int64           `json:"height"`
	Payload   json.RawMessage `json:"payload"`
	CreatedAt time.Time       `json:"created_at"`
}

// fakeScan mimics juno-scan v1.5.1 GET /v1/wallets/{id}/events and POST /v1/wallets.
type fakeScan struct {
	mu             sync.Mutex
	epoch          string
	journal        map[string][]fakeEvent // wallet_id -> events (id order)
	visible        map[string]int         // wallet_id -> number of journal events served (0 = all)
	upsertConflict map[string]bool
	journalChanged int // number of "event journal changed" 409s to serve
	rotateAfter    int // rotate epoch to rotateTo after this many successful event pages (0 = never)
	rotateTo       string
	pagesServed    int
	cursor409s     int
}

func newFakeScan(epoch string) *fakeScan {
	return &fakeScan{
		epoch:          epoch,
		journal:        make(map[string][]fakeEvent),
		visible:        make(map[string]int),
		upsertConflict: make(map[string]bool),
	}
}

func (f *fakeScan) set(walletID string, evs ...fakeEvent) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.journal[walletID] = evs
	f.visible[walletID] = 0
}

func (f *fakeScan) reveal(walletID string, n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.visible[walletID] = n
}

func (f *fakeScan) setEpoch(epoch string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.epoch = epoch
}

func (f *fakeScan) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/v1/wallets":
		var req struct {
			WalletID string `json:"wallet_id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if f.upsertConflict[req.WalletID] {
			http.Error(w, "store: ufvk already registered", http.StatusConflict)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok"})
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/wallets/") && strings.HasSuffix(r.URL.Path, "/events"):
		walletID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/wallets/"), "/events")
		if f.journalChanged > 0 {
			f.journalChanged--
			http.Error(w, "event journal changed; retry", http.StatusConflict)
			return
		}
		cursor, _ := strconv.ParseInt(r.URL.Query().Get("cursor"), 10, 64)
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		evs := f.journal[walletID]
		if n := f.visible[walletID]; n > 0 && n < len(evs) {
			evs = evs[:n]
		}
		var maxID int64
		if len(evs) > 0 {
			maxID = evs[len(evs)-1].ID
		}
		if cursor > maxID {
			f.cursor409s++
			http.Error(w, "event cursor exceeds durable journal; verify event_epoch and reset cursor", http.StatusConflict)
			return
		}
		out := []fakeEvent{}
		next := cursor
		for _, e := range evs {
			if e.ID <= cursor {
				continue
			}
			if limit > 0 && len(out) >= limit {
				break
			}
			out = append(out, e)
			next = e.ID
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"event_epoch": f.epoch, "events": out, "next_cursor": next})
		f.pagesServed++
		if f.rotateAfter > 0 && f.pagesServed == f.rotateAfter {
			f.epoch = f.rotateTo
		}
	default:
		http.NotFound(w, r)
	}
}

func newTestIngestor(t *testing.T, st store.Store, f *fakeScan) *Ingestor {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	sc, err := scanclient.New(srv.URL)
	if err != nil {
		t.Fatalf("scanclient.New: %v", err)
	}
	ing, err := New(st, sc, 10*time.Millisecond)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ing.retryBackoff = time.Millisecond
	return ing
}

func depEv(t *testing.T, id int64, kind types.WalletEventKind, walletID, txid, addr string, amount uint64, height int64, at time.Time) fakeEvent {
	t.Helper()
	return fakeEvent{ID: id, Kind: string(kind), Height: height, Payload: storetest.DepositPayload(t, walletID, txid, 0, addr, amount, height), CreatedAt: at}
}

func otherEv(id int64, kind types.WalletEventKind, at time.Time) fakeEvent {
	return fakeEvent{ID: id, Kind: string(kind), Height: 1, Payload: json.RawMessage(`{"wallet_id":"w1","txid":"ffff"}`), CreatedAt: at}
}

func mustSync(t *testing.T, ing *Ingestor) {
	t.Helper()
	if err := ing.Sync(context.Background()); err != nil {
		t.Fatalf("Sync: %v", err)
	}
}

func mustState(t *testing.T, st store.Store, walletID string) store.ScanCursorState {
	t.Helper()
	s, err := st.GetScanCursorState(context.Background(), walletID)
	if err != nil {
		t.Fatalf("GetScanCursorState: %v", err)
	}
	return s
}

func confirmAt(t *testing.T, st store.Store, height int64) {
	t.Helper()
	if err := st.UpdateInvoiceConfirmations(context.Background(), height); err != nil {
		t.Fatalf("UpdateInvoiceConfirmations: %v", err)
	}
}

// juno-scan v1.5.1 rotates event_epoch on every start (RotateEventEpoch in prepareStoreForStartup).
// The pay server must reset its cursor, replay from 0, create no duplicate events/webhooks and keep
// last_event_at.
func TestSync_EpochRotationReplaysIdempotently(t *testing.T) {
	st := store.NewMem()
	fx := storetest.NewInvoiceFixture(t, st, "w1", "jview1ufvk1", "j1addr0", 100, 1)
	t1 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(5 * time.Minute)

	f := newFakeScan(storetest.EpochA)
	f.set("w1",
		depEv(t, 1, types.WalletEventKindDepositEvent, "w1", "tx1", "j1addr0", 100, 101, t1),
		depEv(t, 2, types.WalletEventKindDepositConfirmed, "w1", "tx1", "j1addr0", 100, 101, t2),
	)
	ing := newTestIngestor(t, st, f)

	mustSync(t, ing)
	confirmAt(t, st, 200)
	before := fx.Snapshot(t, st)
	if before.InvoiceStatus != domain.InvoiceConfirmed || before.InvoiceEvents != 4 {
		t.Fatalf("before=%+v", before)
	}
	if s := mustState(t, st, "w1"); s.Cursor != 2 || s.EventEpoch != storetest.EpochA || s.LastEventAt == nil || !s.LastEventAt.Equal(t2) {
		t.Fatalf("state=%+v", s)
	}

	f.setEpoch(storetest.EpochB) // juno-scan restart
	mustSync(t, ing)
	confirmAt(t, st, 201)

	after := fx.Snapshot(t, st)
	if after.InvoiceStatus != domain.InvoiceConfirmed || after.DepositStatus != "confirmed" {
		t.Fatalf("after=%+v", after)
	}
	if after.InvoiceEvents != before.InvoiceEvents || after.OutboundEvents != before.OutboundEvents || after.Deliveries != before.Deliveries {
		t.Fatalf("duplicate events/webhooks: before=%+v after=%+v", before, after)
	}
	if s := mustState(t, st, "w1"); s.Cursor != 2 || s.EventEpoch != storetest.EpochB || s.LastEventAt == nil || !s.LastEventAt.Equal(t2) {
		t.Fatalf("state=%+v want cursor=2 epoch=B last_event_at=%s", s, t2)
	}

	// Steady state: a new event under the same epoch is applied incrementally.
	f.set("w1",
		depEv(t, 1, types.WalletEventKindDepositEvent, "w1", "tx1", "j1addr0", 100, 101, t1),
		depEv(t, 2, types.WalletEventKindDepositConfirmed, "w1", "tx1", "j1addr0", 100, 101, t2),
		otherEv(3, types.WalletEventKindSpendEvent, t2.Add(time.Minute)),
	)
	mustSync(t, ing)
	if s := mustState(t, st, "w1"); s.Cursor != 3 || s.EventEpoch != storetest.EpochB || !s.LastEventAt.Equal(t2.Add(time.Minute)) {
		t.Fatalf("state=%+v want cursor=3", s)
	}
}

// juno-scan v2->v5 migration deletes legacy Deposit* journal rows: the stored cursor exceeds the
// durable journal (HTTP 409). The pay server must reset and replay without touching settled invoices.
func TestSync_CursorExceedsJournalSelfHeals(t *testing.T) {
	st := store.NewMem()
	fx := storetest.NewInvoiceFixture(t, st, "w1", "jview1ufvk1", "j1addr0", 100, 1)
	t1 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	f := newFakeScan(storetest.EpochA)
	f.set("w1",
		depEv(t, 1, types.WalletEventKindDepositEvent, "w1", "tx1", "j1addr0", 100, 101, t1),
		depEv(t, 2, types.WalletEventKindDepositConfirmed, "w1", "tx1", "j1addr0", 100, 101, t1),
		otherEv(3, types.WalletEventKindSpendEvent, t1),
	)
	ing := newTestIngestor(t, st, f)
	mustSync(t, ing)
	confirmAt(t, st, 200)
	before := fx.Snapshot(t, st)

	// Migration: legacy deposit rows deleted, epoch rotated; one new non-deposit event.
	f.setEpoch(epochC)
	f.set("w1", otherEv(1, types.WalletEventKindOutgoingOutputEvent, t1))
	mustSync(t, ing)

	if f.cursor409s == 0 {
		t.Fatalf("expected a cursor-exceeds-journal 409")
	}
	after := fx.Snapshot(t, st)
	if after.InvoiceStatus != domain.InvoiceConfirmed || after.DepositStatus != "confirmed" ||
		after.InvoiceEvents != before.InvoiceEvents || after.OutboundEvents != before.OutboundEvents {
		t.Fatalf("before=%+v after=%+v", before, after)
	}
	if s := mustState(t, st, "w1"); s.Cursor != 1 || s.EventEpoch != epochC || s.LastEventAt == nil || !s.LastEventAt.Equal(t1) {
		t.Fatalf("state=%+v want cursor=1 epoch=C", s)
	}

	// New invoice payment after the migration confirms normally.
	fx2Inv, _, err := st.CreateInvoice(context.Background(), store.InvoiceCreate{
		MerchantID: fx.MerchantID, ExternalOrderID: "order-2", WalletID: "w1", AddressIndex: 1, Address: "j1addr1",
		CreatedAfterHeight: 300, CreatedAfterHash: "h300", AmountZat: 50, RequiredConfirmations: 1,
		Policies: domain.InvoicePolicies{LatePayment: domain.LatePaymentMarkPaidLate, PartialPayment: domain.PartialPaymentAccept, Overpayment: domain.OverpaymentMarkOverpaid},
	})
	if err != nil {
		t.Fatalf("CreateInvoice: %v", err)
	}
	f.set("w1",
		otherEv(1, types.WalletEventKindOutgoingOutputEvent, t1),
		depEv(t, 2, types.WalletEventKindDepositEvent, "w1", "tx2", "j1addr1", 50, 301, t1.Add(time.Hour)),
	)
	mustSync(t, ing)
	confirmAt(t, st, 301)
	inv2, _, err := st.GetInvoice(context.Background(), fx2Inv.InvoiceID)
	if err != nil || inv2.Status != domain.InvoiceConfirmed {
		t.Fatalf("invoice #2 status=%q err=%v", inv2.Status, err)
	}
}

// A v1.2 database has cursors without event_epoch: the first sync against an epoch-aware scanner
// resets them (cursor ids are not comparable across epochs).
func TestSync_LegacyCursorWithoutEpochResets(t *testing.T) {
	st := store.NewMem()
	fx := storetest.NewInvoiceFixture(t, st, "w1", "jview1ufvk1", "j1addr0", 100, 1)
	t1 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	// Legacy cursor (no epoch) inside the new journal's id range: without a reset event 1 would be skipped.
	if err := st.ApplyScanEvent(context.Background(), store.ScanEvent{WalletID: "w1", Cursor: 1, Kind: "SpendEvent", Payload: json.RawMessage(`{}`), OccurredAt: t1}); err != nil {
		t.Fatalf("ApplyScanEvent: %v", err)
	}

	f := newFakeScan(storetest.EpochA)
	f.set("w1",
		depEv(t, 1, types.WalletEventKindDepositEvent, "w1", "tx1", "j1addr0", 100, 101, t1),
		depEv(t, 2, types.WalletEventKindDepositConfirmed, "w1", "tx1", "j1addr0", 100, 101, t1),
	)
	ing := newTestIngestor(t, st, f)
	mustSync(t, ing)
	confirmAt(t, st, 200)

	snap := fx.Snapshot(t, st)
	if snap.InvoiceStatus != domain.InvoiceConfirmed || snap.Deposits != 1 {
		t.Fatalf("snap=%+v (event id 1 must not be skipped by the legacy cursor)", snap)
	}
	if s := mustState(t, st, "w1"); s.Cursor != 2 || s.EventEpoch != storetest.EpochA {
		t.Fatalf("state=%+v", s)
	}
}

func TestSync_RetriesJournalChanged(t *testing.T) {
	st := store.NewMem()
	storetest.NewInvoiceFixture(t, st, "w1", "jview1ufvk1", "j1addr0", 100, 1)
	f := newFakeScan(storetest.EpochA)
	f.set("w1", otherEv(1, types.WalletEventKindSpendEvent, time.Now().UTC()))
	ing := newTestIngestor(t, st, f)

	f.journalChanged = journalChangedRetries
	mustSync(t, ing)
	if s := mustState(t, st, "w1"); s.Cursor != 1 {
		t.Fatalf("state=%+v", s)
	}

	f.set("w1", otherEv(1, types.WalletEventKindSpendEvent, time.Now().UTC()), otherEv(2, types.WalletEventKindSpendEvent, time.Now().UTC()))
	f.journalChanged = journalChangedRetries + 1
	err := ing.Sync(context.Background())
	if !errors.Is(err, scanclient.ErrEventJournalChanged) {
		t.Fatalf("Sync err=%v want ErrEventJournalChanged", err)
	}
	if s := mustState(t, st, "w1"); s.Cursor != 1 {
		t.Fatalf("cursor moved on failure: %+v", s)
	}
	mustSync(t, ing)
	if s := mustState(t, st, "w1"); s.Cursor != 2 {
		t.Fatalf("state=%+v", s)
	}
}

// One wallet juno-scan refuses (HTTP 409 duplicate UFVK) must not starve the others.
func TestSync_IsolatesPerWalletErrors(t *testing.T) {
	st := store.NewMem()
	storetest.NewInvoiceFixture(t, st, "w-bad", "jview1ufvkbad", "j1bad0", 100, 1)
	good := storetest.NewInvoiceFixture(t, st, "w1", "jview1ufvk1", "j1addr0", 100, 1)
	t1 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	f := newFakeScan(storetest.EpochA)
	f.upsertConflict["w-bad"] = true
	f.set("w1", depEv(t, 1, types.WalletEventKindDepositEvent, "w1", "tx1", "j1addr0", 100, 101, t1))
	ing := newTestIngestor(t, st, f)

	err := ing.Sync(context.Background())
	if !errors.Is(err, scanclient.ErrWalletConflict) || !strings.Contains(err.Error(), "w-bad") {
		t.Fatalf("Sync err=%v want ErrWalletConflict for w-bad", err)
	}
	if snap := good.Snapshot(t, st); snap.Deposits != 1 {
		t.Fatalf("healthy wallet not synced: %+v", snap)
	}
}

func TestSync_IgnoresNonDepositKinds(t *testing.T) {
	st := store.NewMem()
	fx := storetest.NewInvoiceFixture(t, st, "w1", "jview1ufvk1", "j1addr0", 100, 1)
	t1 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	f := newFakeScan(storetest.EpochA)
	f.set("w1",
		otherEv(1, types.WalletEventKindSpendEvent, t1),
		otherEv(2, types.WalletEventKindOutgoingOutputEvent, t1),
		depEv(t, 3, types.WalletEventKindDepositEvent, "w1", "tx1", "j1addr0", 100, 101, t1),
		otherEv(4, types.WalletEventKindOutgoingOutputExpired, t1),
		otherEv(5, types.WalletEventKindSpendConfirmed, t1),
	)
	f.reveal("w1", 4)
	ing := newTestIngestor(t, st, f)
	mustSync(t, ing)
	if s := mustState(t, st, "w1"); s.Cursor != 4 {
		t.Fatalf("state=%+v want cursor=4", s)
	}
	if snap := fx.Snapshot(t, st); snap.Deposits != 1 || snap.InvoiceEvents != 2 /* invoice.created + deposit.detected */ {
		t.Fatalf("snap=%+v", snap)
	}
	f.reveal("w1", 0)
	mustSync(t, ing) // incremental (non-replay) pass
	if s := mustState(t, st, "w1"); s.Cursor != 5 {
		t.Fatalf("state=%+v want cursor=5", s)
	}
}

// A replay must not re-walk a deposit's historical reorg (Orphaned -> re-mined): doing so would
// transiently zero a paid invoice and, once it is past expiry, emit a false invoice.expired webhook.
func TestSync_ReplayCoalescesHistoricalReorg(t *testing.T) {
	st := store.NewMem()
	ctx := context.Background()
	m, err := st.CreateMerchant(ctx, "acme", domain.MerchantSettings{RequiredConfirmations: 1, Policies: domain.InvoicePolicies{LatePayment: domain.LatePaymentMarkPaidLate, PartialPayment: domain.PartialPaymentAccept, Overpayment: domain.OverpaymentMarkOverpaid}})
	if err != nil {
		t.Fatalf("CreateMerchant: %v", err)
	}
	if _, err := st.SetMerchantWallet(ctx, m.MerchantID, store.MerchantWallet{WalletID: "w1", UFVK: "jview1ufvk1", Chain: "regtest", UAHRP: "jregtest", CoinType: 8135}); err != nil {
		t.Fatalf("SetMerchantWallet: %v", err)
	}
	expires := time.Now().UTC().Add(1500 * time.Millisecond)
	inv, _, err := st.CreateInvoice(ctx, store.InvoiceCreate{
		MerchantID: m.MerchantID, ExternalOrderID: "o1", WalletID: "w1", AddressIndex: 0, Address: "j1addr0",
		CreatedAfterHeight: 100, CreatedAfterHash: "h100", AmountZat: 100, RequiredConfirmations: 1,
		// manual_review keeps a fully paid invoice "confirmed" after expiry (mark_paid_late would
		// relabel it paid_late on any recompute, which is pre-existing behavior shared with Init).
		Policies:  domain.InvoicePolicies{LatePayment: domain.LatePaymentManualReview, PartialPayment: domain.PartialPaymentAccept, Overpayment: domain.OverpaymentMarkOverpaid},
		ExpiresAt: &expires,
	})
	if err != nil {
		t.Fatalf("CreateInvoice: %v", err)
	}
	t1 := time.Now().UTC()
	f := newFakeScan(storetest.EpochA)
	f.set("w1",
		depEv(t, 1, types.WalletEventKindDepositEvent, "w1", "tx1", "j1addr0", 100, 101, t1),
		depEv(t, 2, types.WalletEventKindDepositOrphaned, "w1", "tx1", "j1addr0", 100, 101, t1),
		depEv(t, 3, types.WalletEventKindDepositEvent, "w1", "tx1", "j1addr0", 100, 102, t1),
		depEv(t, 4, types.WalletEventKindDepositConfirmed, "w1", "tx1", "j1addr0", 100, 102, t1),
	)
	ing := newTestIngestor(t, st, f)
	// Original history, processed incrementally before expiry.
	for n := 1; n <= 4; n++ {
		f.reveal("w1", n)
		mustSync(t, ing)
	}
	confirmAt(t, st, 102)
	got, _, _ := st.GetInvoice(ctx, inv.InvoiceID)
	if got.Status != domain.InvoiceConfirmed {
		t.Fatalf("status=%q want confirmed", got.Status)
	}
	evsBefore, _, _ := st.ListInvoiceEvents(ctx, inv.InvoiceID, 0, 100)

	time.Sleep(time.Until(expires) + 100*time.Millisecond)

	f.setEpoch(storetest.EpochB)
	mustSync(t, ing)
	// Before any confirmation pass the deposit must still be confirmed.
	got, _, _ = st.GetInvoice(ctx, inv.InvoiceID)
	if got.Status != domain.InvoiceConfirmed {
		t.Fatalf("after replay status=%q want confirmed", got.Status)
	}
	evsAfter, _, _ := st.ListInvoiceEvents(ctx, inv.InvoiceID, 0, 100)
	if len(evsAfter) != len(evsBefore) {
		t.Fatalf("replay emitted events: before=%v after=%v", eventTypes(evsBefore), eventTypes(evsAfter))
	}
	for _, e := range evsAfter {
		if e.Type == domain.InvoiceEventInvoiceExpired {
			t.Fatalf("false invoice.expired emitted on replay")
		}
	}
}

// juno-scan restarting again while we replay: the pass stops (bounded) and the next pass recovers.
func TestSync_EpochChangesDuringReplayIsBounded(t *testing.T) {
	st := store.NewMem()
	fx := storetest.NewInvoiceFixture(t, st, "w1", "jview1ufvk1", "j1addr0", 100, 1)
	t1 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	f := newFakeScan(storetest.EpochA)
	f.set("w1",
		depEv(t, 1, types.WalletEventKindDepositEvent, "w1", "tx1", "j1addr0", 100, 101, t1),
		otherEv(2, types.WalletEventKindSpendEvent, t1),
	)
	ing := newTestIngestor(t, st, f)
	mustSync(t, ing)

	f.setEpoch(storetest.EpochB)
	f.rotateAfter = f.pagesServed + 2 // B for the first replay pages, then C
	f.rotateTo = epochC
	err := ing.Sync(context.Background())
	if err != nil && !strings.Contains(err.Error(), "event journal changed again") {
		t.Fatalf("Sync err=%v", err)
	}
	mustSync(t, ing)
	if s := mustState(t, st, "w1"); s.Cursor != 2 || s.EventEpoch != epochC {
		t.Fatalf("state=%+v want cursor=2 epoch=C", s)
	}
	if snap := fx.Snapshot(t, st); snap.Deposits != 1 || snap.InvoiceEvents != 2 /* invoice.created + deposit.detected */ {
		t.Fatalf("snap=%+v", snap)
	}
}

func TestCoalesceReplay(t *testing.T) {
	at := time.Now().UTC()
	evs := []scanclient.WalletEvent{
		{ID: 1, Kind: "DepositEvent", Payload: storetest.DepositPayload(t, "w1", "tx1", 0, "a", 1, 1), CreatedAt: at},
		{ID: 2, Kind: "SpendEvent", Payload: json.RawMessage(`{}`), CreatedAt: at},
		{ID: 3, Kind: "DepositEvent", Payload: storetest.DepositPayload(t, "w1", "tx2", 0, "b", 1, 1), CreatedAt: at},
		{ID: 4, Kind: "DepositOrphaned", Payload: storetest.DepositPayload(t, "w1", "tx1", 0, "a", 1, 1), CreatedAt: at},
		{ID: 5, Kind: "DepositEvent", Payload: json.RawMessage(`not json`), CreatedAt: at},
		{ID: 6, Kind: "DepositConfirmed", Payload: storetest.DepositPayload(t, "w1", "TX1", 0, "a", 1, 1), CreatedAt: at},
		{ID: 7, Kind: "OutgoingOutputExpired", Payload: json.RawMessage(`{}`), CreatedAt: at},
	}
	var ids []int64
	for _, e := range coalesceReplay(evs) {
		ids = append(ids, e.ID)
	}
	want := []int64{3, 5, 6, 7}
	if len(ids) != len(want) {
		t.Fatalf("ids=%v want %v", ids, want)
	}
	for i := range want {
		if ids[i] != want[i] {
			t.Fatalf("ids=%v want %v", ids, want)
		}
	}
	if coalesceReplay(nil) != nil {
		t.Fatalf("coalesceReplay(nil) != nil")
	}
}

// juno-sdk-go v1.5.0 (0328c96): the first invoice address (diversifier/address index 0) must keep
// diversifier_index on the wire.
func TestDepositPayload_DiversifierIndexZeroSerialized(t *testing.T) {
	b := storetest.DepositPayload(t, "w1", "tx1", 0, "j1addr0", 1, 1)
	if !strings.Contains(string(b), `"diversifier_index":0`) {
		t.Fatalf("payload omits diversifier_index 0: %s", b)
	}
	var p types.DepositEventPayload
	if err := json.Unmarshal(b, &p); err != nil || p.DiversifierIndex != 0 || p.Origin != types.DepositOriginExternal {
		t.Fatalf("decode: %+v err=%v", p, err)
	}
}

func eventTypes(evs []domain.InvoiceEvent) []string {
	out := make([]string, 0, len(evs))
	for _, e := range evs {
		out = append(out, string(e.Type))
	}
	return out
}
