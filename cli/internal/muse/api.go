package muse

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"
)

type Report struct {
	diagnosis
	Registered bool   `json:"registered"`
	Attempted  bool   `json:"attempted"`
	Sent       bool   `json:"sent"`
	Verified   bool   `json:"verified"`
	Status     uint64 `json:"http_status,omitempty"`
	MessageID  string `json:"message_id,omitempty"`
}

type ProbeReport struct {
	Fetched        bool `json:"fetched"`
	VMCount        int  `json:"vm_count,omitempty"`
	NoiseConnected bool `json:"noise_connected"`
	Registered     bool `json:"registered"`
	Commands       int  `json:"commands"`
}

type RefreshReport struct {
	Rotated bool  `json:"rotated"`
	SavedAt int64 `json:"access_token_saved_at,omitempty"`
}

type api struct {
	*Store
	http                            *http.Client
	rotated, woke, transientRetried bool
	selected                        vm
}
type vm struct {
	ID      string `json:"vm_id"`
	WS      string `json:"vm_ws_url"`
	URL     string `json:"vm_url"`
	Bearer  string `json:"vm_auth_token"`
	Default bool   `json:"default"`
}

var labelID = regexp.MustCompile(`^[A-Za-z0-9-]+$`)

func selectVM(list []vm, preferred, preferredURL string) (vm, int, error) {
	var best, byID, byURL vm
	usable := 0
	for _, v := range list {
		rawURL := v.URL
		if v.WS == "" {
			v.WS = v.URL
		}
		if v.WS == "" || !printable.MatchString(v.Bearer) {
			continue
		}
		if v.ID == "" {
			u, err := url.Parse(v.WS)
			if err != nil {
				continue
			}
			label, _, ok := strings.Cut(u.Hostname(), ".")
			if !ok || !labelID.MatchString(label) {
				continue
			}
			v.ID = label
		}
		if !printable.MatchString(v.ID) {
			continue
		}
		usable++
		if preferredURL != "" && (rawURL == preferredURL || v.WS == preferredURL) && byURL.ID == "" {
			byURL = v
		}
		if preferred != "" && v.ID == preferred && byID.ID == "" {
			byID = v
		}
		if best.ID == "" || !best.Default && v.Default {
			best = v
		}
	}
	if byURL.ID != "" {
		return byURL, usable, nil
	}
	if byID.ID != "" {
		return byID, usable, nil
	}
	if best.ID == "" {
		return vm{}, 0, errors.New("no usable VM")
	}
	return best, usable, nil
}

func client() *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = proxy
	return &http.Client{Transport: tr, Timeout: 20 * time.Second, CheckRedirect: func(r *http.Request, via []*http.Request) error {
		if len(via) > 5 || r.URL.Scheme != "https" || r.URL.User != nil || r.URL.Host != via[0].URL.Host || via[0].Method != http.MethodGet {
			return http.ErrUseLastResponse
		}
		return nil
	}}
}

