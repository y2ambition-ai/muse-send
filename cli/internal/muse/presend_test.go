package muse

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/sys/unix"
)

const sentinel = "PRIVATE-MARKER"

func TestTransientTransport(t *testing.T) {
	ctx, stop := context.WithCancel(t.Context())
	for _, cause := range []error{io.EOF, io.ErrUnexpectedEOF, io.ErrClosedPipe, net.ErrClosed, syscall.ECONNRESET, syscall.ECONNABORTED, syscall.EPIPE} {
		err := &url.Error{Op: "GET", URL: sentinel, Err: fmt.Errorf("read: %w", cause)}
		if !isTransientTransport(ctx, err) {
			t.Fatalf("missed %v", cause)
		}
	}
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded, os.ErrDeadlineExceeded, errWire,
		websocket.CloseError{Code: websocket.StatusGoingAway}, tls.RecordHeaderError{}, &tls.CertificateVerificationError{Err: io.EOF},
		x509.UnknownAuthorityError{}, x509.HostnameError{}, x509.CertificateInvalidError{}, x509.SystemRootsError{Err: io.EOF}} {
		if isTransientTransport(ctx, errors.Join(io.EOF, cause)) {
			t.Fatalf("retry on %T", cause)
		}
	}
	for _, err := range []error{nil, errors.New("EOF"), syscall.ECONNREFUSED, &net.DNSError{IsNotFound: true}} {
		if isTransientTransport(ctx, err) {
			t.Fatalf("retry on %T", err)
		}
	}
	stop()
	if isTransientTransport(ctx, io.EOF) {
		t.Fatal("canceled")
	}
}

type faultVM struct {
	*memoryVM
	fault  string
	writes int
	closed bool
}

func (p *faultVM) CloseNow() error { p.closed = true; return nil }
func (p *faultVM) Write(ctx context.Context, typ websocket.MessageType, b []byte) error {
	p.writes++
	if p.writes == 1 {
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) != 20*time.Second {
			p.t.Fatal("handshake deadline")
		}
		if p.fault == "write" {
			return syscall.EPIPE
		}
	}
	if p.writes == 3 && p.fault == "control" {
		return io.EOF
	}
	return p.memoryVM.Write(ctx, typ, b)
}
func (p *faultVM) Read(ctx context.Context) (websocket.MessageType, []byte, error) {
	if p.writes == 1 {
		switch p.fault {
		case "read":
			return 0, nil, fmt.Errorf("%s: %w", sentinel, io.EOF)
		case "close":
			return 0, nil, websocket.CloseError{Code: websocket.StatusPolicyViolation, Reason: sentinel}
		case "text":
			return websocket.MessageText, []byte(sentinel), nil
		case "bad":
			return websocket.MessageBinary, []byte(sentinel), nil
		case "timeout":
			<-ctx.Done()
			return 0, nil, io.EOF
		}
	}
	if p.writes == 4 {
		switch p.fault {
		case "ack":
			return 0, nil, io.ErrUnexpectedEOF
		case "reject":
			return websocket.MessageBinary, []byte(sentinel), nil
		}
	}
	return p.memoryVM.Read(ctx)
}

type faultTransport func(*http.Request) (*http.Response, error)

func (fn faultTransport) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }

type exchange struct {
	path string
	code int
	body string
	err  error
}

type scenario struct {
	name        string
	steps       []exchange
	stage, kind string
	status      int
	waits       []time.Duration
	cancelWait  time.Duration
	setup       func(*state)
	failSave    int
	check       func(*testing.T, state, int64)
	action      string
	exit        int
	side        bool
}

const (
	shortWait   = 250 * time.Millisecond
	longWait    = 30 * time.Second
	lookupPath  = "/fetch_vms"
	upgradePath = "/v1/noise"
	wakePath    = "/vm/wake"
	rotatePath  = "/device_token/refresh"
)

