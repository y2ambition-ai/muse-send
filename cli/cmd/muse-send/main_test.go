package main

import (
	"bytes"
	"encoding/json"
	"io"
	"muse-send/internal/muse"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const session = "12345678-1234-4ABC-8ABC-123456789ABC"

func TestCLI(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("MUSE_STATE_DIR", dir)
	t.Setenv("MUSE_SDK_FILE", "")
	t.Setenv("MUSE_FROM", "a")
	t.Setenv("MUSE_REPLY_VIA", "local")
	check := func(args []string, in io.Reader, code int, target string) {
		t.Helper()
		var out, stderr bytes.Buffer
		got := muse.Run(t.Context(), append(args, "--json"), in, &out, &stderr)
		var result struct {
			Target    string
			Session   string `json:"session_id"`
			Code      int    `json:"exit_code"`
			Attempted bool
			Error     string
		}
		if json.Unmarshal(out.Bytes(), &result) != nil || stderr.Len() != 0 || got != code || result.Code != code || result.Error == "" || result.Attempted || result.Target != target || (target == "side") != (result.Session != "") || strings.Contains(out.String(), "private-marker") {
			t.Fatalf("args=%v code=%d bad receipt: %s", args, got, out.String())
		}
		if (len(args) == 0 || args[0] != "refresh" && args[0] != "import-nvs") && !strings.Contains(out.String(), `"registered":false`) {
			t.Fatal("missing registered on failure")
		}
		if target == "side" && args[0] == "--session" && result.Session != session {
			t.Error("session case changed")
		}
	}
	for _, s := range []string{"", "--main --new", "--main --session " + session, "--new --session " + session, "--main --main", "--new --new", "--session " + session + " --session " + session, "--main=false", "--new=false", "--session main", "--session .", "--session bad", "--main --from a --from b", "--main --reply-via a --reply-via b", "--main -m a --message b", "--main -m a --file -", "--main -f - --file -", "--main --state-dir x --state-dir y", "--main --sdk-file x --sdk-file y", "--main --lock-timeout 1s --lock-timeout 1s", "--main --lock-timeout 0", "--main --lock-timeout 11m", "--main --lock-timeout bad", "--main --from= --reply-via=z", "--main --reply-via=", "--main --state-dir=", "--main --sdk-file=", "--main -f=", "--main -m=", "--main --private-marker", "--main extra", "probe --bogus", "refresh --bogus", "import-nvs --lock-timeout 1s", "import-nvs"} {
		in := "text"
		if strings.Contains(s, "-m ") || strings.Contains(s, "-m=") {
			in = ""
		}
		check(strings.Fields(s), strings.NewReader(in), 2, "")
	}
	check([]string{"--main", "-m", "x"}, strings.NewReader("y"), 2, "")
	check([]string{"--main", "--file", "-"}, strings.NewReader(strings.Repeat("x", 16385)), 2, "")
	if _, err := os.Stat(filepath.Join(dir, "muse-mac-state.json.lock")); !os.IsNotExist(err) {
		t.Fatal("invalid args touched lock")
	}
	check([]string{"--session", session}, strings.NewReader("x"), 3, "side")
	check([]string{"send", "--new", "-m", "text"}, nil, 3, "side")
	check([]string{"--main", "-f", "-"}, strings.NewReader("text"), 3, "main")
	file := filepath.Join(dir, "text")
	if err := os.WriteFile(file, []byte("text"), 0600); err != nil {
		t.Fatal(err)
	}
	check([]string{"--main", "--file", file}, nil, 3, "main")
	check([]string{"--main", "-f", file}, strings.NewReader("dup"), 2, "")
	check([]string{"probe"}, nil, 3, "")
	check([]string{"refresh"}, nil, 3, "")
}

func TestSIGPIPE(t *testing.T) {
	if len(os.Args) > 1 && os.Args[len(os.Args)-1] == "break-pipe" {
		os.Args = []string{"muse-send", "--bogus"}
		if os.Getenv("PIPE_STDOUT") == "1" {
			os.Args = append(os.Args, "--json")
		}
		main()
	}
	for _, side := range []string{"stdout", "stderr"} {
		rd, wr, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		rd.Close()
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestSIGPIPE$", "--", "break-pipe")
		cmd.Env = []string{"PIPE_STDOUT=0"}
		if side == "stdout" {
			cmd.Stdout = wr
			cmd.Env = []string{"PIPE_STDOUT=1"}
		} else {
			cmd.Stderr = wr
		}
		err = cmd.Run()
		wr.Close()
		if err == nil || cmd.ProcessState.ExitCode() != 6 {
			t.Fatalf("broken %s: %v", side, err)
		}
	}
}
