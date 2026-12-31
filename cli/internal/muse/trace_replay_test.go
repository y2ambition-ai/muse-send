package muse

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// Decode ITF only. Expected states never supply a command, response or clock.
type number int

func (n *number) UnmarshalJSON(b []byte) error {
	var x struct {
		N string `json:"#bigint"`
	}
	if err := json.Unmarshal(b, &x); err != nil {
		return err
	}
	i, err := strconv.Atoi(x.N)
	*n = number(i)
	return err
}

type frame struct {
	Action string
	Picks  struct {
		I                                                                       number
		Kind                                                                    string
		MainChat, DirSyncOK, ImportedExpired, RenamedBeforeDirSyncFail, Crashed bool
	}
	State struct {
		S struct {
			Phase                                                string
			DiskGen, RotSeq, LockHolder, ObsWave                 number
			DiskCooldown, DiskWakeHold, FreshRotated, TokenStale bool
			ObsDoubleRefresh, ProbeMutated, CrossedTarget        bool
			ObsRotatedWaves                                      struct {
				Values []number `json:"#set"`
			}
			Procs struct {
				Values [][2]json.RawMessage `json:"#map"`
			}
		}
	}
}
type expectedProc struct {
	Cmd, PC                                                    string
	RotSeqAtStart, ReqTarget, ExpectedTarget, Uploads, ObsWave number
	SawFreshAtStart, RotatedInTurn                             bool
}

// Pull pauses the real CLI stack, including its live file descriptors and
// Noise ciphers. Stopping a truncated trace unwinds that stack via defers.
type process struct {
	next         func() (string, bool)
	stop, cancel func()
	pc, cmd      string
	vm           *memoryVM
	before       []byte
	wave, gen    number
	fresh        bool
	target       string
	reserved     bool
}
type replay struct {
	t         *testing.T
	dir, path string
	now       int64
	event     frame
	slots     [2]*process
	waves     []number
	wave      number
}
type stopped struct{}