func TestPreSend(t *testing.T) {
	get := exchange{path: lookupPath, code: 200, body: vmList}
	wake := exchange{path: wakePath, code: 200}
	rotate := exchange{path: rotatePath, code: 200, body: freshPair}
	peer := func(fault string) exchange { return exchange{path: upgradePath, body: fault} }
	deny := func(path string, code int) exchange { return exchange{path: path, code: code, body: sentinel} }
	drop := func(path string) exchange { return exchange{path: path, err: fmt.Errorf("%s: %w", sentinel, io.EOF)} }
	redirect := func(path string) exchange { return exchange{path: path, code: 302} }
	interim := func(path string) exchange { return exchange{path: path, code: 103} }
	sleeping, unauthorized := deny(upgradePath, 503), deny(lookupPath, 401)
	short, long := []time.Duration{shortWait}, []time.Duration{longWait}
	both := []time.Duration{longWait, shortWait}
	cool := func(st *state) { st.RefreshAfter = st.Saved + 300; st.Saved -= 10800 }
	preserved := func(t *testing.T, st state, start int64) {
		if st.RefreshAfter != start+300 {
			t.Fatal("cooldown changed")
		}
	}
	held := func(t *testing.T, st state, start int64) {
		if st.WakeAfter != start+601 || st.WakeBackoff != 0 {
			t.Fatal("wrong wake hold")
		}
	}
	rotated := func(t *testing.T, st state, start int64) {
		if st.RefreshAfter != 0 || st.RotatedAt != start+30 || st.Access != "new" {
			t.Fatal("missing wake rotation")
		}
	}
	for _, tc := range []scenario{
		{name: "lookup redirect", steps: []exchange{redirect(lookupPath), drop("/next")}, stage: "vm_lookup", kind: "transport"},
		{name: "upgrade redirect", steps: []exchange{get, redirect(upgradePath), drop("/next")}, stage: "wss_upgrade", kind: "transport"},
		{name: "lookup interim", steps: []exchange{interim(lookupPath)}, stage: "vm_lookup", kind: "transport"},
		{name: "upgrade interim", steps: []exchange{get, interim(upgradePath)}, stage: "wss_upgrade", kind: "transport"},
		{name: "redirect scoped per operation", steps: []exchange{redirect(lookupPath), {path: "/next", code: 200, body: vmList}, drop(upgradePath), peer("")}, waits: short},
		{name: "lookup", steps: []exchange{drop(lookupPath), get, peer("")}, waits: short},
		{name: "upgrade", steps: []exchange{get, drop(upgradePath), peer("")}, waits: short},
		{name: "wake lookup", steps: []exchange{get, sleeping, wake, drop(lookupPath), get, peer("")}, waits: both},
		{name: "wake upgrade", steps: []exchange{get, sleeping, wake, get, drop(upgradePath), peer("")}, waits: both},
		{name: "noise read", steps: []exchange{get, peer("read"), peer("")}, waits: short},
		{name: "noise write", steps: []exchange{get, peer("write"), peer("")}, waits: short},
		{name: "after wake noise", steps: []exchange{get, sleeping, wake, get, peer("read"), peer("")}, waits: both},
		{name: "upgrade retry can wake", steps: []exchange{get, drop(upgradePath), sleeping, wake, get, peer("")}, waits: []time.Duration{shortWait, longWait}},
		{name: "noise retry cannot wake", steps: []exchange{get, peer("read"), sleeping}, waits: short, stage: "wss_upgrade", kind: "http", status: 503},
		{name: "no second wake", steps: []exchange{get, sleeping, wake, get, deny(upgradePath, 502)}, waits: long, stage: "wake_wss_upgrade", kind: "http", status: 502},
		{name: "no second wake on retry", steps: []exchange{get, sleeping, wake, get, drop(upgradePath), deny(upgradePath, 502)}, waits: both, stage: "wake_wss_upgrade", kind: "http", status: 502},
		{name: "no wake after noise", steps: []exchange{get, sleeping, wake, get, peer("read"), sleeping}, waits: both, stage: "wake_wss_upgrade", kind: "http", status: 503},
		{name: "budget across wake", steps: []exchange{drop(lookupPath), get, sleeping, wake, get, drop(upgradePath)}, waits: []time.Duration{shortWait, longWait}, stage: "wake_wss_upgrade", kind: "transport"},
		{name: "budget across noise", steps: []exchange{get, drop(upgradePath), peer("read")}, waits: short, stage: "noise_handshake", kind: "transport"},
		{name: "budget across rotation", steps: []exchange{drop(lookupPath), unauthorized, rotate, drop(lookupPath)}, waits: short, stage: "vm_lookup", kind: "transport"},
		{name: "lookup twice", steps: []exchange{drop(lookupPath), drop(lookupPath)}, waits: short, stage: "vm_lookup", kind: "transport"},
		{name: "rotate cooldown", steps: []exchange{unauthorized}, setup: cool, check: preserved, stage: "rotate_cooldown"},
		{name: "rotate reserve", steps: []exchange{unauthorized}, failSave: 1, stage: "rotate_reserve", kind: "persist"},
		{name: "rotate commit", steps: []exchange{unauthorized, rotate}, failSave: 2, stage: "rotate_commit", kind: "persist", check: preserved},
		{name: "lost rotate", steps: []exchange{unauthorized, drop(rotatePath)}, stage: "rotate_request", kind: "transport", check: preserved},
		{name: "invalid pair", steps: []exchange{unauthorized, {path: rotatePath, code: 200, body: `{}`}}, stage: "rotate_request", kind: "invalid_response", check: preserved},
		{name: "401 twice", steps: []exchange{unauthorized, rotate, unauthorized}, stage: "vm_lookup", kind: "http", status: 401},
		{name: "no VM", steps: []exchange{{path: lookupPath, code: 200, body: `{}`}}, stage: "vm_lookup", kind: "invalid_response"},
		{name: "truncated body", steps: []exchange{{path: lookupPath, code: 200, err: io.ErrUnexpectedEOF}}, stage: "vm_lookup", kind: "invalid_response"},
		{name: "bad JSON", steps: []exchange{deny(lookupPath, 200)}, stage: "vm_lookup", kind: "invalid_response"},
		{name: "minimum status", steps: []exchange{deny(lookupPath, 100)}, stage: "vm_lookup", kind: "http", status: 100},
		{name: "masked timeout", steps: []exchange{{path: lookupPath, err: errors.Join(io.EOF, os.ErrDeadlineExceeded)}}, stage: "vm_lookup", kind: "canceled"},
		{name: "504 wake", steps: []exchange{get, deny(upgradePath, 504), wake, get, peer("")}, waits: long},
		{name: "retry after rotation", steps: []exchange{unauthorized, rotate, drop(lookupPath), get, sleeping, wake, unauthorized}, waits: []time.Duration{shortWait, longWait}, stage: "wake_lookup", kind: "http", status: 401},
		{name: "short cancel wake lookup", steps: []exchange{get, sleeping, wake, drop(lookupPath)}, waits: both, cancelWait: shortWait, stage: "wake_lookup", kind: "canceled"},
		{name: "bad status", steps: []exchange{deny(lookupPath, 1000)}, stage: "vm_lookup", kind: "invalid_response"},
		{name: "maximum status", steps: []exchange{deny(lookupPath, 999)}, stage: "vm_lookup", kind: "http", status: 999},
		{name: "bad 101", steps: []exchange{get, deny(upgradePath, 101)}, stage: "wss_upgrade", kind: "invalid_response"},
		{name: "WSS refused", steps: []exchange{get, deny(upgradePath, 403)}, stage: "wss_upgrade", kind: "http", status: 403},
		{name: "WSS unknown", steps: []exchange{get, {path: upgradePath, err: errors.New(sentinel)}}, stage: "wss_upgrade", kind: "transport"},
		{name: "wake cooldown", steps: []exchange{get, sleeping}, setup: func(st *state) { st.WakeAfter = st.Saved + 10 }, stage: "wake_cooldown"},
		{name: "wake reserve", steps: []exchange{get, sleeping}, failSave: 1, stage: "wake_reserve", kind: "persist"},
		{name: "wake denied", steps: []exchange{get, deny(upgradePath, 502), deny(wakePath, 403)}, stage: "wake_request", kind: "http", status: 403, check: held},
		{name: "wake throttled", steps: []exchange{get, sleeping, deny(wakePath, 503)}, stage: "wake_request", kind: "http", status: 503, check: held, side: true},
		{name: "wake hold failed", steps: []exchange{get, sleeping, deny(wakePath, 403)}, failSave: 2, stage: "wake_request", kind: "persist"},
		{name: "wake clear failed", steps: []exchange{get, sleeping, wake}, setup: func(st *state) { st.WakeBackoff = 60 }, failSave: 2, stage: "wake_request", kind: "persist"},
		{name: "lost wake", steps: []exchange{get, sleeping, drop(wakePath)}, stage: "wake_request", kind: "transport"},
		{name: "wake wait", steps: []exchange{get, sleeping, wake}, waits: long, cancelWait: longWait, stage: "wake_wait", kind: "canceled"},
		{name: "wake lookup denied", steps: []exchange{unauthorized, rotate, get, sleeping, wake, unauthorized}, waits: long, stage: "wake_lookup", kind: "http", status: 401},
		{name: "wake VM changed", steps: []exchange{get, sleeping, wake, {path: lookupPath, code: 200, body: strings.ReplaceAll(vmList, "vm-fixture", sentinel)}}, waits: long, stage: "wake_vm_changed"},
		{name: "wake first rotate", steps: []exchange{get, sleeping, wake, unauthorized, rotate, get, peer("")}, waits: long, check: rotated},
		{name: "wake age crossed", setup: func(st *state) { st.Saved -= 10800 - 10 }, steps: []exchange{get, sleeping, wake, rotate, get, peer("")}, waits: long, check: rotated},
		{name: "wake first rotate failed", steps: []exchange{get, sleeping, wake, unauthorized, deny(rotatePath, 500)}, waits: long, stage: "rotate_request", kind: "http", status: 500, check: func(t *testing.T, st state, start int64) {
			if st.RefreshAfter != start+330 || st.RotatedAt != 0 {
				t.Fatal("rotation not reserved")
			}
		}},
		{name: "wake old pair valid", setup: cool, steps: []exchange{get, sleeping, wake, get, peer("")}, waits: long, check: preserved},
		{name: "wake old pair denied", setup: cool, steps: []exchange{get, sleeping, wake, unauthorized}, waits: long, check: preserved, stage: "rotate_cooldown"},
		{name: "explicit close", steps: []exchange{get, peer("close")}, stage: "noise_handshake", kind: "invalid_response"},
		{name: "noise invalid", steps: []exchange{get, peer("bad")}, stage: "noise_handshake", kind: "invalid_response"},
		{name: "noise nonbinary", steps: []exchange{get, peer("text")}, stage: "noise_handshake", kind: "invalid_response"},
		{name: "handshake deadline", steps: []exchange{get, peer("timeout")}, stage: "noise_handshake", kind: "canceled"},
		{name: "first control", steps: []exchange{get, peer("control")}, stage: "registration", kind: "transport"},
		{name: "ACK lost", steps: []exchange{get, peer("ack")}, stage: "registration", kind: "transport"},
		{name: "registration malformed", steps: []exchange{get, peer("reject")}, stage: "registration", kind: "invalid_response"},
		{name: "chat lost", steps: []exchange{get, peer("chat")}, exit: 5},
		{name: "cancel before retry", steps: []exchange{{path: lookupPath, err: errors.Join(context.Canceled, io.EOF)}}, stage: "vm_lookup", kind: "canceled"},
		{name: "cancel in retry", steps: []exchange{get, peer("read")}, waits: short, cancelWait: shortWait, stage: "noise_handshake", kind: "canceled"},
		{name: "probe lookup", action: "probe", steps: []exchange{drop(lookupPath)}, exit: 4},
		{name: "probe upgrade", action: "probe", steps: []exchange{get, drop(upgradePath)}, exit: 4},
		{name: "probe noise", action: "probe", steps: []exchange{get, peer("read")}, exit: 4},
		{name: "refresh", action: "refresh", steps: []exchange{drop(rotatePath)}, exit: 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				for _, structured := range []bool{true, false} {
					tc.run(t, structured)
				}
			})
		})
	}
}

