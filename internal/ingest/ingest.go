package ingest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/Abdullah1738/juno-sdk-go/types"
	"github.com/JunoPayServer/juno-pay-server/internal/scanclient"
	"github.com/JunoPayServer/juno-pay-server/internal/store"
)

const (
	pageLimit = 200
	// journalChangedRetries bounds retries of HTTP 409 "event journal changed; retry".
	journalChangedRetries = 3
	// maxCursorResets bounds cursor resets (event_epoch change / invalidated cursor) per wallet per pass.
	maxCursorResets = 1
	// replayFlushThreshold bounds memory while coalescing a replay; a larger backlog is applied in
	// coalesced batches.
	replayFlushThreshold = 50_000
)

// ScanClient is the subset of the juno-scan client the ingestor uses.
type ScanClient interface {
	UpsertWallet(ctx context.Context, walletID, ufvk string) error
	ListWalletEventsPage(ctx context.Context, walletID string, afterID int64, limit int) (scanclient.EventPage, error)
}

type Ingestor struct {
	st   store.Store
	scan ScanClient

	pollInterval time.Duration
	retryBackoff time.Duration
}

func New(st store.Store, scan ScanClient, pollInterval time.Duration) (*Ingestor, error) {
	if st == nil {
		return nil, errors.New("ingest: store is nil")
	}
	if scan == nil {
		return nil, errors.New("ingest: scan client is nil")
	}
	if c, ok := scan.(*scanclient.Client); ok && c == nil {
		return nil, errors.New("ingest: scan client is nil")
	}
	if pollInterval <= 0 {
		pollInterval = 1 * time.Second
	}
	return &Ingestor{
		st:           st,
		scan:         scan,
		pollInterval: pollInterval,
		retryBackoff: 100 * time.Millisecond,
	}, nil
}

// Sync performs one full scan sync pass for all configured merchant wallets.
// A failing wallet (e.g. a juno-scan UFVK conflict) never prevents the other wallets from syncing;
// all per-wallet errors are returned joined.
func (i *Ingestor) Sync(ctx context.Context) error {
	wallets, err := i.st.ListMerchantWallets(ctx)
	if err != nil {
		return err
	}

	var errs []error
	seen := make(map[string]string, len(wallets))
	for _, w := range wallets {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		if ufvk, ok := seen[w.WalletID]; ok {
			if ufvk != w.UFVK {
				errs = append(errs, fmt.Errorf("ingest: wallet %s: bound to multiple ufvks: %w", w.WalletID, store.ErrConflict))
			}
			continue
		}
		seen[w.WalletID] = w.UFVK
		if err := i.syncWallet(ctx, w); err != nil {
			errs = append(errs, fmt.Errorf("ingest: wallet %s: %w", w.WalletID, err))
		}
	}
	return errors.Join(errs...)
}

func (i *Ingestor) syncWallet(ctx context.Context, w store.MerchantWallet) error {
	if err := i.scan.UpsertWallet(ctx, w.WalletID, w.UFVK); err != nil {
		return err
	}

	state, err := i.st.GetScanCursorState(ctx, w.WalletID)
	if err != nil {
		return err
	}
	cursor := state.Cursor
	epoch := state.EventEpoch

	// Replaying from cursor 0 (first sync, or after a reset) coalesces each deposit's history to its
	// latest event so replayed historical reorg events cannot transiently downgrade invoices.
	// Coalescing is best-effort: it works per replayFlushThreshold batch, and a replay that fails
	// mid-apply resumes next pass from the partly advanced cursor without coalescing. Applying is
	// idempotent either way; only a transient downgrade of an already-paid invoice is possible then.
	replay := cursor == 0
	var pending []scanclient.WalletEvent
	resets := 0

	reset := func(newEpoch, reason string) error {
		if resets >= maxCursorResets {
			return fmt.Errorf("event journal changed again during replay (event_epoch %q); will retry next pass", newEpoch)
		}
		resets++
		log.Printf("ingest: wallet %s: resetting scan cursor %d (event_epoch %q -> %q): %s; replaying from 0",
			w.WalletID, cursor, epoch, newEpoch, reason)
		if err := i.st.ResetScanCursor(ctx, w.WalletID, newEpoch); err != nil {
			return err
		}
		cursor = 0
		epoch = newEpoch
		replay = true
		pending = nil
		return nil
	}

	for {
		page, err := i.listPage(ctx, w.WalletID, cursor)
		if errors.Is(err, scanclient.ErrCursorInvalidated) {
			// Our cursor is beyond juno-scan's durable journal (e.g. journal rewritten by a juno-scan
			// migration or lost on crash). Re-read from 0 to learn the current epoch, then replay.
			page, err = i.listPage(ctx, w.WalletID, 0)
			if err != nil {
				return err
			}
			if err := reset(page.EventEpoch, "cursor exceeds juno-scan journal"); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}

		if page.EventEpoch != "" && page.EventEpoch != epoch {
			if epoch == "" && cursor == 0 {
				// Nothing applied yet under any epoch: adopt it.
				epoch = page.EventEpoch
			} else {
				// juno-scan rotated its event_epoch (every juno-scan start, and on journal migrations):
				// cursors from the old epoch are not comparable. Reset and replay from 0.
				fetchedAt := cursor
				if err := reset(page.EventEpoch, "juno-scan event_epoch changed"); err != nil {
					return err
				}
				if fetchedAt != 0 {
					continue
				}
			}
		}

		if len(page.Events) == 0 {
			break
		}

		before := cursor
		for _, e := range page.Events {
			if e.ID <= cursor {
				continue
			}
			if replay {
				pending = append(pending, e)
			} else if err := i.apply(ctx, w.WalletID, epoch, e); err != nil {
				return err
			}
			cursor = e.ID
		}
		if page.NextCursor > cursor {
			cursor = page.NextCursor
		}
		if cursor == before {
			return fmt.Errorf("juno-scan returned events without advancing past cursor %d", cursor)
		}

		if replay && len(pending) >= replayFlushThreshold {
			if err := i.applyReplay(ctx, w.WalletID, epoch, pending); err != nil {
				return err
			}
			pending = nil
		}
	}

	if replay && len(pending) > 0 {
		if err := i.applyReplay(ctx, w.WalletID, epoch, pending); err != nil {
			return err
		}
	}
	return nil
}