func (a *api) request(ctx context.Context, s stage, path, token string, payload object, out any) (int, error) {
	method := http.MethodGet
	var body io.Reader
	if payload != nil {
		method = http.MethodPost
		body = bytes.NewReader(encode(payload))
	}
	ctx, c, seen := watchHeaders(ctx, a.http)
	req, err := http.NewRequestWithContext(ctx, method, a.state.API2+path, body)
	if err != nil {
		return 0, failed(s, invalidResponse)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("User-Agent", "muse-gadget-mac/"+Version)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if path != "/device_token/refresh" {
		req.Header.Set("X-API-Version", "1.0.0")
	}
	res, err := c.Do(req)
	if err != nil {
		if res != nil {
			return res.StatusCode, rejected(s, res.StatusCode)
		}
		return 0, transportError(ctx, s, err, seen.Load())
	}
	defer res.Body.Close()
	status := res.StatusCode
	if status < 200 || status >= 300 {
		if path == "/vm/wake" {
			if err := a.holdWake(status, res.Header.Get("Retry-After")); err != nil {
				return status, failed(s, persist)
			}
		}
		return status, rejected(s, status)
	}
	if out != nil {
		b, err := io.ReadAll(io.LimitReader(res.Body, 1<<20+1))
		if err != nil && interrupted(ctx, err) {
			return status, failed(s, canceled)
		}
		if err != nil || len(b) > 1<<20 || json.Unmarshal(b, out) != nil {
			return status, failed(s, invalidResponse)
		}
	}
	return status, nil
}

// Reserve the refresh attempt before I/O: another CLI (even after a crash)
// must not immediately rotate again on an ambiguous or lost response.
func (a *api) rotate(ctx context.Context) error {
	st := a.state
	if a.now().Unix() < st.RefreshAfter {
		return errCooldown
	}
	st.RefreshAfter = a.now().Add(5 * time.Minute).Unix()
	if err := a.save(st); err != nil {
		return failed(rotateReserve, persist)
	}
	a.observe("reserved_rotate")
	var reply struct {
		tokens
		ExpiresIn int64 `json:"expires_in"`
		Payload   *struct {
			tokens
			ExpiresIn int64 `json:"expires_in"`
		} `json:"payload"`
	}
	raw := st.Refresh[strings.LastIndex(st.Refresh, ":")+1:]
	_, err := a.request(ctx, rotateRequest, "/device_token/refresh", "hatch_refresh:"+raw, object{"device_id": st.Node, "sdk_token": a.sdk}, &reply)
	if err != nil {
		return err
	}
	expiresIn := reply.ExpiresIn
	if reply.Payload != nil {
		reply.tokens = reply.Payload.tokens
		if reply.Payload.ExpiresIn > 0 {
			expiresIn = reply.Payload.ExpiresIn
		}
	}
	st.tokens = reply.tokens
	if err = st.check(); err != nil {
		return failed(rotateRequest, invalidResponse)
	}
	now := a.now().Unix()
	st.Saved, st.RotatedAt, st.RefreshAfter = now, now, 0
	if expiresIn > 0 && expiresIn <= 10*366*86400 {
		st.TokenExpiresAt = now + expiresIn
	} else {
		st.TokenExpiresAt = 0
	}
	if err := a.save(st); err != nil {
		return failed(rotateCommit, persist)
	}
	return nil
}

func (a *api) fetchList(ctx context.Context, sending bool) (vm, int, error) {
	s := vmLookup
	if a.woke {
		s = wakeLookup
	}
	for {
		if sending && !a.rotated && a.now().Sub(time.Unix(a.state.Saved, 0)) >= 3*time.Hour && a.now().Unix() >= a.state.RefreshAfter {
			if err := a.rotate(ctx); err != nil {
				return vm{}, 0, err
			}
			a.rotated = true
			a.observe("locked")
		}
		var data struct {
			List  []vm   `json:"vm_list"`
			Error string `json:"error_title"`
			Code  any    `json:"backend_error_code"`
		}
		status, err := a.request(ctx, s, "/fetch_vms", a.state.Access, nil, &data)
		if sending && err != nil {
			// Do not re-enter the age check if the short wait crosses 3h.
			if err = a.waitRetry(ctx, err); err == nil {
				status, err = a.request(ctx, s, "/fetch_vms", a.state.Access, nil, &data)
			}
		}
		if sending && status == 401 && !a.rotated {
			if err = a.rotate(ctx); err != nil {
				return vm{}, 0, err
			}
			a.rotated = true
			a.observe("locked")
			continue
		}
		if err != nil {
			return vm{}, 0, err
		}
		if data.Error != "" || data.Code != nil && data.Code != float64(0) && data.Code != "" {
			return vm{}, 0, failed(s, invalidResponse)
		}
		v, count, err := selectVM(data.List, a.state.Preferred, a.state.PreferredURL)
		if err != nil {
			return vm{}, 0, failed(s, invalidResponse)
		}
		return v, count, nil
	}
}

func (a *api) fetch(ctx context.Context) (vm, error) {
	v, _, err := a.fetchList(ctx, true)
	return v, err
}

// Persist wake throttling across CLI processes under the same device lock.
func (a *api) holdWake(status int, retry string) error {
	st := a.state
	var seconds int64
	switch status {
	case 401, 403, 404:
		seconds, st.WakeBackoff = 600, 0
	case 429, 503:
		delay, err := strconv.ParseInt(retry, 10, 64)
		if err != nil {
			if when, e := http.ParseTime(retry); e == nil {
				delay = when.Unix() - a.now().Unix() + 1
			} else {
				if status == 503 {
					return nil
				}
				st.WakeBackoff = min(3600, 2*max(30, st.WakeBackoff))
				delay = st.WakeBackoff
			}
		}
		seconds = min(3600, max(30, delay))
	default:
		return nil
	}
	st.WakeAfter = a.now().Unix() + seconds + 1
	return a.save(st)
}

func (a *api) wakeVM(ctx context.Context, id string) error {
	st := a.state
	if a.now().Unix() < st.WakeAfter {
		return failed(wakeCooldown, "")
	}
	st.WakeAfter = a.now().Unix() + 31
	if err := a.save(st); err != nil {
		return failed(wakeReserve, persist)
	}
	if _, err := a.request(ctx, wakeRequest, "/vm/wake", st.Access, object{"vm_id": id}, nil); err != nil {
		return err
	}
	if st.WakeBackoff != 0 {
		st.WakeBackoff = 0
		if err := a.save(st); err != nil {
			return failed(wakeRequest, persist)
		}
	}
	return nil
}

type connection interface {
	socket
	CloseNow() error
	Close(websocket.StatusCode, string) error
}

// The business clock is independent of context deadlines. No runtime overrides
// via environment or flags: tests supply local transports and storage faults.
type runtimeIO struct {
	now              func() time.Time
	sleep            func(context.Context, time.Duration) error
	http             *http.Client
	upgrade          func(context.Context, *http.Client, string, http.Header) (connection, int, error)
	syncDir          func(*os.File) error
	linkFile, rename func(string, string) error
	observe          func(string)
}

func systemIO() *runtimeIO {
	return &runtimeIO{now: time.Now, http: client(), upgrade: upgrade,
		sleep: func(ctx context.Context, d time.Duration) error {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(d):
				return nil
			}
		}, syncDir: (*os.File).Sync, linkFile: os.Link, rename: os.Rename, observe: func(string) {}}
}

