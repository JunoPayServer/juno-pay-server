package store_test

import (
	"testing"

	"github.com/JunoPayServer/juno-pay-server/internal/store"
	"github.com/JunoPayServer/juno-pay-server/internal/storetest"
)

func TestMemStore_ScanCursorSuite(t *testing.T) {
	storetest.RunScanCursorSuite(t, func(t *testing.T) store.Store { return store.NewMem() })
}
