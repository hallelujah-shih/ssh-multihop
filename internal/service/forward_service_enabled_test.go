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
// permanently dead: re-enabling must make the sync loop start it again.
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