func upgrade(ctx context.Context, c *http.Client, endpoint string, headers http.Header) (connection, int, error) {
	ws, res, err := websocket.Dial(ctx, endpoint, &websocket.DialOptions{HTTPClient: c, HTTPHeader: headers})
	if err != nil {
		if res == nil {
			return nil, 0, err
		}
		if res.StatusCode == 0 {
			return nil, 0, errWire
		}
		return nil, res.StatusCode, err
	}
	ws.SetReadLimit(128 << 10)
	return ws, 101, nil
}

func (a *api) connectVM(ctx context.Context, v vm) (connection, int, error) {
	a.selected = v
	endpoint := "wss://" + a.state.Host + "/v1/noise?vm_id=" + url.QueryEscape(v.ID)
	headers := http.Header{"Authorization": {"Bearer " + v.Bearer}, "User-Agent": {"muse-gadget-mac/" + Version}}
	ctx, c, seen := watchHeaders(ctx, a.http)
	ws, code, err := a.upgrade(ctx, c, endpoint, headers)
	if err == nil {
		return ws, code, nil
	}
	s := wssUpgrade
	if a.woke {
		s = wakeWSSUpgrade
	}
	switch code {
	case 0:
		return nil, 0, transportError(ctx, s, err, seen.Load())
	case 101:
		return nil, code, failed(s, invalidResponse)
	default:
		return nil, code, rejected(s, code)
	}
}

// Only the first upgrade decision (including its no-response retry) can wake.
func (a *api) upgradeVM(ctx context.Context, v vm) (connection, int, error) {
	ws, code, err := a.connectVM(ctx, v)
	if err != nil {
		if err = a.waitRetry(ctx, err); err == nil {
			return a.connectVM(ctx, v)
		}
	}
	return ws, code, err
}