// listPage fetches one page, retrying juno-scan's transient "event journal changed" conflict.
func (i *Ingestor) listPage(ctx context.Context, walletID string, cursor int64) (scanclient.EventPage, error) {
	var lastErr error
	for attempt := 0; attempt <= journalChangedRetries; attempt++ {
		if attempt > 0 {
			t := time.NewTimer(time.Duration(attempt) * i.retryBackoff)
			select {
			case <-ctx.Done():
				t.Stop()
				return scanclient.EventPage{}, ctx.Err()
			case <-t.C:
			}
		}
		page, err := i.scan.ListWalletEventsPage(ctx, walletID, cursor, pageLimit)
		if err == nil {
			return page, nil
		}
		if !errors.Is(err, scanclient.ErrEventJournalChanged) {
			return scanclient.EventPage{}, err
		}
		lastErr = err
	}
	return scanclient.EventPage{}, lastErr
}

func (i *Ingestor) apply(ctx context.Context, walletID, epoch string, e scanclient.WalletEvent) error {
	return i.st.ApplyScanEvent(ctx, store.ScanEvent{
		WalletID:   walletID,
		Cursor:     e.ID,
		EventEpoch: epoch,
		Kind:       e.Kind,
		Height:     e.Height,
		Payload:    e.Payload,
		OccurredAt: e.CreatedAt,
	})
}

func (i *Ingestor) applyReplay(ctx context.Context, walletID, epoch string, evs []scanclient.WalletEvent) error {
	for _, e := range coalesceReplay(evs) {
		if err := i.apply(ctx, walletID, epoch, e); err != nil {
			return err
		}
	}
	return nil
}

type depositKey struct {
	walletID    string
	txid        string
	actionIndex uint32
}

func isDepositKind(kind string) bool {
	switch types.WalletEventKind(strings.TrimSpace(kind)) {
	case types.WalletEventKindDepositEvent,
		types.WalletEventKindDepositConfirmed,
		types.WalletEventKindDepositUnconfirmed,
		types.WalletEventKindDepositOrphaned:
		return true
	}
	return false
}

func depositKeyOf(e scanclient.WalletEvent) (depositKey, bool) {
	if !isDepositKind(e.Kind) {
		return depositKey{}, false
	}
	var p struct {
		WalletID    string `json:"wallet_id"`
		TxID        string `json:"txid"`
		ActionIndex uint32 `json:"action_index"`
	}
	if err := json.Unmarshal(e.Payload, &p); err != nil || strings.TrimSpace(p.TxID) == "" {
		return depositKey{}, false
	}
	return depositKey{walletID: p.WalletID, txid: strings.ToLower(strings.TrimSpace(p.TxID)), actionIndex: p.ActionIndex}, true
}

// coalesceReplay reduces a replayed, id-ordered event list to the latest event per deposit
// (wallet_id, txid, action_index), preserving id order. Non-deposit events (Spend*, OutgoingOutput*)
// are dropped except the final event, which is kept so the cursor still advances to the journal tip.
// Deposit events whose payload cannot be keyed are kept as-is.
func coalesceReplay(evs []scanclient.WalletEvent) []scanclient.WalletEvent {
	if len(evs) == 0 {
		return nil
	}
	keys := make([]depositKey, len(evs))
	keyed := make([]bool, len(evs))
	last := make(map[depositKey]int, len(evs))
	for idx, e := range evs {
		if k, ok := depositKeyOf(e); ok {
			keys[idx], keyed[idx] = k, true
			last[k] = idx
		}
	}
	out := make([]scanclient.WalletEvent, 0, len(last)+1)
	for idx, e := range evs {
		isFinal := idx == len(evs)-1
		switch {
		case keyed[idx]:
			if last[keys[idx]] != idx && !isFinal {
				continue
			}
		case isDepositKind(e.Kind):
			// Unkeyable deposit payload: keep, so ApplyScanEvent reports it.
		default:
			if !isFinal {
				continue
			}
		}
		out = append(out, e)
	}
	return out
}

func (i *Ingestor) Run(ctx context.Context) error {
	ticker := time.NewTicker(i.pollInterval)
	defer ticker.Stop()

	for {
		if err := i.Sync(ctx); err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			return err
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}
