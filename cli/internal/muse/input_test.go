package muse

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestRedirectedBody(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "message")
	must(t, err)
	defer f.Close()
	_, err = f.WriteString("hello")
	must(t, err)
	_, err = f.Seek(0, 0)
	must(t, err)
	body, err := readBody(t.Context(), choice{}, f)
	must(t, err)
	if body != "hello" {
		t.Fatal("regular file not read")
	}
}

func TestFileCancel(t *testing.T) {
	// A child owns the blocked open, just like the one-shot CLI.
	if len(os.Args) > 2 && os.Args[len(os.Args)-2] == "read-fifo" {
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		rc := Run(ctx, []string{"--new", "--from", "test", "--file", os.Args[len(os.Args)-1]}, nil, os.Stdout, os.Stderr)
		if ctx.Err() == nil {
			t.Fatal("expected cancellation")
		}
		os.Exit(rc)
	}
	path := filepath.Join(t.TempDir(), "body")
	must(t, unix.Mkfifo(path, 0600))
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestFileCancel$", "--", "read-fifo", path)
	if err := cmd.Run(); err == nil || cmd.ProcessState.ExitCode() != 2 {
		t.Fatalf("FIFO cancellation: %v", err)
	}
}
func TestInputSources(t *testing.T) {
	rd, wr, err := os.Pipe()
	must(t, err)
	defer rd.Close()
	defer wr.Close()
	flags := func() int {
		var mode int
		inspect(rd, func(fd int) bool { mode, err = unix.FcntlInt(uintptr(fd), unix.F_GETFL, 0); return false })
		must(t, err)
		return mode
	}
	before := flags()
	if conflict(rd) || flags() != before {
		t.Fatal("changed empty pipe")
	}
	_, err = wr.WriteString("x")
	must(t, err)
	if !conflict(rd) || flags() != before {
		t.Fatal("missed ready pipe")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	if _, err := readBody(ctx, choice{}, rd); err != errArgs {
		t.Fatal("blocked stdin not canceled")
	}
	f, err := os.CreateTemp(t.TempDir(), "redir")
	must(t, err)
	defer f.Close()
	_, err = f.WriteString("x")
	must(t, err)
	_, err = f.Seek(0, 0)
	must(t, err)
	if !conflict(f) || conflict(f) {
		t.Fatal("regular file")
	}
}
