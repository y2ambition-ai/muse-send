package muse

import (
	"context"
	"io"
	"os"

	"golang.org/x/sys/unix"
)

// File.Fd may switch an os.Pipe back to blocking mode.
func inspect(f *os.File, fn func(int) bool) bool {
	c, err := f.SyscallConn()
	if err != nil {
		return true
	}
	var result bool
	err = c.Control(func(fd uintptr) { result = fn(int(fd)) })
	return err != nil || result
}

// A ready pipe counts as a second input. Never change the shared file
// description's O_NONBLOCK bit or wait for a future writer here.
func conflict(in io.Reader) bool {
	if in == nil {
		return false
	}
	if f, ok := in.(*os.File); ok {
		st, err := f.Stat()
		if err != nil {
			return true
		}
		if st.Mode()&os.ModeCharDevice != 0 {
			return false
		}
		if !st.Mode().IsRegular() {
			ready := inspect(f, func(fd int) bool {
				p := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
				for {
					n, err := unix.Poll(p, 0)
					if err == unix.EINTR {
						continue
					}
					return err != nil || n > 0
				}
			})
			if !ready {
				return false
			}
		}
	}
	var b [1]byte
	n, err := in.Read(b[:])
	return n != 0 || err != io.EOF
}

func isTerminal(fd int) bool {
	_, err := unix.IoctlGetTermios(fd, getTermios)
	return err == nil
}

func readBody(ctx context.Context, source choice, in io.Reader) (string, error) {
	var path string
	if source.name != "" && !((source.name == "f" || source.name == "file") && source.value == "-") {
		if conflict(in) {
			return "", errArgs
		}
		if source.name == "m" || source.name == "message" {
			return source.value, nil
		}
		path = source.value
	} else if in == nil {
		return "", errArgs
	}
	// stdin may be an inherited blocking fd (no Go poller). Only the one-shot
	// process waits here; on cancellation it exits without waiting for EOF.
	type readResult struct {
		b   []byte
		err error
	}
	done := make(chan readResult, 1)
	go func() {
		// Opening a named pipe can itself block before the first Read.
		if path != "" {
			f, err := os.Open(path)
			if err != nil {
				done <- readResult{err: err}
				return
			}
			defer f.Close()
			in = f
		}
		if f, ok := in.(*os.File); ok && inspect(f, isTerminal) {
			done <- readResult{err: errArgs}
			return
		}
		b, err := io.ReadAll(io.LimitReader(in, maxBody+1))
		done <- readResult{b, err}
	}()
	select {
	case <-ctx.Done():
		return "", errArgs
	case got := <-done:
		if got.err != nil || ctx.Err() != nil {
			return "", errArgs
		}
		return string(got.b), nil
	}
}
