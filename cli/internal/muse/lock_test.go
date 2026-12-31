package muse

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

const freshPair = `{"access_token":"new","refresh_token":"latest"}`

func seed(t *testing.T) string {
	dir := privateDir(t)
	writeTestSDK(t, dir)
	st := fixture(t)
	st.Saved = 90
	must(t, os.WriteFile(filepath.Join(dir, "muse-mac-state.json"), encode(st), 0600))
	return dir
}
func disk(t *testing.T, dir string) state {
	b, err := readPrivate(filepath.Join(dir, "muse-mac-state.json"))
	must(t, err)
	var st state
	must(t, json.Unmarshal(b, &st))
	return st
}

type observation struct {
	Output    string
	Rotations int
	Wire      []map[string]string
}

func TestChild(t *testing.T) {
	args := os.Args
	if len(args) < 3 || args[len(args)-2] != "muse-child" {
		return
	}
	var spec struct {
		Args       []string
		Start, Now int64
	}
	must(t, json.Unmarshal([]byte(args[len(args)-1]), &spec))
	r := systemIO()
	clock := spec.Start
	r.now = func() time.Time { return time.Unix(clock, 0) }
	r.observe = func(pc string) {
		if pc == "wait_lock" {
			clock = spec.Now
			fmt.Println("queued")
		}
	}
	p := newVM(t)
	r.upgrade = p.open
	var obs observation
	r.http.Transport = roundTrip(func(req *http.Request) *http.Response {
		switch req.URL.Path {
		case "/device_token/refresh":
			if disk(t, os.Getenv("MUSE_STATE_DIR")).RefreshAfter != clock+300 {
				t.Fatal("HTTP without reserve")
			}
			obs.Rotations++
			return reply(200, freshPair)
		case "/fetch_vms":
			return reply(200, vmList)
		default:
			t.Fatal("unexpected HTTP")
			return nil
		}
	})
	var out bytes.Buffer
	code := r.run(t.Context(), spec.Args, nil, &out, io.Discard)
	obs.Output, obs.Wire = out.String(), p.uploads
	must(t, json.NewEncoder(os.Stdout).Encode(obs))
	os.Exit(code)
}

type child struct {
	cmd  *exec.Cmd
	read *bufio.Reader
}

func launch(t *testing.T, dir string, start, now int64, args ...string) child {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	t.Cleanup(cancel)
	spec := encode(object{"args": append(args, "--json"), "start": start, "now": now})
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestChild$", "--", "muse-child", string(spec))
	cmd.Env = []string{"MUSE_STATE_DIR=" + dir, "GORACE=atexit_sleep_ms=0"}
	cmd.Stderr = os.Stderr
	stdout, err := cmd.StdoutPipe()
	must(t, err)
	must(t, cmd.Start())
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			cancel()
			cmd.Wait()
		}
	})
	rd := bufio.NewReader(stdout)
	line, err := rd.ReadString('\n')
	must(t, err)
	if line != "queued\n" {
		t.Fatal("child failed to queue", line)
	}
	return child{cmd, rd}
}
func (c child) finish(t *testing.T, code int) observation {
	t.Helper()
	b, err := io.ReadAll(c.read)
	must(t, err)
	err = c.cmd.Wait()
	if c.cmd.ProcessState.ExitCode() != code {
		t.Fatalf("child exit want %d got %v", code, err)
	}
	var o observation
	must(t, json.Unmarshal(b, &o))
	var v struct {
		Code int `json:"exit_code"`
	}
	must(t, json.Unmarshal([]byte(o.Output), &v))
	if v.Code != code {
		t.Fatal("receipt/exit mismatch")
	}
	return o
}

func TestProcesses(t *testing.T) {
	for _, tc := range []struct {
		name       string
		start, now int64
		parent     bool
	}{
		{"five", 99, 100, false}, {"negative", 99, 401, true}, {"longHold", 101, 401, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := seed(t)
			r := systemIO()
			r.now = func() time.Time { return time.Unix(100, 0) }
			s, err := r.Open(t.Context(), dir, "")
			must(t, err)
			defer s.Close()
			before, err := s.lock.Stat()
			must(t, err)
			if before.Mode() != 0600 {
				t.Fatal("lock mode")
			}
			rotations := 0
			rotate := func() {
				r.http.Transport = roundTrip(func(req *http.Request) *http.Response {
					if req.URL.Path != "/device_token/refresh" {
						t.Fatal("wrong HTTP")
					}
					rotations++
					return reply(200, freshPair)
				})
				a := api{Store: s, http: r.http}
				_, err := a.Refresh(t.Context(), 98)
				must(t, err)
			}
			if tc.parent && tc.start > 100 {
				rotate()
			}
			var q []child
			for range 5 {
				q = append(q, launch(t, dir, tc.start, tc.now, "refresh"))
			}
			if tc.parent && tc.start < 100 {
				rotate()
			}
			must(t, s.Close())
			for _, c := range q {
				o := c.finish(t, 0)
				var got RefreshReport
				must(t, json.Unmarshal([]byte(o.Output), &got))
				if got.Rotated != (o.Rotations == 1) || got.SavedAt != 100 {
					t.Fatal("wrong coalesced receipt")
				}
				rotations += o.Rotations
			}
			after, err := os.Stat(s.path + ".lock")
			must(t, err)
			st := disk(t, dir)
			if !os.SameFile(before, after) || rotations != 1 || st.RotatedAt != 100 || st.Refresh != "latest" || st.Access != "new" {
				t.Fatalf("unexpected commit rotations=%d", rotations)
			}
			t.Log("children=5 HTTP=1 start", tc.start, "acquired", tc.now)
		})
	}
}

func TestParallelChats(t *testing.T) {
	dir := seed(t)
	owner, err := systemIO().Open(t.Context(), dir, "")
	must(t, err)
	defer owner.Close()
	var q []child
	for i := range 6 {
		q = append(q, launch(t, dir, 99, 100, []string{"--main", "--new"}[i%2], "--from", "agent"+strconv.Itoa(i), "-m", "body"))
	}
	must(t, owner.Close())
	seen := map[string]bool{}
	for i, c := range q {
		o := c.finish(t, 0)
		var v struct {
			Target   string
			Session  string `json:"session_id"`
			Verified bool
		}
		must(t, json.Unmarshal([]byte(o.Output), &v))
		if !v.Verified || len(o.Wire) != 1 || !strings.HasPrefix(o.Wire[0]["message"], fmt.Sprintf("[From: agent%d]\n", i)) {
			t.Fatal("missing or crossed upload")
		}
		id, side := o.Wire[0]["session_id"]
		if side != (i%2 == 1) || v.Target != []string{"main", "side"}[i%2] || v.Session != id || side && (!sideID.MatchString(id) || seen[id]) {
			t.Fatal("crossed sessions")
		}
		seen[id] = true
	}
}
func TestLockTimeout(t *testing.T) {
	dir := seed(t)
	owner, err := systemIO().Open(t.Context(), dir, "")
	must(t, err)
	defer owner.Close()
	start := time.Now()
	o := launch(t, dir, 100, 100, "--main", "--from", "x", "-m", "body", "--lock-timeout", "100ms").finish(t, 3)
	if !strings.Contains(o.Output, "lock_timeout") || time.Since(start) < 100*time.Millisecond || len(o.Wire) > 0 {
		t.Fatal("timeout did not hold")
	}
}
