package server

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func controlPath(t *testing.T) string {
	t.Helper()

	base, err := os.MkdirTemp(".", "control-")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(base)) })

	return filepath.Join(base, "control", "ops.sock")
}

func TestControl(t *testing.T) {
	t.Parallel()
	path := controlPath(t)
	a := NewAdmission()
	closeControl, err := listenControl(path, a)
	require.NoError(t, err)

	defer closeControl()

	for name, mode := range map[string]os.FileMode{filepath.Dir(path): 0700, path: 0600} {
		info, err := os.Lstat(name)
		require.NoError(t, err)
		require.Equal(t, mode, info.Mode().Perm())
	}

	_, err = listenControl(path, NewAdmission())
	require.Error(t, err)
	start, err := queryControl(t.Context(), path, "")
	require.NoError(t, err)
	require.Equal(t, Status{ID: a.ID(), State: "starting"}, start)
	a.refresh(time.Now(), true)

	_, err = queryControl(t.Context(), path, NewAdmission().ID())
	require.Error(t, err)
	require.Equal(t, "ready", a.Status().State)

	var dial net.Dialer
	conn, err := dial.DialContext(t.Context(), "unix", path)
	require.NoError(t, err)
	_, err = conn.Write([]byte("drain " + a.ID() + "\nstatus\n"))
	require.NoError(t, err)
	require.NoError(t, conn.Close())
	unchanged, err := queryControl(t.Context(), path, "")
	require.NoError(t, err)
	require.Equal(t, "ready", unchanged.State)
	require.True(t, a.enter())

	for range 2 {
		s, err := queryControl(t.Context(), path, a.ID())
		require.NoError(t, err)
		require.Equal(t, Status{ID: a.ID(), State: "draining", Inflight: 1}, s)
	}

	a.leave()

	s, err := queryControl(t.Context(), path, "")
	require.NoError(t, err)
	require.Equal(t, "drained", s.State)
}

func TestSocketRecovery(t *testing.T) {
	t.Parallel()
	path := controlPath(t)
	dir := filepath.Dir(path)
	require.NoError(t, os.Mkdir(dir, 0700))

	var lc net.ListenConfig
	lis, err := lc.Listen(t.Context(), "unix", path)
	require.NoError(t, err)
	lis.(*net.UnixListener).SetUnlinkOnClose(false)
	require.NoError(t, os.Chmod(path, 0600))
	_, err = listenControl(path, NewAdmission())
	require.Error(t, err)
	require.NoError(t, lis.Close())

	closeControl, err := listenControl(path, NewAdmission())
	require.NoError(t, err)

	defer closeControl()

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err = queryControl(ctx, path, "")
	require.Error(t, err)
}

func TestUnsafeControlPath(t *testing.T) {
	t.Parallel()
	path := controlPath(t)
	dir := filepath.Dir(path)
	require.NoError(t, os.Symlink(".", dir))

	_, err := listenControl(path, NewAdmission())
	require.Error(t, err)
	require.NoError(t, os.Remove(dir))
	require.NoError(t, os.Mkdir(dir, 0700))
	require.NoError(t, os.Chmod(dir, 0600))

	_, err = listenControl(path, NewAdmission())
	require.Error(t, err)
	require.NoError(t, os.Remove(dir))
	require.NoError(t, os.Mkdir(dir, 0700))
	require.NoError(t, os.Symlink("missing", path))
	_, err = listenControl(path, NewAdmission())
	require.Error(t, err)
	require.NoError(t, os.Remove(path))
	require.NoError(t, os.WriteFile(path, []byte("regular"), 0600))
	_, err = listenControl(path, NewAdmission())
	require.Error(t, err)
	contents, err := os.ReadFile(filepath.Clean(path))
	require.NoError(t, err)
	require.Equal(t, "regular", string(contents))
}

func TestControlTimeout(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		a := NewAdmission()
		a.refresh(time.Now(), true)

		local, peer := net.Pipe()

		go a.handleControl(local)

		_, err := peer.Write([]byte("drain " + a.ID() + "\n"))
		require.NoError(t, err)
		// No end of request. A partial command must not start draining.
		time.Sleep(1500 * time.Millisecond)
		synctest.Wait()
		require.NoError(t, peer.Close())
		require.Equal(t, "ready", a.Status().State)
	})
}
