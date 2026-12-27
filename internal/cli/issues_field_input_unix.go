//go:build unix

package cli

import (
	"context"
	"errors"
	"time"

	"golang.org/x/sys/unix"
)

func readIssueFieldInput(ctx context.Context, path string, limit int) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Opening a named pipe without O_NONBLOCK can wait for a writer.
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	defer unix.Close(fd)
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return nil, err
	}
	pipe := stat.Mode&unix.S_IFMT == unix.S_IFIFO
	if !pipe && stat.Mode&unix.S_IFMT != unix.S_IFREG {
		return nil, errors.New("expected a regular file or pipe")
	}
	if pipe {
		// On Darwin, opening /dev/fd/N duplicates the inherited pipe and
		// may ignore O_NONBLOCK. Restore the shared flags before closing.
		flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFL, 0)
		if err != nil {
			return nil, err
		}
		if flags&unix.O_NONBLOCK == 0 {
			if _, err := unix.FcntlInt(uintptr(fd), unix.F_SETFL, flags|unix.O_NONBLOCK); err != nil {
				return nil, err
			}
			defer unix.FcntlInt(uintptr(fd), unix.F_SETFL, flags)
		}
	}
	var data []byte
	var buf [8192]byte
	for len(data) < limit {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		n, err := unix.Read(fd, buf[:min(len(buf), limit-len(data))])
		switch {
		case n > 0:
			data = append(data, buf[:n]...)
		case err == unix.EINTR:
			continue
		case err == nil && (!pipe || len(data) > 0):
			return data, nil
		case err == nil || err == unix.EAGAIN || err == unix.EWOULDBLOCK:
			// Before the first byte, EOF can mean a named pipe does not yet
			// have a writer. An empty stream is never a valid document.
			timer := time.NewTimer(10 * time.Millisecond)
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				return nil, ctx.Err()
			}
		default:
			return nil, err
		}
	}
	return data, nil
}
