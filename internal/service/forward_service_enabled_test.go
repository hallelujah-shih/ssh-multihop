package service

import (
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/hallelujah-shih/ssh-multihop/internal/db"
	"github.com/hallelujah-shih/ssh-multihop/internal/forwarding"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// llrForward builds a local_listen_to_remote forward with both hosts local:
// startForward binds a real local listener without any SSH connection.
func llrForward(port int) *db.Forward {
	return &db.Forward{
		Type:        db.LocalListenToRemote,
		ListenHost:  "local",
		ListenAddr:  fmt.Sprintf("127.0.0.1:%d", port),
		ServiceHost: "local",
		ServiceAddr: "127.0.0.1:1",
	}
}

// bindable reports whether the port is free, i.e. no forward is listening on it.
func bindable(t *testing.T, port int) bool {
	t.Helper()
	l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return false
	}
	_ = l.Close()
	return true
}

// TestSetForwardEnabled_UnknownID guards against SetForwardEnabled silently
// "succeeding" on a non-existent forward.
func TestSetForwardEnabled_UnknownID(t *testing.T) {
	database := setupTestDB(t)
	svc, err := New(database)
	require.NoError(t, err)
	t.Cleanup(func() { _ = svc.Stop() })

	assert.Equal(t, ErrForwardNotFound, svc.SetForwardEnabled("non-existent-id", false))
}

// TestSetForwardEnabled_TogglesFlag guards against the toggle not reaching
// the database row.
func TestSetForwardEnabled_TogglesFlag(t *testing.T) {
	database := setupTestDB(t)
	svc, err := New(database)
	require.NoError(t, err)
	t.Cleanup(func() { _ = svc.Stop() })

	fwd := llrForward(freePort(t))
	require.NoError(t, svc.CreateForward(fwd))

	require.NoError(t, svc.SetForwardEnabled(fwd.ID, false))
	saved, err := database.GetForward(fwd.ID)
	require.NoError(t, err)
	assert.False(t, saved.Enabled, "SetForwardEnabled(false) must persist")

	require.NoError(t, svc.SetForwardEnabled(fwd.ID, true))
	saved, err = database.GetForward(fwd.ID)
	require.NoError(t, err)
	assert.True(t, saved.Enabled, "SetForwardEnabled(true) must persist")
}

// TestSync_DisabledForwardNeverStarts guards against the sync loop starting a
// forward that the database marks as disabled: no wrapper appears in memory
// and the listen port is never bound.
func TestSync_DisabledForwardNeverStarts(t *testing.T) {
	database := setupTestDB(t)
	svc, err := New(database)
	require.NoError(t, err)
	t.Cleanup(func() { _ = svc.Stop() })

	port := freePort(t)
	fwd := llrForward(port)
	require.NoError(t, svc.CreateForward(fwd))
	require.NoError(t, svc.SetForwardEnabled(fwd.ID, false))

	svc.sync()

	svc.mu.RLock()
	_, exists := svc.forwards[fwd.ID]
	svc.mu.RUnlock()
	assert.False(t, exists, "disabled forward must not be started")

	assert.True(t, bindable(t, port), "disabled forward must not have opened a listener")
}

// TestSync_DisabledRunningForwardIsStopped guards against a running forward
// staying alive after being disabled: the sync loop must stop it (freeing
// its listener) and record status "disabled".
func TestSync_DisabledRunningForwardIsStopped(t *testing.T) {
	database := setupTestDB(t)
	svc, err := New(database)
	require.NoError(t, err)
	t.Cleanup(func() { _ = svc.Stop() })

	port := freePort(t)
	fwd := llrForward(port)
	require.NoError(t, svc.CreateForward(fwd))
	require.NoError(t, svc.startForward(fwd)) // running: port is bound
	assert.False(t, bindable(t, port), "running forward must have bound its port")

	require.NoError(t, svc.SetForwardEnabled(fwd.ID, false))
	svc.sync()

	waitFor(t, 3*time.Second, func() bool {
		svc.mu.RLock()
		_, exists := svc.forwards[fwd.ID]
		svc.mu.RUnlock()
		if exists {
			return false
		}
		status, err := database.GetStatus(fwd.ID)
		return err == nil && status.Status == "disabled"
	})

	assert.True(t, bindable(t, port), "disabled forward must have released its listener")
}

