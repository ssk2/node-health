//go:build linux

package nvidia

import (
	"errors"
	"fmt"
	"io"
	"syscall"
)

// kmsgBuf is larger than the longest record the kernel hands out. A read
// with a smaller buffer fails with EINVAL.
const kmsgBuf = 16 << 10

// kmsgDevice reads /dev/kmsg with raw non-blocking reads. The device is
// record-oriented: each read returns exactly one record, EAGAIN when there
// is none, and EPIPE when the next record was overwritten (the position is
// then moved to the oldest record left).
type kmsgDevice struct {
	fd   int
	path string
	buf  []byte
}

func openKmsg(path string, fromStart bool) (KmsgReader, error) {
	var fd int
	var err error
	for {
		fd, err = syscall.Open(path, syscall.O_RDONLY|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
		if err != syscall.EINTR {
			break
		}
	}
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	if !fromStart {
		// SEEK_END is after the newest record; a new reader otherwise starts
		// at the oldest.
		if _, err := syscall.Seek(fd, 0, io.SeekEnd); err != nil {
			syscall.Close(fd)
			return nil, fmt.Errorf("seek to the end of %s: %w", path, err)
		}
	}
	return &kmsgDevice{fd: fd, path: path, buf: make([]byte, kmsgBuf)}, nil
}

func (k *kmsgDevice) ReadRecord() (string, error) {
	for {
		n, err := syscall.Read(k.fd, k.buf)
		switch {
		case err == nil && n > 0:
			return string(k.buf[:n]), nil
		case err == nil:
			return "", ErrKmsgEmpty // a regular file at its end
		case errors.Is(err, syscall.EINTR):
			continue
		case errors.Is(err, syscall.EAGAIN):
			return "", ErrKmsgEmpty
		case errors.Is(err, syscall.EPIPE):
			return "", ErrKmsgOverrun
		}
		return "", fmt.Errorf("read %s: %w", k.path, err)
	}
}

func (k *kmsgDevice) Close() error { return syscall.Close(k.fd) }