func (d *replay) launch(i number, cmd string) {
	t := d.t
	ctx, cancel := context.WithCancel(t.Context())
	p := &process{cmd: cmd, cancel: cancel, vm: newVM(t)}
	d.slots[i] = p
	r := systemIO()
	r.now = func() time.Time { return time.Unix(d.now, 0) }
	args := []string{cmd, "--state-dir", d.dir, "--sdk-file", filepath.Join(d.dir, "muse-sdk-token.env"), "--json"}
	if cmd == "send" {
		args = append(args, "--from", "trace", "-m", "test")
		if d.event.Picks.MainChat {
			args = append(args, "--main")
		} else {
			p.target = fmt.Sprintf("00000000-0000-4000-8000-%012d", i+1)
			args = append(args, "--session", p.target)
		}
	}
	if cmd == "import" {
		entries := validHomehubEntries()
		if d.event.Picks.ImportedExpired {
			for j := range entries {
				if entries[j].key == "tok_exp" {
					entries[j].str = "1"
				}
			}
		}
		img := filepath.Join(d.dir, "input.bin")
		must(t, os.WriteFile(img, buildNVSPage(nvsPageActive, 0, 0xfe, entries), 0600))
		args[0] = "import-nvs"
		args = append(args, "--in", img)
	} else if d.event.Action == "enqueueCmd" {
		st := disk(t, d.dir) // independent observer, never passed into the CLI
		p.gen, p.fresh, p.wave = generation(st), fresh(st, d.now), d.wave
	}
	r.syncDir = func(f *os.File) error {
		e := d.event
		if e.Action == "importCommit" && !e.Picks.DirSyncOK || e.Action == "rotateCommitDirSyncFail" || e.Action == "rotateReserveFail" && e.Picks.RenamedBeforeDirSyncFail {
			return unix.EIO
		}
		return f.Sync()
	}
	r.linkFile = func(src, dst string) error {
		if d.event.Action == "importWriteFail" {
			return unix.EIO
		}
		return os.Link(src, dst)
	}
	r.rename = func(src, dst string) error {
		if d.event.Action == "rotateReserveFail" && !d.event.Picks.RenamedBeforeDirSyncFail || d.event.Action == "sendPreAttemptFail" {
			return unix.EIO
		}
		return os.Rename(src, dst)
	}
	r.sleep = func(_ context.Context, dur time.Duration) error {
		if dur != 30*time.Second {
			t.Fatal("wrong wake delay")
		}
		d.now += 31
		return nil
	}
	r.upgrade = func(ctx context.Context, c *http.Client, url string, h http.Header) (connection, int, error) {
		switch d.event.Action {
		case "beginWake", "sendWakeThrottled":
			return nil, 503, unix.EIO
		case "sendPreAttemptFail":
			return nil, 400, unix.EIO
		}
		return p.vm.open(ctx, c, url, h)
	}
	p.vm.acknowledge = func(body map[string]string) object {
		r.observe("attempted")
		if d.event.Action == "sendAttemptUncertain" {
			return nil
		}
		return ack(body)
	}
	r.http.Transport = roundTrip(func(req *http.Request) *http.Response {
		st := disk(t, d.dir)
		switch req.URL.Path {
		case "/fetch_vms":
			if req.Header.Get("Authorization") != "Bearer "+st.Access {
				t.Fatal("stale access")
			}
			if stale(st, d.now) {
				return reply(401, "")
			}
			if d.event.Action == "probeFailReadOnly" || d.event.Action == "sendPreAttemptFail" {
				return reply(500, "")
			}
			return reply(200, vmList)
		case "/device_token/refresh":
			if st.RefreshAfter != d.now+300 || slices.Contains(d.waves, p.wave) {
				t.Fatal("unreserved or duplicate HTTP")
			}
			d.waves = append(d.waves, p.wave)
			r.observe("in_rotate")
			if d.event.Action == "rotateAbortOrCrash" {
				return reply(500, "")
			}
			n := generation(st) + 1
			return reply(200, fmt.Sprintf(`{"access_token":"gen%d","refresh_token":"pair%d"}`, n, n))
		case "/vm/wake":
			if st.WakeAfter != d.now+31 {
				t.Fatal("unreserved wake")
			}
			r.observe("in_wake")
			if d.event.Action == "wakeAbortOrCrash" {
				res := reply(429, "")
				res.Header.Set("Retry-After", "1800")
				return res
			}
			return reply(200, "")
		default:
			t.Fatal("unexpected endpoint")
			return nil
		}
	})
	p.next, p.stop = iter.Pull(func(yield func(string) bool) {
		defer func() {
			if v := recover(); v != nil && v != (stopped{}) {
				panic(v)
			}
		}()
		r.observe = func(pc string) {
			if pc == "wait_lock" && d.event.Action == "rejectUninitializedCmd" {
				return
			}
			if pc == "locked" && cmd == "probe" {
				var err error
				p.before, err = os.ReadFile(d.path)
				must(t, err)
			}
			if pc == "reserved_rotate" {
				p.reserved = true
			}
			if !yield(pc) {
				panic(stopped{})
			}
		}
		var out bytes.Buffer
		code := r.run(ctx, args, nil, &out, &out)
		var receipt struct {
			Code                         int `json:"exit_code"`
			Attempted, Verified, Rotated bool
			Target                       string
			Session                      string `json:"session_id"`
		}
		must(t, json.Unmarshal(out.Bytes(), &receipt))
		if receipt.Code != code || receipt.Rotated != (cmd == "refresh" && p.reserved && code == 0) {
			t.Fatal("wrong result")
		}
		if cmd == "send" {
			target := "main"
			if p.target != "" {
				target = "side"
			}
			if receipt.Target != target || receipt.Session != p.target || receipt.Attempted != (len(p.vm.uploads) > 0) || receipt.Verified != (code == 0) {
				t.Fatal("send result mismatch")
			}
		}
		if code == 0 {
			yield("done_ok")
		} else {
			yield(fmt.Sprintf("done_err%d", code))
		}
	})
}
func (d *replay) reap(i number) {
	if p := d.slots[i]; p != nil {
		p.cancel()
		p.stop()
		d.slots[i] = nil
	}
}

