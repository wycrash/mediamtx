//go:build linux

package api_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// openWatch reports whether a recording file is opened. Linux uses inotify so
// pagination tests can prove segments outside the requested page stay closed.
type openWatch struct {
	fd  int
	buf []byte
}

func newOpenWatch(t *testing.T, path string) *openWatch {
	t.Helper()

	fd, err := unix.InotifyInit1(unix.IN_NONBLOCK | unix.IN_CLOEXEC)
	require.NoError(t, err)
	t.Cleanup(func() {
		unix.Close(fd) //nolint:errcheck
	})

	_, err = unix.InotifyAddWatch(fd, path, unix.IN_OPEN)
	require.NoError(t, err)

	return &openWatch{fd: fd, buf: make([]byte, 4096)}
}

func (w *openWatch) assertNotOpened(t *testing.T) {
	t.Helper()
	_, err := unix.Read(w.fd, w.buf)
	require.ErrorIs(t, err, unix.EAGAIN)
}

func (w *openWatch) assertOpened(t *testing.T) {
	t.Helper()
	n, err := unix.Read(w.fd, w.buf)
	require.NoError(t, err)
	require.Positive(t, n)
}