// TestSync_ReEnabledForwardRestarts guards against a disabled forward being
// permanently dead: re-enabling must make the sync loop start it again. It
// waits for status "disabled" and for the port to be bindable before
// re-enabling, so it cannot pass through the stop-vs-start race window.
func TestSync_ReEnabledForwardRestarts(t *testing.T) {
	database := setupTestDB(t)
	svc, err := New(database)
	require.NoError(t, err)
	t.Cleanup(func() { _ = svc.Stop() })

	port := freePort(t)
	fwd := llrForward(port)
	require.NoError(t, svc.CreateForward(fwd))
	require.NoError(t, svc.startForward(fwd))

	require.NoError(t, svc.SetForwardEnabled(fwd.ID, false))
	svc.sync()
	waitFor(t, 3*time.Second, func() bool {
		svc.mu.RLock()
		defer svc.mu.RUnlock()
		return svc.forwards[fwd.ID].Forward == nil
	})
	waitFor(t, 3*time.Second, func() bool {
		status, err := database.GetStatus(fwd.ID)
		return err == nil && status.Status == "disabled"
	})
	assert.True(t, bindable(t, port), "disabled forward must have released its listener before re-enable")

	require.NoError(t, svc.SetForwardEnabled(fwd.ID, true))
	svc.sync()
	waitFor(t, 5*time.Second, func() bool {
		svc.mu.RLock()
		defer svc.mu.RUnlock()
		return svc.forwards[fwd.ID].Forward != nil
	})

	status, err := database.GetStatus(fwd.ID)
	require.NoError(t, err)
	assert.Equal(t, "running", status.Status, "re-enabled forward must be running again")
}

// TestSync_DoesNotRebuildDisabledForward guards against the error-rebuild
// path resurrecting a disabled forward: an in-memory errored forward whose
// DB row is disabled must be stopped exactly once and never restarted.
func TestSync_DoesNotRebuildDisabledForward(t *testing.T) {
	database := setupTestDB(t)
	svc, err := New(database)
	require.NoError(t, err)
	t.Cleanup(func() { _ = svc.Stop() })

	fwd := llrForward(freePort(t))
	require.NoError(t, database.CreateForward(fwd))

	fake := newFakeForward(forwarding.StatusError)
	injectForward(t, svc, fwd.ID, fake)

	require.NoError(t, svc.SetForwardEnabled(fwd.ID, false))
	svc.sync()

	// The stop runs asynchronously inside the sync loop; the status write
	// happens right after stopWrapper, so wait for it before asserting.
	waitFor(t, 3*time.Second, func() bool {
		status, err := database.GetStatus(fwd.ID)
		return err == nil && status.Status == "disabled"
	})

	assert.Equal(t, 1, fake.stopCalls(), "disabled forward must be stopped exactly once")
	svc.mu.RLock()
	_, exists := svc.forwards[fwd.ID]
	svc.mu.RUnlock()
	assert.False(t, exists, "disabled forward must not be rebuilt")

	// A second sync inside the window must still not rebuild it.
	svc.sync()
	svc.mu.RLock()
	_, exists = svc.forwards[fwd.ID]
	svc.mu.RUnlock()
	assert.False(t, exists, "sync loop must not rebuild a disabled forward")
	assert.Equal(t, 1, fake.stopCalls(), "disabled forward must not be stopped again")
}

// TestStart_SkipsDisabledForward guards against daemon restart resurrecting
// disabled rows: Start() iterates the DB rows directly and must not start a
// forward whose Enabled flag is false, while still recording status "disabled"
// (CleanStatuses wipes the status table at startup).
func TestStart_SkipsDisabledForward(t *testing.T) {
	database := setupTestDB(t)
	svc, err := New(database)
	require.NoError(t, err)
	t.Cleanup(func() { _ = svc.Stop() })

	port := freePort(t)
	fwd := llrForward(port)
	require.NoError(t, svc.CreateForward(fwd))
	require.NoError(t, svc.SetForwardEnabled(fwd.ID, false))

	require.NoError(t, svc.Start())

	svc.mu.RLock()
	_, exists := svc.forwards[fwd.ID]
	svc.mu.RUnlock()
	assert.False(t, exists, "Start() must not start a disabled forward")

	assert.True(t, bindable(t, port), "disabled forward must not have opened a listener on restart")

	status, err := database.GetStatus(fwd.ID)
	require.NoError(t, err)
	assert.Equal(t, "disabled", status.Status, "disabled forward must have status 'disabled' after Start")
}