func (d *replay) step(f frame) {
	d.event = f
	i := f.Picks.I
	switch f.Action {
	case "init":
		return
	case "expireFreshWindowWhileBusy", "expireFreshWindowIdle", "expireRefreshCooldown":
		d.now += 301
		d.wave++
		return
	case "expireWakeHold":
		if fresh(disk(d.t, d.dir), d.now) {
			d.wave++
		}
		d.now += 1802
		return
	case "ageTokenToStale":
		d.now += 10801
		d.wave++
		return
	case "importBusyOrExists", "importWriteFail", "importCommit":
		d.launch(i, "import")
	case "enqueueCmd", "rejectUninitializedCmd":
		d.launch(i, f.Picks.Kind)
	case "reapFinishedProc":
		d.reap(i)
		return
	case "lockWaitTimeout":
		d.slots[i].cancel()
	case "rotateAbortOrCrash":
		if f.Picks.Crashed {
			d.reap(i)
			return
		}
	}
	p := d.slots[i]
	pc, ok := p.next()
	if !ok {
		d.t.Fatal("unexpected end of command")
	}
	p.pc = pc
	if f.Action == "wakeAbortOrCrash" && f.Picks.Crashed {
		if pc != "done_err4" {
			d.t.Fatal("wake failure not persisted")
		}
		d.reap(i)
	}
}

func generation(s state) number {
	if s.Saved == 0 {
		return 0
	}
	if s.RotatedAt == 0 {
		return 1
	}
	for n := 2; n <= 3; n++ {
		if s.Access == fmt.Sprintf("gen%d", n) && s.Refresh == fmt.Sprintf("pair%d", n) {
			return number(n)
		}
	}
	return -1
}
func fresh(s state, now int64) bool { return s.RotatedAt > 0 && s.RotatedAt+300 > now }
func stale(s state, now int64) bool {
	return s.Saved > 0 && (s.TokenExpiresAt == 1 || now-s.Saved >= 10800)
}

