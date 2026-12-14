package service

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/hallelujah-shih/ssh-multihop/internal/db"
	"github.com/hallelujah-shih/ssh-multihop/internal/forwarding"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stopBlockedForward implements forwarding.Forward with a Stop() that blocks
// until release is closed, so the "stop in flight" skip path can be exercised
// deterministically.
type stopBlockedForward struct {
	mu      sync.Mutex
	status  forwarding.ForwardStatus
	release chan struct{}
}

func newStopBlockedForward() *stopBlockedForward {
	return &stopBlockedForward{status: forwarding.StatusRunning, release: make(chan struct{})}
}

func (f *stopBlockedForward) Start(_ context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status = forwarding.StatusRunning
	return nil
}

func (f *stopBlockedForward) Stop() error {
	<-f.release
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status = forwarding.StatusStopped
	return nil
}

func (f *stopBlockedForward) HealthCheck() error { return nil }

func (f *stopBlockedForward) Type() string { return string(db.LocalListenToRemote) }

func (f *stopBlockedForward) Status() forwarding.ForwardStatus {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.status
}

func (f *stopBlockedForward) String() string { return "stopBlockedForward" }

// TestSync_StartSkippedWhileStopInFlight guards against the re-enable race:
// the stop pass removes the wrapper from memory but stops asynchronously; a
// start on a later cycle while that stop is still running would reuse the
// port before the old listener is closed.
func TestSync_StartSkippedWhileStopInFlight(t *testing.T) {
	database := setupTestDB(t)
	svc, err := New(database)
	require.NoError(t, err)
	t.Cleanup(func() { _ = svc.Stop() })

	port := freePort(t)
	fwd := llrForward(port)
	require.NoError(t, database.CreateForward(fwd))

	blocked := newStopBlockedForward()
	injectForward(t, svc, fwd.ID, blocked)

	require.NoError(t, svc.SetForwardEnabled(fwd.ID, false))
	svc.sync() // stop pass: pendingStops set, stop goroutine blocked in Stop()

	svc.pendingStopsMu.Lock()
	stopping := svc.pendingStops[fwd.ID]
	svc.pendingStopsMu.Unlock()
	assert.True(t, stopping, "stop must be recorded as pending while in flight")

	// Re-enable and sync again: the start pass must skip while the stop is
	// still in flight, without reserving pendingStarts.
	require.NoError(t, svc.SetForwardEnabled(fwd.ID, true))
	svc.sync()

	svc.mu.RLock()
	_, exists := svc.forwards[fwd.ID]
	svc.mu.RUnlock()
	assert.False(t, exists, "must not start while a stop is still in flight")

	svc.pendingMu.Lock()
	startReserved := svc.pendingStarts[fwd.ID]
	svc.pendingMu.Unlock()
	assert.False(t, startReserved, "skipped forward must not occupy pendingStarts")

	// Once the stop completes, the next sync cycle can start it.
	close(blocked.release)
	waitFor(t, 3*time.Second, func() bool {
		svc.pendingStopsMu.Lock()
		defer svc.pendingStopsMu.Unlock()
		return !svc.pendingStops[fwd.ID]
	})

	svc.sync()
	waitFor(t, 5*time.Second, func() bool {
		svc.mu.RLock()
		defer svc.mu.RUnlock()
		return svc.forwards[fwd.ID].Forward != nil
	})
}
