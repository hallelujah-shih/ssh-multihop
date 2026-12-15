package service

import (
	"testing"
	"time"

	"github.com/hallelujah-shih/ssh-multihop/internal/db"
	"github.com/hallelujah-shih/ssh-multihop/internal/forwarding"
	"github.com/stretchr/testify/require"
)

// TestSyncBackoffReadRaceWithConcurrentWriters guards against sync() reading
// backoff/forward-count state without holding s.mu while other goroutines
// write that state under s.mu.
//
// The writer goroutine below stands in for the production writers that touch
// s.consecutiveFailures and s.lastRebuildTime:
//   - the start goroutines spawned by sync()'s start pass, which call
//     recordRebuildFailure (increments s.consecutiveFailures[id] and sets
//     s.lastRebuildTime[id]) on start failure;
//   - the stop goroutines spawned by sync()'s stop pass (the disable path),
//     which delete s.consecutiveFailures[id] and s.lastRebuildTime[id].
//
// sync() reads s.consecutiveFailures in its start and rebuild passes and reads
// len(s.forwards) while those goroutines may insert wrappers. Before the fix,
// -race reports an unsynchronized read/write pair and this test fails.
func TestSyncBackoffReadRaceWithConcurrentWriters(t *testing.T) {
	database := setupTestDB(t)
	svc, err := New(database)
	require.NoError(t, err)
	t.Cleanup(func() { _ = svc.Stop() })

	port := freePort(t)
	fwd := llrForward(port)
	require.NoError(t, database.CreateForward(fwd))

	// Force the error-status path so sync() consults the backoff maps.
	require.NoError(t, database.CreateOrUpdateStatus(&db.ForwardStatus{
		ForwardID:     fwd.ID,
		Status:        "error",
		LastHeartbeat: time.Now(),
	}))
	injectForward(t, svc, fwd.ID, newFakeForward(forwarding.StatusError))

	written := 0
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 20000; i++ {
			svc.mu.Lock()
			svc.consecutiveFailures[fwd.ID]++
			svc.lastRebuildTime[fwd.ID] = time.Now()
			svc.mu.Unlock()
		}
		svc.mu.Lock()
		written = svc.consecutiveFailures[fwd.ID]
		svc.mu.Unlock()
	}()

	for i := 0; i < 300; i++ {
		svc.sync()
	}
	<-done
	require.Greater(t, written, 0)
}