func (d *replay) check(index int) {
	t := d.t
	f := d.event
	want := f.State.S
	fail := func(msg string, args ...any) {
		t.Helper()
		t.Fatalf("frame %d %s: %s", index, f.Action, fmt.Sprintf(msg, args...))
	}
	var st state
	raw, err := readPrivate(d.path)
	if err == nil {
		must(t, json.Unmarshal(raw, &st))
	} else if !os.IsNotExist(err) {
		t.Fatal(err)
	}
	gen := generation(st)
	phase := "ready"
	if gen == 0 {
		phase = "uninitialized"
	} else if st.RefreshAfter > d.now {
		phase = "cooldown"
	}
	holder := number(-1)
	if len(want.Procs.Values) != 2 {
		fail("missing slots")
	}
	for _, pair := range want.Procs.Values {
		var i number
		var w expectedProc
		must(t, json.Unmarshal(pair[0], &i))
		must(t, json.Unmarshal(pair[1], &w))
		p := d.slots[i]
		if p == nil {
			if w.PC != "idle" || w.Cmd != "none" {
				fail("unexpected empty slot")
			}
			continue
		}
		if p.cmd != w.Cmd || p.pc != w.PC {
			fail("slot %d got %s/%s want %s/%s", i, p.cmd, p.pc, w.Cmd, w.PC)
		}
		if p.before != nil && !bytes.Equal(p.before, raw) && (p.pc == "registered" || p.pc == "locked" || f.Action == "probeFinishOk" && i == f.Picks.I || f.Action == "probeFailReadOnly" && i == f.Picks.I) {
			fail("probe mutated state")
		}
		if p.wave != w.ObsWave || max(0, p.gen-1) != w.RotSeqAtStart || p.fresh != w.SawFreshAtStart || p.reserved != w.RotatedInTurn {
			fail("admission or rotation mismatch")
		}
		target := (i + 1) * 10
		if p.cmd == "send" && p.target == "" {
			target = 0
		}
		if target != w.ExpectedTarget || target != w.ReqTarget || number(len(p.vm.uploads)) != w.Uploads {
			fail("target or upload count")
		}
		for _, body := range p.vm.uploads {
			if id, ok := body["session_id"]; ok != (target != 0) || id != p.target {
				fail("crossed wire target")
			}
		}
		switch p.pc {
		case "wait_lock", "done_err3", "done_err4", "done_err5", "done_ok":
			continue
		case "reserved_rotate", "in_rotate":
			phase = "rotating"
		case "in_wake":
			phase = "waking"
		}
		if holder != -1 {
			fail("two critical sections")
		}
		holder = i
	}
	// Probe the kernel with a separate open file description on every frame.
	lock, err := openPrivateLock(d.path + ".lock")
	must(t, err)
	err = unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	must(t, lock.Close())
	if holder != want.LockHolder || holder == -1 && err != nil || holder != -1 && !errors.Is(err, unix.EWOULDBLOCK) {
		fail("wrong flock owner %d, %v", holder, err)
	}
	if phase != want.Phase || gen != want.DiskGen || max(0, gen-1) != want.RotSeq || (st.RefreshAfter > d.now) != want.DiskCooldown || (st.WakeAfter > d.now) != want.DiskWakeHold || fresh(st, d.now) != want.FreshRotated || stale(st, d.now) != want.TokenStale {
		fail("disk mismatch phase %s gen %d want %s %d", phase, gen, want.Phase, want.DiskGen)
	}
	if f.Action == "wakeAbortOrCrash" && st.WakeAfter != d.now+1801 {
		fail("wrong wake backoff")
	}
	if want.ObsDoubleRefresh || want.ProbeMutated || want.CrossedTarget || d.wave != want.ObsWave || len(d.waves) != len(want.ObsRotatedWaves.Values) {
		fail("observer mismatch")
	}
	for _, wave := range d.waves {
		if !slices.Contains(want.ObsRotatedWaves.Values, wave) {
			fail("wrong HTTP wave")
		}
	}
}

func replayOne(t *testing.T, frames []frame) {
	dir := privateDir(t)
	writeTestSDK(t, dir)
	d := replay{t: t, dir: dir, path: filepath.Join(dir, "muse-mac-state.json"), now: 1000000}
	defer d.reap(0)
	defer d.reap(1)
	for i, f := range frames {
		d.step(f)
		d.check(i)
	}
}
func TestTraceReplay(t *testing.T) {
	dir := os.Getenv("MUSE_TRACES")
	if dir == "" {
		t.Skip("set MUSE_TRACES to a directory containing full.json and focused.json")
	}
	for name, n := range map[string]int{"full": 80, "focused": 40} {
		raw, err := os.ReadFile(filepath.Join(dir, name+".json"))
		must(t, err)
		var data struct {
			Empty  int `json:"empty_actions"`
			Frames int `json:"non_init_frames"`
			Traces [][]frame
		}
		must(t, json.Unmarshal(raw, &data))
		if data.Empty != 0 || data.Frames <= 0 || len(data.Traces) != n {
			t.Fatalf("%s invalid sample %d/%d", name, len(data.Traces), n)
		}
		count := 0
		for j, tr := range data.Traces {
			if len(tr) < 2 || tr[0].Action != "init" {
				t.Fatal("empty trace")
			}
			count += len(tr) - 1
			if !t.Run(fmt.Sprintf("%s-%d", name, j), func(t *testing.T) { replayOne(t, tr) }) {
				t.FailNow()
			}
		}
		if count != data.Frames {
			t.Fatal("missing frames")
		}
		t.Logf("%s traces=%d non_init_frames=%d empty_actions=0", name, n, count)
	}
}