// TestSync_StartGoroutineReChecksEnabledBeforeStart guards against the
// snapshot race: sync() snapshots the DB, the start goroutine runs later; if
// the forward is disabled in between, the goroutine must re-read the row and
// skip the start without touching backoff bookkeeping.
//
// Determinism: a blocker goroutine holds s.mu so sync() is parked in its
// start pass (snapshot already taken, goroutine not yet launched) while the
// row is disabled; releasing the lock lets sync launch the goroutine, which
// must then see the disabled row.
func TestSync_StartGoroutineReChecksEnabledBeforeStart(t *testing.T) {
	database := setupTestDB(t)
	svc, err := New(database)
	require.NoError(t, err)
	t.Cleanup(func() { _ = svc.Stop() })

	port := freePort(t)
	fwd := llrForward(port)
	require.NoError(t, svc.CreateForward(fwd)) // enabled: snapshot will show a startable row

	acquired := make(chan struct{})
	release := make(chan struct{})
	go func() {
		svc.mu.Lock()
		defer svc.mu.Unlock()
		close(acquired)
		<-release
	}()
	<-acquired

	syncDone := make(chan struct{})
	go func() {
		svc.sync()
		close(syncDone)
	}()

	// Give sync() time to take its snapshot and park on s.mu (held by the
	// blocker), so the disable lands strictly between snapshot and goroutine.
	time.Sleep(100 * time.Millisecond)
	require.NoError(t, svc.SetForwardEnabled(fwd.ID, false))
	close(release)
	<-syncDone

	waitFor(t, 2*time.Second, func() bool {
		svc.pendingMu.Lock()
		defer svc.pendingMu.Unlock()
		return !svc.pendingStarts[fwd.ID]
	})

	svc.mu.RLock()
	_, exists := svc.forwards[fwd.ID]
	failures := svc.consecutiveFailures[fwd.ID]
	svc.mu.RUnlock()
	assert.False(t, exists, "start goroutine must not start a forward disabled after the snapshot")
	assert.Equal(t, 0, failures, "skipped start must not touch backoff bookkeeping")

	status, err := database.GetStatus(fwd.ID)
	require.NoError(t, err)
	assert.Equal(t, "pending", status.Status, "status must stay untouched when the start is skipped")
	assert.True(t, bindable(t, port), "skipped start must not have opened a listener")
}

// TestRebuildErrorForward_DoesNotRestartDisabledForward guards the rebuild
// path itself: rebuildErrorForward re-reads the row from the database and must
// not restart a forward whose Enabled flag is false.
func TestRebuildErrorForward_DoesNotRestartDisabledForward(t *testing.T) {
	database := setupTestDB(t)
	svc, err := New(database)
	require.NoError(t, err)
	t.Cleanup(func() { _ = svc.Stop() })

	port := freePort(t)
	fwd := llrForward(port)
	require.NoError(t, database.CreateForward(fwd))
	require.NoError(t, svc.SetForwardEnabled(fwd.ID, false))

	fake := newFakeForward(forwarding.StatusError)
	injectForward(t, svc, fwd.ID, fake)

	svc.rebuildErrorForward(fwd.ID, ForwardWrapper{Forward: fake})

	assert.Equal(t, 1, fake.stopCalls(), "old errored forward must still be cleaned up")
	svc.mu.RLock()
	_, exists := svc.forwards[fwd.ID]
	svc.mu.RUnlock()
	assert.False(t, exists, "disabled forward must not be rebuilt")
	assert.True(t, bindable(t, port), "rebuild must not open a listener for a disabled forward")

	status, err := database.GetStatus(fwd.ID)
	require.NoError(t, err)
	assert.Equal(t, "disabled", status.Status, "rebuild path must record status 'disabled'")
}

// TestSync_DisabledForwardClearsRebuildState guards against stale backoff
// counters: disabling a forward must clear consecutiveFailures and
// lastRebuildTime so a re-enable starts with a clean backoff.
func TestSync_DisabledForwardClearsRebuildState(t *testing.T) {
	database := setupTestDB(t)
	svc, err := New(database)
	require.NoError(t, err)
	t.Cleanup(func() { _ = svc.Stop() })

	fwd := llrForward(freePort(t))
	require.NoError(t, database.CreateForward(fwd))

	fake := newFakeForward(forwarding.StatusRunning)
	injectForward(t, svc, fwd.ID, fake)

	// Seed stale rebuild bookkeeping.
	svc.mu.Lock()
	svc.consecutiveFailures[fwd.ID] = 5
	svc.lastRebuildTime[fwd.ID] = time.Now()
	svc.mu.Unlock()

	require.NoError(t, svc.SetForwardEnabled(fwd.ID, false))
	svc.sync()

	waitFor(t, 3*time.Second, func() bool {
		status, err := database.GetStatus(fwd.ID)
		return err == nil && status.Status == "disabled"
	})

	svc.mu.Lock()
	failures := svc.consecutiveFailures[fwd.ID]
	lastTime, hasLast := svc.lastRebuildTime[fwd.ID]
	svc.mu.Unlock()
	assert.Equal(t, 0, failures, "disabling must clear consecutiveFailures")
	assert.False(t, hasLast && !lastTime.IsZero(), "disabling must clear lastRebuildTime")
}
