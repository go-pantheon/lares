package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const controlPathname = "/run/pantheon/control/ops.sock"

var errControl = errors.New("account control unavailable")

func (a *Admission) ListenControl() (func(), error) {
	return listenControl(controlPathname, a)
}

func Control(ctx context.Context, id string) (Status, error) {
	return queryControl(ctx, controlPathname, id)
}

func privateFile(info os.FileInfo, kind, perm os.FileMode) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && st.Uid == uint32(os.Geteuid()) && info.Mode().Type() == kind && info.Mode().Perm() == perm
}

func controlDir(path string) (os.FileInfo, error) {
	parent, err := os.Lstat(filepath.Dir(filepath.Dir(path)))
	if err != nil || !parent.IsDir() {
		return nil, errControl
	}

	info, err := os.Lstat(filepath.Dir(path))
	if err != nil || !privateFile(info, os.ModeDir, 0700) {
		return nil, errControl
	}

	return info, nil
}

func lockControl(path string) (*os.File, error) {
	dir := filepath.Dir(path)

	parent, err := os.Lstat(filepath.Dir(dir))
	if err != nil || !parent.IsDir() {
		return nil, errControl
	}

	if err := os.Mkdir(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, errControl
	}

	info, err := controlDir(path)
	if err != nil {
		return nil, err
	}

	lock, err := os.Open(filepath.Clean(dir))
	if err != nil {
		return nil, errControl
	}

	opened, err := lock.Stat()
	if err != nil || !os.SameFile(info, opened) || syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		_ = lock.Close()
		return nil, errControl
	}

	return lock, nil
}

func removeStale(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}

	if err != nil || !privateFile(info, os.ModeSocket, 0600) {
		return errControl
	}

	dial := net.Dialer{Timeout: time.Second}

	conn, err := dial.DialContext(context.Background(), "unix", path)
	if err == nil {
		_ = conn.Close()
		return errControl
	}

	if !errors.Is(err, syscall.ECONNREFUSED) {
		return errControl
	}

	current, err := os.Lstat(path)
	if err != nil || !os.SameFile(current, info) {
		return errControl
	}

	return os.Remove(path)
}

func listenControl(path string, a *Admission) (func(), error) {
	lock, err := lockControl(path)
	if err != nil {
		return nil, err
	}

	if err := removeStale(path); err != nil {
		_ = lock.Close()
		return nil, errControl
	}

	var lc net.ListenConfig

	listener, err := lc.Listen(context.Background(), "unix", path)
	if err != nil {
		_ = lock.Close()
		return nil, errControl
	}

	if err := os.Chmod(path, 0600); err != nil {
		_ = listener.Close()
		_ = lock.Close()

		return nil, errControl
	}

	done := make(chan struct{})
	go func() {
		defer close(done)

		for {
			conn, err := listener.Accept()
			if err != nil {
				if !errors.Is(err, net.ErrClosed) {
					a.fail(errControl)
				}

				return
			}

			a.handleControl(conn)
		}
	}()

	return func() {
		_ = listener.Close()

		<-done

		_ = lock.Close()
	}, nil
}

func (a *Admission) handleControl(conn net.Conn) {
	defer func() { _ = conn.Close() }()

	if err := conn.SetDeadline(time.Now().Add(time.Second)); err != nil {
		return
	}

	message, err := io.ReadAll(io.LimitReader(conn, 128))
	if err != nil {
		return
	}

	line := string(message)
	switch line {
	case "status\n":
	case "drain " + a.id + "\n":
		a.drain(a.id)
	default:
		return
	}

	_ = json.NewEncoder(conn).Encode(a.Status())
}

func queryControl(ctx context.Context, path, id string) (Status, error) {
	if _, err := controlDir(path); err != nil {
		return Status{}, err
	}

	info, err := os.Lstat(path)
	if err != nil || !privateFile(info, os.ModeSocket, 0600) {
		return Status{}, errControl
	}

	message := "status\n"

	if id != "" {
		if !validID(id) {
			return Status{}, errControl
		}

		message = "drain " + id + "\n"
	}

	dial := net.Dialer{Timeout: time.Second}

	conn, err := dial.DialContext(ctx, "unix", path)
	if err != nil {
		return Status{}, errControl
	}

	defer func() { _ = conn.Close() }()

	if err := conn.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		return Status{}, errControl
	}

	if _, err := io.WriteString(conn, message); err != nil {
		return Status{}, errControl
	}

	if err := conn.(*net.UnixConn).CloseWrite(); err != nil {
		return Status{}, errControl
	}

	raw, err := io.ReadAll(io.LimitReader(conn, 513))
	if err != nil || len(raw) > 512 {
		return Status{}, errControl
	}

	return decodeStatus(raw, id)
}

func validID(id string) bool {
	return len(id) == 26 && strings.Trim(id, "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567") == ""
}

func decodeStatus(raw []byte, id string) (Status, error) {
	var s Status
	if json.Unmarshal(raw, &s) != nil || !validID(s.ID) || (id != "" && id != s.ID) || s.Inflight < 0 || s.Connections < 0 {
		return Status{}, errControl
	}

	expected, err := json.Marshal(s)
	if err != nil || !bytes.Equal(raw, append(expected, '\n')) {
		return Status{}, errControl
	}

	switch s.State {
	case "draining", "drained", "failed":
		return s, nil
	case "starting", "ready", "unavailable":
		if id == "" {
			return s, nil
		}
	}

	return Status{}, errControl
}
