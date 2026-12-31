package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const rid = "0123456789abcdef"
const reply = "@muse " + rid + " "
const cmd = ">muse " + rid + " "

type wire struct {
	io.Reader
	io.Writer
}

func TestPartialHeartbeatBeforeFirstFrame(t *testing.T) {
	var w bytes.Buffer
	for _, tail := range []string{"hb", strings.Repeat("x", 2047)} {
		c := console{id: rid, port: wire{strings.NewReader(tail + reply + "status sdk=0 link=0\r\n"), &w}}
		if got, err := c.status(); err != nil || got != "status sdk=0 link=0" {
			t.Fatal(got, err)
		}
	}
}

func TestOnlyEmptyBoard(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sdk")
	if err := os.WriteFile(path, []byte("MUSE_SDK_TOKEN=mgst_"+strings.Repeat("A", 43)), 0600); err != nil {
		t.Fatal(err)
	}
	for _, v := range []string{"0 link=0", "1 link=0", "0 link=1", "1 link=1", "?"} {
		var w bytes.Buffer
		c := console{id: rid, port: wire{strings.NewReader(reply + "status sdk=" + v + "\n@sdk_token ok\n"), &w}}
		err := c.provision(path)
		ok := v == "0 link=0"
		if (err == nil) != ok || strings.Contains(w.String(), ">sdk_token=") != ok {
			t.Fatal(v, err)
		}
	}
}