func (tc scenario) run(t *testing.T, structured bool) {
	t.Helper()
	dir := seed(t)
	st := disk(t, dir)
	start := time.Now()
	st.Saved = start.Unix()
	if tc.setup != nil {
		tc.setup(&st)
	}
	path := filepath.Join(dir, "muse-mac-state.json")
	must(t, os.WriteFile(path, encode(st), 0600))
	r := systemIO()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var peers []*faultVM
	var waits []time.Duration
	var saves, calls int
	r.rename = func(src, dst string) error {
		saves++
		if saves == tc.failSave {
			return fmt.Errorf("%s: %w", sentinel, syscall.EIO)
		}
		return os.Rename(src, dst)
	}
	sleep := r.sleep
	r.sleep = func(ctx context.Context, d time.Duration) error {
		waits = append(waits, d)
		if len(waits) > len(tc.waits) || d != tc.waits[len(waits)-1] {
			t.Fatalf("unexpected waits %v", waits)
		}
		if deadline, _ := ctx.Deadline(); !deadline.Equal(start.Add(3 * time.Minute)) {
			t.Fatal("action deadline changed")
		}
		f, err := openPrivateLock(path + ".lock")
		must(t, err)
		defer f.Close()
		if unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB) != unix.EWOULDBLOCK {
			t.Fatal("unlocked during wait")
		}
		for _, p := range peers {
			if !p.closed {
				t.Fatal("previous VM still connected")
			}
		}
		if tc.cancelWait == d {
			time.AfterFunc(d/2, cancel)
		}
		before := time.Now()
		err = sleep(ctx, d)
		if err == nil && time.Since(before) != d {
			t.Fatal("wrong sleep")
		}
		return err
	}
	next := func(path string) exchange {
		if calls >= len(tc.steps) || tc.steps[calls].path != path {
			t.Fatalf("unexpected request %d: %s", calls, path)
		}
		step := tc.steps[calls]
		calls++
		return step
	}
	r.http.Transport = faultTransport(func(req *http.Request) (*http.Response, error) {
		step := next(req.URL.Path)
		if (req.Method == "POST") != (step.path == wakePath || step.path == rotatePath) {
			t.Fatal("wrong method")
		}
		if step.code == 0 {
			return nil, step.err
		}
		if step.code == 103 {
			if trace := httptrace.ContextClientTrace(req.Context()); trace != nil && trace.Got1xxResponse != nil {
				must(t, trace.Got1xxResponse(103, nil))
			}
			return nil, io.EOF
		}
		res := reply(step.code, step.body)
		if step.code == 302 {
			res.Header.Set("Location", "/next?opaque="+sentinel)
		}
		res.Header.Set("X-Private", sentinel)
		if step.code == 503 {
			res.Header.Set("Retry-After", "600")
		}
		if step.err != nil {
			res.Body = io.NopCloser(iotest.ErrReader(step.err))
		}
		return res, nil
	})
	r.upgrade = func(ctx context.Context, c *http.Client, endpoint string, h http.Header) (connection, int, error) {
		if !strings.HasSuffix(endpoint, "?vm_id=vm-fixture") || h.Get("Authorization") != "Bearer vm-bearer" {
			t.Fatal("route changed")
		}
		if calls >= len(tc.steps) || tc.steps[calls].code != 0 || tc.steps[calls].err != nil {
			// Exercise the real websocket.Dial error path over our RoundTripper.
			return upgrade(ctx, c, endpoint, h)
		}
		step := next(upgradePath)
		p := &faultVM{memoryVM: newVM(t), fault: step.body}
		peers = append(peers, p)
		if p.fault == "chat" {
			p.acknowledge = func(map[string]string) object { return nil }
		}
		return p, 101, nil
	}
	args := []string{"--state-dir", dir, "--sdk-file", filepath.Join(dir, "muse-sdk-token.env")}
	const session = "00000000-0000-4000-8000-000000000001"
	if tc.action != "" {
		args = append([]string{tc.action}, args...)
	} else {
		args = append(args, "--from", "demo", "-m", sentinel)
		if tc.side {
			args = append(args, "--session", session)
		} else {
			args = append(args, "--main")
		}
	}
	if structured {
		args = append(args, "--json")
	}
	var out, stderr bytes.Buffer
	code := r.run(ctx, args, nil, &out, &stderr)
	want := tc.exit
	if tc.stage != "" {
		want = 4
	}
	if code != want || calls != len(tc.steps) || !slices.Equal(waits, tc.waits) {
		t.Fatalf("exit=%d calls=%d waits=%v; want %d/%d/%v", code, calls, waits, want, len(tc.steps), tc.waits)
	}
	uploads := 0
	for _, p := range peers {
		uploads += len(p.uploads)
	}
	if (code == 0 || code == 5) && uploads != 1 || code == 4 && uploads != 0 {
		t.Fatalf("uploads=%d", uploads)
	}
	if tc.check != nil {
		tc.check(t, disk(t, dir), start.Unix())
	}
	output := out.String() + stderr.String()
	for _, bad := range []string{sentinel, st.Node, st.Device, st.MAC, st.Access, st.Refresh, "vm-bearer", "vm-fixture", "mgst_", "?vm_id", "/v1/noise", "/fetch_vms", "/vm/wake", "/device_token/refresh"} {
		if strings.Contains(output, bad) {
			t.Fatal("sensitive output")
		}
	}
	if tc.stage == "" {
		if strings.Contains(output, "failure_") {
			t.Fatal("send-only diagnostics")
		}
		return
	}
	msg := "pre_send_failed"
	if tc.stage == "rotate_cooldown" {
		msg = "refresh_cooldown"
	}
	expected := object{"registered": false, "attempted": false, "sent": false, "verified": false, "target": "main", "error": msg, "exit_code": float64(4), "failure_stage": tc.stage}
	detail := "target=main"
	if tc.side {
		expected["target"], expected["session_id"] = "side", session
		detail = "target=side session_id=" + session
	}
	detail += " failure_stage=" + tc.stage
	if tc.kind != "" {
		expected["failure_kind"] = tc.kind
		detail += " failure_kind=" + tc.kind
	}
	if tc.status != 0 {
		expected["failure_http_status"] = float64(tc.status)
		detail += fmt.Sprintf(" failure_http_status=%d", tc.status)
	}
	if structured {
		var got object
		must(t, json.Unmarshal(out.Bytes(), &got))
		if stderr.Len() != 0 || !reflect.DeepEqual(got, expected) {
			t.Fatalf("JSON %v want %v", got, expected)
		}
	} else if out.Len() != 0 || stderr.String() != msg+" ("+detail+")\n" {
		t.Fatalf("wrong stderr: %q", stderr.String())
	}
}
