// Package storetest holds store conformance checks shared by the in-memory, SQLite (unit) and
// Postgres/MySQL/MongoDB (integration) store tests.
package storetest

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Abdullah1738/juno-sdk-go/types"
	"github.com/JunoPayServer/juno-pay-server/internal/domain"
	"github.com/JunoPayServer/juno-pay-server/internal/store"
)

const (
	EpochA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	EpochB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// RunScanCursorSuite verifies juno-scan v1.5 event_epoch cursor semantics, replay idempotency and
// the duplicate wallet_id/UFVK defense against one store backend.
func RunScanCursorSuite(t *testing.T, newStore func(t *testing.T) store.Store) {
	t.Helper()

	t.Run("EpochResetReplayIsIdempotent", func(t *testing.T) {
		st := newStore(t)
		ctx := context.Background()

		fx := NewInvoiceFixture(t, st, "w1", "jview1suiteufvk1", "j1addr0", 100, 1)

		t1 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
		t2 := t1.Add(10 * time.Minute)

		mustApply(t, st, store.ScanEvent{WalletID: "w1", Cursor: 1, EventEpoch: EpochA, Kind: string(types.WalletEventKindDepositEvent), Height: 101, Payload: DepositPayload(t, "w1", "tx1", 0, "j1addr0", 100, 101), OccurredAt: t1})
		mustApply(t, st, store.ScanEvent{WalletID: "w1", Cursor: 2, EventEpoch: EpochA, Kind: string(types.WalletEventKindDepositConfirmed), Height: 101, Payload: DepositPayload(t, "w1", "tx1", 0, "j1addr0", 100, 101), OccurredAt: t2})
		if err := st.UpdateInvoiceConfirmations(ctx, 200); err != nil {
			t.Fatalf("UpdateInvoiceConfirmations: %v", err)
		}

		before := fx.Snapshot(t, st)
		if before.InvoiceStatus != domain.InvoiceConfirmed {
			t.Fatalf("invoice status=%q want confirmed", before.InvoiceStatus)
		}
		if before.DepositStatus != "confirmed" {
			t.Fatalf("deposit status=%q want confirmed", before.DepositStatus)
		}
		if before.InvoiceEvents != 4 {
			t.Fatalf("invoice events=%d want 4 (created, detected, confirmed, paid): %v", before.InvoiceEvents, before.InvoiceEventTypes)
		}
		if before.OutboundEvents != before.InvoiceEvents || before.Deliveries != before.InvoiceEvents {
			t.Fatalf("outbound=%d deliveries=%d want %d", before.OutboundEvents, before.Deliveries, before.InvoiceEvents)
		}

		state, err := st.GetScanCursorState(ctx, "w1")
		if err != nil {
			t.Fatalf("GetScanCursorState: %v", err)
		}
		if state.Cursor != 2 || state.EventEpoch != EpochA || state.LastEventAt == nil || !state.LastEventAt.Equal(t2) {
			t.Fatalf("state=%+v want cursor=2 epoch=A last_event_at=%s", state, t2)
		}

		// An event from another epoch must not be applied on top of the old cursor.
		err = st.ApplyScanEvent(ctx, store.ScanEvent{WalletID: "w1", Cursor: 3, EventEpoch: EpochB, Kind: string(types.WalletEventKindSpendEvent), Payload: json.RawMessage(`{}`), OccurredAt: t2})
		if !errors.Is(err, store.ErrEventEpochMismatch) || !errors.Is(err, store.ErrConflict) {
			t.Fatalf("ApplyScanEvent(other epoch) err=%v want ErrEventEpochMismatch", err)
		}

		if err := st.ResetScanCursor(ctx, "w1", EpochB); err != nil {
			t.Fatalf("ResetScanCursor: %v", err)
		}
		// Reset is idempotent.
		if err := st.ResetScanCursor(ctx, "w1", EpochB); err != nil {
			t.Fatalf("ResetScanCursor (again): %v", err)
		}
		state, err = st.GetScanCursorState(ctx, "w1")
		if err != nil {
			t.Fatalf("GetScanCursorState: %v", err)
		}
		if state.Cursor != 0 || state.EventEpoch != EpochB || state.LastEventAt == nil || !state.LastEventAt.Equal(t2) {
			t.Fatalf("after reset state=%+v want cursor=0 epoch=B last_event_at preserved %s", state, t2)
		}
		if _, lastEventAt, err := st.ScannerStatus(ctx); err != nil || lastEventAt == nil || !lastEventAt.Equal(t2) {
			t.Fatalf("ScannerStatus last_event_at=%v err=%v want %s", lastEventAt, err, t2)
		}

		// Replay the same history under the new epoch (renumbered ids, older timestamps).
		mustApply(t, st, store.ScanEvent{WalletID: "w1", Cursor: 1, EventEpoch: EpochB, Kind: string(types.WalletEventKindDepositEvent), Height: 101, Payload: DepositPayload(t, "w1", "tx1", 0, "j1addr0", 100, 101), OccurredAt: t1})
		mustApply(t, st, store.ScanEvent{WalletID: "w1", Cursor: 2, EventEpoch: EpochB, Kind: string(types.WalletEventKindDepositConfirmed), Height: 101, Payload: DepositPayload(t, "w1", "tx1", 0, "j1addr0", 100, 101), OccurredAt: t1})
		// Non-deposit kinds are ignored but advance the cursor.
		mustApply(t, st, store.ScanEvent{WalletID: "w1", Cursor: 3, EventEpoch: EpochB, Kind: string(types.WalletEventKindSpendEvent), Payload: json.RawMessage(`{"wallet_id":"w1"}`), OccurredAt: t1})
		mustApply(t, st, store.ScanEvent{WalletID: "w1", Cursor: 4, EventEpoch: EpochB, Kind: string(types.WalletEventKindOutgoingOutputExpired), Payload: json.RawMessage(`{"wallet_id":"w1"}`), OccurredAt: t1})
		if err := st.UpdateInvoiceConfirmations(ctx, 201); err != nil {
			t.Fatalf("UpdateInvoiceConfirmations: %v", err)
		}

		after := fx.Snapshot(t, st)
		if after.InvoiceStatus != domain.InvoiceConfirmed || after.DepositStatus != "confirmed" {
			t.Fatalf("after replay invoice=%q deposit=%q want confirmed/confirmed", after.InvoiceStatus, after.DepositStatus)
		}
		if after.InvoiceEvents != before.InvoiceEvents || after.OutboundEvents != before.OutboundEvents || after.Deliveries != before.Deliveries {
			t.Fatalf("replay duplicated events: before=%+v after=%+v", before, after)
		}
		if after.Deposits != 1 {
			t.Fatalf("deposits=%d want 1", after.Deposits)
		}

		state, err = st.GetScanCursorState(ctx, "w1")
		if err != nil {
			t.Fatalf("GetScanCursorState: %v", err)
		}
		if state.Cursor != 4 || state.EventEpoch != EpochB || state.LastEventAt == nil || !state.LastEventAt.Equal(t2) {
			t.Fatalf("after replay state=%+v want cursor=4 epoch=B last_event_at=%s (monotonic)", state, t2)
		}
		if cur, err := st.ScanCursor(ctx, "w1"); err != nil || cur != 4 {
			t.Fatalf("ScanCursor=%d err=%v want 4", cur, err)
		}
	})

	t.Run("FreshWalletAdoptsEpoch", func(t *testing.T) {
		st := newStore(t)
		ctx := context.Background()

		state, err := st.GetScanCursorState(ctx, "w-new")
		if err != nil {
			t.Fatalf("GetScanCursorState: %v", err)
		}
		if state.Cursor != 0 || state.EventEpoch != "" || state.LastEventAt != nil {
			t.Fatalf("zero state=%+v", state)
		}
		mustApply(t, st, store.ScanEvent{WalletID: "w-new", Cursor: 7, EventEpoch: EpochA, Kind: string(types.WalletEventKindSpendEvent), Payload: json.RawMessage(`{}`), OccurredAt: time.Now().UTC()})
		state, err = st.GetScanCursorState(ctx, "w-new")
		if err != nil {
			t.Fatalf("GetScanCursorState: %v", err)
		}
		if state.Cursor != 7 || state.EventEpoch != EpochA {
			t.Fatalf("state=%+v want cursor=7 epoch=A", state)
		}
		// Legacy (epoch-less) events keep the stored epoch.
		mustApply(t, st, store.ScanEvent{WalletID: "w-new", Cursor: 8, Kind: string(types.WalletEventKindSpendEvent), Payload: json.RawMessage(`{}`), OccurredAt: time.Now().UTC()})
		state, err = st.GetScanCursorState(ctx, "w-new")
		if err != nil {
			t.Fatalf("GetScanCursorState: %v", err)
		}
		if state.Cursor != 8 || state.EventEpoch != EpochA {
			t.Fatalf("state=%+v want cursor=8 epoch=A", state)
		}
		// Reset of an unknown wallet creates the row.
		if err := st.ResetScanCursor(ctx, "w-other", EpochB); err != nil {
			t.Fatalf("ResetScanCursor: %v", err)
		}
		state, err = st.GetScanCursorState(ctx, "w-other")
		if err != nil {
			t.Fatalf("GetScanCursorState: %v", err)
		}
		if state.Cursor != 0 || state.EventEpoch != EpochB || state.LastEventAt != nil {
			t.Fatalf("state=%+v want cursor=0 epoch=B no last_event_at", state)
		}
	})

	t.Run("WalletIDAndUFVKBoundToOneMerchant", func(t *testing.T) {
		st := newStore(t)
		ctx := context.Background()

		m1 := mustMerchant(t, st, "m1")
		m2 := mustMerchant(t, st, "m2")
		if _, err := st.SetMerchantWallet(ctx, m1.MerchantID, wallet("wallet-a", "jview1ufvka")); err != nil {
			t.Fatalf("SetMerchantWallet(m1): %v", err)
		}
		for _, w := range []store.MerchantWallet{
			wallet("wallet-a", "jview1ufvkb"), // same wallet_id
			wallet("wallet-b", "jview1ufvka"), // same ufvk
		} {
			_, err := st.SetMerchantWallet(ctx, m2.MerchantID, w)
			if !errors.Is(err, store.ErrWalletInUse) || !errors.Is(err, store.ErrConflict) {
				t.Fatalf("SetMerchantWallet(m2, %s/%s) err=%v want ErrWalletInUse", w.WalletID, w.UFVK, err)
			}
		}
		if _, ok, err := st.GetMerchantWallet(ctx, m2.MerchantID); err != nil || ok {
			t.Fatalf("m2 wallet ok=%v err=%v want none", ok, err)
		}
		if _, err := st.SetMerchantWallet(ctx, m2.MerchantID, wallet("wallet-b", "jview1ufvkb")); err != nil {
			t.Fatalf("SetMerchantWallet(m2 distinct): %v", err)
		}
		_, err := st.SetMerchantWallet(ctx, m2.MerchantID, wallet("wallet-c", "jview1ufvkc"))
		if !errors.Is(err, store.ErrConflict) || errors.Is(err, store.ErrWalletInUse) {
			t.Fatalf("SetMerchantWallet(m2 again) err=%v want plain ErrConflict (immutable)", err)
		}
		wallets, err := st.ListMerchantWallets(ctx)
		if err != nil || len(wallets) != 2 {
			t.Fatalf("ListMerchantWallets=%d err=%v want 2", len(wallets), err)
		}
	})
}

// InvoiceFixture is a merchant with a webhook sink, a wallet and one invoice.
type InvoiceFixture struct {
	MerchantID string
	InvoiceID  string
}

type FixtureSnapshot struct {
	InvoiceStatus     domain.InvoiceStatus
	DepositStatus     string
	Deposits          int
	InvoiceEvents     int
	InvoiceEventTypes []string
	OutboundEvents    int
	Deliveries        int
}

func NewInvoiceFixture(t *testing.T, st store.Store, walletID, ufvk, address string, amountZat int64, requiredConfirmations int32) InvoiceFixture {
	t.Helper()
	ctx := context.Background()
	m := mustMerchant(t, st, "acme-"+walletID)
	if _, err := st.SetMerchantWallet(ctx, m.MerchantID, wallet(walletID, ufvk)); err != nil {
		t.Fatalf("SetMerchantWallet: %v", err)
	}
	if _, err := st.CreateEventSink(ctx, store.EventSinkCreate{
		MerchantID: m.MerchantID,
		Kind:       domain.EventSinkWebhook,
		Config:     json.RawMessage(`{"url":"https://example.com/webhook","secret":"s3cr3t"}`),
	}); err != nil {
		t.Fatalf("CreateEventSink: %v", err)
	}
	inv, _, err := st.CreateInvoice(ctx, store.InvoiceCreate{
		MerchantID:            m.MerchantID,
		ExternalOrderID:       "order-" + walletID,
		WalletID:              walletID,
		AddressIndex:          0,
		Address:               address,
		CreatedAfterHeight:    100,
		CreatedAfterHash:      "h100",
		AmountZat:             amountZat,
		RequiredConfirmations: requiredConfirmations,
		Policies:              defaultPolicies(),
	})
	if err != nil {
		t.Fatalf("CreateInvoice: %v", err)
	}
	return InvoiceFixture{MerchantID: m.MerchantID, InvoiceID: inv.InvoiceID}
}

func (fx InvoiceFixture) Snapshot(t *testing.T, st store.Store) FixtureSnapshot {
	t.Helper()
	ctx := context.Background()
	var out FixtureSnapshot

	inv, ok, err := st.GetInvoice(ctx, fx.InvoiceID)
	if err != nil || !ok {
		t.Fatalf("GetInvoice ok=%v err=%v", ok, err)
	}
	out.InvoiceStatus = inv.Status

	deps, _, err := st.ListDeposits(ctx, store.DepositFilter{MerchantID: fx.MerchantID, Limit: 1000})
	if err != nil {
		t.Fatalf("ListDeposits: %v", err)
	}
	out.Deposits = len(deps)
	var statuses []string
	for _, d := range deps {
		statuses = append(statuses, string(d.Status))
	}
	out.DepositStatus = strings.Join(statuses, ",")

	evs, _, err := st.ListInvoiceEvents(ctx, fx.InvoiceID, 0, 1000)
	if err != nil {
		t.Fatalf("ListInvoiceEvents: %v", err)
	}
	out.InvoiceEvents = len(evs)
	for _, e := range evs {
		out.InvoiceEventTypes = append(out.InvoiceEventTypes, string(e.Type))
	}

	obs, _, err := st.ListOutboundEvents(ctx, fx.MerchantID, 0, 1000)
	if err != nil {
		t.Fatalf("ListOutboundEvents: %v", err)
	}
	out.OutboundEvents = len(obs)

	dels, err := st.ListEventDeliveries(ctx, store.EventDeliveryFilter{MerchantID: fx.MerchantID, Limit: 1000})
	if err != nil {
		t.Fatalf("ListEventDeliveries: %v", err)
	}
	out.Deliveries = len(dels)
	return out
}

// DepositPayload is a juno-scan deposit payload (valid for all four Deposit* kinds).
func DepositPayload(t *testing.T, walletID, txid string, actionIndex uint32, address string, amountZat uint64, height int64) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(types.DepositEventPayload{
		DepositEvent: types.DepositEvent{
			WalletID:         walletID,
			DiversifierIndex: 0,
			TxID:             txid,
			Height:           height,
			ActionIndex:      actionIndex,
			AmountZatoshis:   amountZat,
		},
		Origin:           types.DepositOriginExternal,
		RecipientAddress: address,
	})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	return b
}

func mustApply(t *testing.T, st store.Store, ev store.ScanEvent) {
	t.Helper()
	if err := st.ApplyScanEvent(context.Background(), ev); err != nil {
		t.Fatalf("ApplyScanEvent(cursor=%d kind=%s): %v", ev.Cursor, ev.Kind, err)
	}
}

func mustMerchant(t *testing.T, st store.Store, name string) domain.Merchant {
	t.Helper()
	m, err := st.CreateMerchant(context.Background(), name, domain.MerchantSettings{
		InvoiceTTLSeconds:     0,
		RequiredConfirmations: 1,
		Policies:              defaultPolicies(),
	})
	if err != nil {
		t.Fatalf("CreateMerchant: %v", err)
	}
	return m
}

func wallet(walletID, ufvk string) store.MerchantWallet {
	return store.MerchantWallet{WalletID: walletID, UFVK: ufvk, Chain: "regtest", UAHRP: "jregtest", CoinType: 8135}
}

func defaultPolicies() domain.InvoicePolicies {
	return domain.InvoicePolicies{
		LatePayment:    domain.LatePaymentMarkPaidLate,
		PartialPayment: domain.PartialPaymentAccept,
		Overpayment:    domain.OverpaymentMarkOverpaid,
	}
}
