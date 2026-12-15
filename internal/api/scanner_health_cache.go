package api

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/JunoPayServer/juno-pay-server/internal/scanclient"
)

const (
	// defaultScannerHealthCacheTTL bounds upstream juno-scan GET /v1/health calls. In juno-scan
	// v1.5.1 every health call walks the whole Orchard action-height index, so /v1/status (which is
	// public) must not trigger one per request.
	defaultScannerHealthCacheTTL = 5 * time.Second
	// scannerHealthProbeTimeout bounds one shared upstream health probe. It runs on a detached
	// context so a caller that goes away cannot cancel it for the other waiters.
	scannerHealthProbeTimeout = 5 * time.Second
)

// scannerHealthSnapshot is one juno-scan health observation shared by /v1/status and
// /v1/admin/status. details is nil when the probe failed or the ScannerHealth does not implement
// ScannerHealthDetailer.
type scannerHealthSnapshot struct {
	connected bool
	details   *scanclient.HealthStatus
}

type scannerHealthCall struct {
	done chan struct{}
	snap scannerHealthSnapshot
}

// scannerHealthCache caches the latest snapshot for a TTL (measured with the server clock) and
// coalesces concurrent refreshes into one upstream call. Failed probes are cached too, so a slow or
// failing juno-scan is not amplified either.
type scannerHealthCache struct {
	ttl time.Duration

	mu       sync.Mutex
	valid    bool
	at       time.Time
	snap     scannerHealthSnapshot
	inflight *scannerHealthCall
}

// WithScannerHealthCacheTTL sets how long a juno-scan health snapshot is reused (default 5s).
// Zero disables reuse across requests; concurrent requests still share one upstream call.
func WithScannerHealthCacheTTL(d time.Duration) Option {
	return func(s *Server) error {
		if d < 0 {
			return errors.New("api: scanner health cache ttl must be >= 0")
		}
		s.scanHealthCache.ttl = d
		return nil
	}
}

// scannerHealth returns the cached snapshot, refreshing it at most once per TTL. A caller whose
// ctx ends while waiting gets a disconnected snapshot; the shared probe keeps running for others.
func (s *Server) scannerHealth(ctx context.Context) scannerHealthSnapshot {
	if s.scanHealth == nil {
		return scannerHealthSnapshot{}
	}
	c := &s.scanHealthCache

	c.mu.Lock()
	now := s.clock.Now()
	if c.valid && !now.Before(c.at) && now.Sub(c.at) < c.ttl {
		snap := c.snap
		c.mu.Unlock()
		return snap
	}
	call := c.inflight
	if call == nil {
		call = &scannerHealthCall{done: make(chan struct{})}
		c.inflight = call
		go s.refreshScannerHealth(call)
	}
	c.mu.Unlock()

	select {
	case <-call.done:
		return call.snap
	case <-ctx.Done():
		return scannerHealthSnapshot{}
	}
}

func (s *Server) refreshScannerHealth(call *scannerHealthCall) {
	c := &s.scanHealthCache
	var snap scannerHealthSnapshot
	defer func() {
		if r := recover(); r != nil {
			snap = scannerHealthSnapshot{} // a panicking probe reads as disconnected
		}
		c.mu.Lock()
		call.snap = snap
		c.snap = snap
		c.at = s.clock.Now()
		c.valid = true
		c.inflight = nil
		c.mu.Unlock()
		close(call.done)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), scannerHealthProbeTimeout)
	defer cancel()
	snap = probeScannerHealth(ctx, s.scanHealth)
}

func probeScannerHealth(ctx context.Context, h ScannerHealth) scannerHealthSnapshot {
	if d, ok := h.(ScannerHealthDetailer); ok {
		hs, err := d.ScannerHealthDetails(ctx)
		if err != nil {
			return scannerHealthSnapshot{}
		}
		return scannerHealthSnapshot{connected: hs.Connected(), details: &hs}
	}
	ok, err := h.Healthy(ctx)
	return scannerHealthSnapshot{connected: err == nil && ok}
}
