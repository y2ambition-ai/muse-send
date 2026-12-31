package muse

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/sys/unix"
)

func TestWakeOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := fakeAPI(t)
		rotations, fetches := 0, 0
		a.http.Transport = roundTrip(func(req *http.Request) *http.Response {
			switch req.URL.Path {
			case "/fetch_vms":
				fetches++
				if fetches == 2 {
					return reply(200, vmList)
				}
				return reply(401, "")
			case "/device_token/refresh":
				rotations++
				return reply(200, freshPair)
			case "/vm/wake":
				return reply(200, "")
			case "/v1/noise":
				return reply(502, "")
			}
			t.Fatal("unexpected HTTP")
			return nil
		})
		start := time.Now()
		if _, err := a.dial(t.Context()); err == nil || rotations != 1 || fetches != 3 || time.Since(start) != 30*time.Second {
			t.Fatalf("wake re-rotation: %d", rotations)
		}
	})
}
func TestReserve(t *testing.T) {
	for _, fault := range []string{"before", "after", "http", "success"} {
		a := fakeAPI(t)
		a.now = func() time.Time { return time.Unix(500, 0) }
		if fault == "before" {
			a.rename = func(string, string) error { return unix.EIO }
		}
		if fault == "after" {
			a.syncDir = func(*os.File) error { return unix.EIO }
		}
		calls := 0
		a.http.Transport = roundTrip(func(req *http.Request) *http.Response {
			calls++
			if disk(t, filepath.Dir(a.path)).RefreshAfter != 800 {
				t.Fatal("no durable reserve before HTTP")
			}
			if fault == "http" {
				return reply(500, "")
			}
			return reply(200, freshPair)
		})
		rep, err := a.Refresh(t.Context(), 500)
		if (err == nil) != (fault == "success") || rep.Rotated != (fault == "success") || calls != map[string]int{"http": 1, "success": 1}[fault] {
			t.Fatal("reserve", fault)
		}
		saved := disk(t, filepath.Dir(a.path))
		if saved.RefreshAfter != map[string]int64{"after": 800, "http": 800}[fault] {
			t.Fatal("cooldown", fault)
		}
	}
}
func TestFreshBoundary(t *testing.T) {
	for _, delta := range []int64{-1, 0, 299, 300} {
		a := fakeAPI(t)
		st := a.state
		st.RotatedAt = 500
		must(t, a.save(st))
		a.now = func() time.Time { return time.Unix(800, 0) }
		calls := 0
		a.http.Transport = roundTrip(func(*http.Request) *http.Response { calls++; return reply(200, freshPair) })
		rep, err := a.Refresh(t.Context(), 500+delta)
		must(t, err)
		if rep.Rotated != (delta == 300) || (calls == 1) != rep.Rotated {
			t.Fatal("wrong freshness window", delta)
		}
	}
}

type failOutput struct {
	t   *testing.T
	dir string
}

func (w failOutput) Write([]byte) (int, error) {
	f, err := openPrivateLock(filepath.Join(w.dir, "muse-mac-state.json.lock"))
	must(w.t, err)
	defer f.Close()
	if unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB) != nil {
		w.t.Fatal("output before unlock")
	}
	return 0, io.ErrClosedPipe
}

