package sqlite

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/JunoPayServer/juno-pay-server/internal/store"
	"github.com/JunoPayServer/juno-pay-server/internal/storetest"
)

func TestStore_ScanCursorSuite(t *testing.T) {
	storetest.RunScanCursorSuite(t, func(t *testing.T) store.Store { return openTestStore(t) })
}

// TestStore_Init_MigratesLegacyScanCursors simulates a v1.2 production state.sqlite whose
// scan_cursors table predates event_epoch: Init must add the column non-destructively.
func TestStore_Init_MigratesLegacyScanCursors(t *testing.T) {
	dir := t.TempDir()
	raw, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "state.sqlite"))
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	for _, stmt := range []string{
		`CREATE TABLE scan_cursors (wallet_id TEXT PRIMARY KEY, cursor_id INTEGER NOT NULL)`,
		`INSERT INTO scan_cursors (wallet_id, cursor_id) VALUES ('w-legacy', 42)`,
	} {
		if _, err := raw.Exec(stmt); err != nil {
			t.Fatalf("exec %q: %v", stmt, err)
		}
	}
	_ = raw.Close()

	key := make([]byte, 32)
	s, err := Open(dir, key)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	ctx := context.Background()
	for i := 0; i < 2; i++ { // idempotent
		if err := s.Init(ctx); err != nil {
			t.Fatalf("Init #%d: %v", i+1, err)
		}
	}

	state, err := s.GetScanCursorState(ctx, "w-legacy")
	if err != nil {
		t.Fatalf("GetScanCursorState: %v", err)
	}
	if state.Cursor != 42 || state.EventEpoch != "" || state.LastEventAt != nil {
		t.Fatalf("legacy state=%+v want cursor=42 epoch='' last_event_at=nil", state)
	}

	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	if err := s.ApplyScanEvent(ctx, store.ScanEvent{WalletID: "w-legacy", Cursor: 43, Kind: "SpendEvent", Payload: []byte(`{}`), OccurredAt: at}); err != nil {
		t.Fatalf("ApplyScanEvent: %v", err)
	}
	if err := s.ResetScanCursor(ctx, "w-legacy", storetest.EpochA); err != nil {
		t.Fatalf("ResetScanCursor: %v", err)
	}
	state, err = s.GetScanCursorState(ctx, "w-legacy")
	if err != nil {
		t.Fatalf("GetScanCursorState: %v", err)
	}
	if state.Cursor != 0 || state.EventEpoch != storetest.EpochA || state.LastEventAt == nil || !state.LastEventAt.Equal(at) {
		t.Fatalf("after reset state=%+v", state)
	}
}