func (a *api) dial(ctx context.Context) (connection, error) {
	v, err := a.fetch(ctx)
	if err != nil {
		return nil, err
	}
	ws, code, err := a.upgradeVM(ctx, v)
	if err == nil || code < 502 || code > 504 {
		return ws, err
	}
	if err = a.wakeVM(ctx, v.ID); err != nil {
		return nil, err
	}
	if err = a.sleep(ctx, 30*time.Second); err != nil {
		return nil, failed(wakeWait, canceled)
	}
	a.woke = true
	next, err := a.fetch(ctx)
	if err != nil {
		return nil, err
	}
	if next.ID != v.ID {
		return nil, failed(wakeVMChanged, "")
	}
	a.observe("woke_ready")
	ws, _, err = a.upgradeVM(ctx, next)
	return ws, err
}

func (a *api) Send(ctx context.Context, t turn) (Report, error) {
	var report Report
	old := a.state
	ws, err := a.dial(ctx)
	if err != nil {
		return report, err
	}
	body := t.chatBody(a.state.Node)
	err = a.deliver(ctx, ws, a.state.Node, t.session, body, &report)
	if f, ok := err.(*failure); ok && f.Stage == noiseHandshake && !report.Attempted {
		// Already upgraded once: close before waiting; never go back through dial/wake.
		_ = ws.CloseNow()
		if err = a.waitRetry(ctx, f); err != nil {
			return report, err
		}
		ws, _, err = a.connectVM(ctx, a.selected)
		if err != nil {
			return report, err
		}
		err = a.deliver(ctx, ws, a.state.Node, t.session, body, &report)
	}
	defer ws.CloseNow()
	// Treat a credential reflected in an otherwise valid receipt as invalid.
	for _, v := range []string{a.sdk, old.Node, old.Device, old.MAC, old.Access, old.Refresh, a.state.Access, a.state.Refresh, a.selected.ID, a.selected.Bearer} {
		if v != "" && strings.Contains(report.MessageID, v) {
			report.MessageID = ""
			report.Verified = false
			return report, errWire
		}
	}
	if err == nil {
		_ = ws.Close(websocket.StatusNormalClosure, "")
	}
	return report, err
}

func (a *api) probe(ctx context.Context) (ProbeReport, error) {
	var report ProbeReport
	v, count, err := a.fetchList(ctx, false)
	if err != nil {
		return report, err
	}
	report.Fetched, report.VMCount = true, count
	ws, _, err := a.connectVM(ctx, v)
	if err != nil {
		return report, err
	}
	defer ws.CloseNow()
	err = probeSession(ctx, ws, a.state.Node, &report)
	if err == nil {
		a.observe("registered")
		_ = ws.Close(websocket.StatusNormalClosure, "")
	}
	return report, err
}

func probeSession(ctx context.Context, ws socket, node string, report *ProbeReport) error {
	handshake, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	l, err := connect(handshake, ws)
	if err != nil {
		return fmt.Errorf("Noise: %w", err)
	}
	report.NoiseConnected = true
	if _, err := l.register(handshake, node); err != nil {
		return fmt.Errorf("link.register: %w", err)
	}
	report.Registered = true
	report.Commands = 0
	return nil
}

func (a *api) Refresh(ctx context.Context, startAt int64) (RefreshReport, error) {
	st := a.state
	nowUnix := a.now().Unix()
	if nowUnix < st.RefreshAfter {
		return RefreshReport{}, errCooldown
	}
	// Negative deltas are intentional: another owner committed while we queued.
	if st.RotatedAt > 0 && st.RotatedAt <= nowUnix && startAt-st.RotatedAt < 300 {
		return RefreshReport{SavedAt: st.Saved}, nil
	}
	if err := a.rotate(ctx); err != nil {
		return RefreshReport{}, err
	}
	return RefreshReport{Rotated: true, SavedAt: a.state.Saved}, nil
}