func TestDelivery(t *testing.T) {
	for _, mode := range []string{"ok", "dropped", "null", "pipe", "reflected", "short", "mixed", "url"} {
		for _, target := range []string{"--main", "--new"} {
			dir := seed(t)
			st := disk(t, dir)
			if mode == "short" {
				st.Access = "xyz"
				must(t, os.WriteFile(filepath.Join(dir, "muse-mac-state.json"), encode(st), 0600))
			}
			r := systemIO()
			r.now = func() time.Time { return time.Unix(100, 0) }
			r.http.Transport = roundTrip(func(req *http.Request) *http.Response {
				if req.URL.Path != "/fetch_vms" {
					t.Fatal("wrong HTTP")
				}
				return reply(200, vmList)
			})
			p := newVM(t)
			r.upgrade = p.open
			p.acknowledge = func(body map[string]string) object {
				switch mode {
				case "dropped":
					return nil
				case "null":
					return object{"message_id": "mid", "is_thread": nil, "session_id": body["session_id"]}
				case "mixed":
					return object{"is_thread": nil, "result": ack(body)}
				case "short":
					a := ack(body)
					a["message_id"] = "mid-" + st.Access + "-end"
					return a
				case "reflected":
					return object{"message_id": st.Node}
				}
				return ack(body)
			}
			if mode == "url" {
				r.upgrade = func(_ context.Context, _ *http.Client, url string, _ http.Header) (connection, int, error) {
					return nil, 0, fmt.Errorf("%s %s %s %s %s", url, st.Node, st.Access, st.Refresh, st.MAC)
				}
			}
			for _, structured := range []bool{false, true} {
				p = newVMWithAck(t, p)
				if mode != "url" {
					r.upgrade = p.open
				}
				args := []string{target, "--state-dir", dir, "--sdk-file", filepath.Join(dir, "muse-sdk-token.env"), "--from", "demo", "-m", "body"}
				if structured {
					args = append(args, "--json")
				}
				var buf bytes.Buffer
				var out io.Writer = &buf
				if mode == "pipe" {
					out = failOutput{t, dir}
				}
				code := r.run(t.Context(), args, nil, out, &buf)
				want := map[string]int{"ok": 0, "dropped": 5, "null": 5, "pipe": 6, "reflected": 5, "short": 5, "mixed": 5, "url": 4}[mode]
				if code != want || len(p.uploads) > 1 || len(p.uploads) == 0 && mode != "url" {
					t.Fatalf("%s %s: wrong settlement %d uploads=%d", mode, target, code, len(p.uploads))
				}
				for _, bad := range []string{st.Access, st.Refresh, st.Node, st.Device, st.MAC, "vm-bearer", "vm-fixture", "?vm_id", "mgst_"} {
					if strings.Contains(buf.String(), bad) {
						t.Fatal("credential leak")
					}
				}
				if mode == "pipe" {
					continue
				}
				if structured {
					var v struct {
						Report
						Session string `json:"session_id"`
						Target  string
					}
					must(t, json.Unmarshal(buf.Bytes(), &v))
					if v.Registered != (code != 4) || v.Attempted != (code != 4) || v.Verified != (code == 0) || (v.Session == "") != (target == "--main") || ((mode == "null" || mode == "mixed") && v.MessageID != "mid") {
						t.Fatal("bad receipt")
					}
				} else if mode == "ok" {
					suffix := "target=main_verified thread=false"
					if target == "--new" {
						suffix = "session_id=" + p.uploads[0]["session_id"] + " target=verified thread=true"
					}
					if buf.String() != "registered commands=0\nsent\nok 200 mid "+suffix+"\n" {
						t.Fatal("wrong success text")
					}
				} else if !strings.Contains(buf.String(), "target=") || (mode == "null" || mode == "mixed") && !strings.Contains(buf.String(), "message_id=mid") {
					t.Fatal("missing receipt details")
				}
			}
		}
	}
}
func newVMWithAck(t *testing.T, last *memoryVM) *memoryVM {
	p := newVM(t)
	p.acknowledge = last.acknowledge
	return p
}

func TestProbeReceipt(t *testing.T) {
	dir := seed(t)
	r := systemIO()
	r.upgrade = newVM(t).open
	r.http.Transport = roundTrip(func(req *http.Request) *http.Response {
		if req.URL.Path != "/fetch_vms" {
			t.Fatal("probe mutated")
		}
		return reply(200, vmList)
	})
	var out bytes.Buffer
	code := r.run(t.Context(), []string{"probe", "--state-dir", dir, "--sdk-file", filepath.Join(dir, "muse-sdk-token.env"), "--json"}, nil, &out, &out)
	var got ProbeReport
	must(t, json.Unmarshal(out.Bytes(), &got))
	if code != 0 || !got.Registered || !got.NoiseConnected || !got.Fetched || got.Commands != 0 || got.VMCount != 1 {
		t.Fatal("missing probe fields")
	}
}

func TestStore(t *testing.T) {
	t.Setenv("HOME", "relative")
	if _, err := stateDir(""); !errors.Is(err, errStore) {
		t.Fatal("relative HOME")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir, err := stateDir("")
	must(t, err)
	if dir != filepath.Join(home, ".config/muse-send") {
		t.Fatal("default path")
	}
	for _, name := range []string{"muse-mac-state.json", "muse-sdk-token.env", "muse-mac-state.json.lock"} {
		for _, kind := range []string{"symlink", "permissions"} {
			dir := seed(t)
			path := filepath.Join(dir, name)
			if strings.HasSuffix(name, ".lock") {
				must(t, os.WriteFile(path, nil, 0600))
			}
			if kind == "permissions" {
				must(t, os.Chmod(path, 0644))
			} else {
				must(t, os.Rename(path, path+".target"))
				must(t, os.Symlink(path+".target", path))
			}
			if _, err := systemIO().Open(t.Context(), dir, ""); err == nil {
				t.Fatal("unsafe store", name, kind)
			}
		}
	}
}
