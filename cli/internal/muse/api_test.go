package muse

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

type roundTrip func(*http.Request) *http.Response

func (fn roundTrip) RoundTrip(req *http.Request) (*http.Response, error) { return fn(req), nil }
func reply(code int, b string) *http.Response {
	return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(b)), Header: http.Header{}}
}
func fakeAPI(t *testing.T) *api {
	dir := privateDir(t)
	writeTestSDK(t, dir)
	st := fixture(t)
	st.Access, st.Refresh, st.Preferred = "old", "hatch_refresh:demo", "preferred"
	must(t, os.WriteFile(filepath.Join(dir, "muse-mac-state.json"), encode(st), 0600))
	s, err := systemIO().Open(t.Context(), dir, "")
	must(t, err)
	t.Cleanup(func() { s.Close() })
	return &api{Store: s, http: s.runtimeIO.http}
}
func TestRotate(t *testing.T) {
	a := fakeAPI(t)
	var paths []string
	a.http.Transport = roundTrip(func(r *http.Request) *http.Response {
		paths = append(paths, r.URL.Path)
		if r.URL.Scheme != "https" || r.URL.Host != "api.muse.ai" {
			t.Fatal("origin")
		}
		auth := r.Header.Get("Authorization")
		switch r.URL.Path {
		case "/fetch_vms":
			if auth == "Bearer old" {
				return reply(401, "")
			}
			if auth != "Bearer fresh" {
				t.Fatal("wrong access")
			}
			var saved state
			data, err := readPrivate(a.path)
			must(t, err)
			must(t, json.Unmarshal(data, &saved))
			if saved.Refresh != "next" || saved.Access != "fresh" || saved.RefreshAfter != 0 {
				t.Fatal("rotation not committed")
			}
			return reply(200, `{"vm_list":[{"default":true,"vm_url":"wss://other.example","vm_auth_token":"other"},{"vm_ws_url":"wss://preferred.example","vm_auth_token":"selected"}]}`)
		case "/device_token/refresh":
			var payload object
			must(t, json.NewDecoder(r.Body).Decode(&payload))
			if r.Method != "POST" || auth != "Bearer hatch_refresh:demo" || payload["device_id"] != a.state.Node || payload["sdk_token"] != a.sdk {
				t.Fatal("refresh credentials")
			}
			return reply(200, `{"payload":{"access_token":"fresh","refresh_token":"next"}}`)
		default:
			t.Fatal("wrong endpoint")
			return nil
		}
	})
	v, err := a.fetch(t.Context())
	must(t, err)
	if strings.Join(paths, ",") != "/fetch_vms,/device_token/refresh,/fetch_vms" || v.ID != "preferred" || v.Bearer != "selected" {
		t.Fatal(paths)
	}
}

func TestLostRotation(t *testing.T) {
	a := fakeAPI(t)
	calls := 0
	a.http.Transport = roundTrip(func(r *http.Request) *http.Response {
		calls++
		return reply(200, `{"access_token":"partial"}`)
	})
	for range 2 {
		if a.rotate(t.Context()) == nil {
			t.Fatal("partial rotation")
		}
	}
	var saved state
	b, err := os.ReadFile(a.path)
	must(t, err)
	must(t, json.Unmarshal(b, &saved))
	if saved.Access != "old" || saved.Refresh != "hatch_refresh:demo" || saved.RefreshAfter <= time.Now().Unix() || calls != 1 {
		t.Fatal("unsafe rotation retry")
	}
}

func TestWake(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := fakeAPI(t)
		var paths []string
		a.http.Transport = roundTrip(func(r *http.Request) *http.Response {
			paths = append(paths, r.URL.Path)
			switch r.URL.Path {
			case "/fetch_vms":
				return reply(200, `{"vm_list":[{"vm_id":"abc","vm_ws_url":"wss://ignored","vm_auth_token":"vm"}]}`)
			case "/v1/noise":
				if r.URL.String() != "https://hatch.metaaivm.com/v1/noise?vm_id=abc" || r.Header.Get("Authorization") != "Bearer vm" {
					t.Fatal("WSS auth")
				}
				return reply(503, "")
			case "/vm/wake":
				b, err := io.ReadAll(r.Body)
				must(t, err)
				if r.Method != "POST" || string(b) != `{"vm_id":"abc"}` || r.Header.Get("Authorization") != "Bearer old" {
					t.Fatal("wake body")
				}
				return reply(200, "")
			default:
				t.Fatal("unexpected request")
				return nil
			}
		})
		if _, err := a.dial(context.Background()); err == nil || strings.Join(paths, ",") != "/fetch_vms,/v1/noise,/vm/wake,/fetch_vms,/v1/noise" {
			t.Fatal(paths)
		}
	})
}

func TestTarget(t *testing.T) {
	session := uuid()
	for _, tc := range []struct {
		code         uint64
		msg, session string
		thread, ok   bool
	}{
		{200, "id", session, true, true}, {300, "id", session, true, false}, {199, "id", session, true, false},
		{200, "", session, true, false}, {200, "id", uuid(), true, false}, {200, "id", session, false, false},
	} {
		raw := encode(receipt{tc.msg, tc.session, encode(tc.thread)})
		id, err := verify(tc.code, raw, session)
		if id != tc.msg || (err == nil) != tc.ok {
			t.Fatal(tc)
		}
	}
}
func TestRegistrationAck(t *testing.T) {
	for _, tc := range []struct {
		body string
		ok   bool
	}{
		{`{"id":"id","type":"res","result":{"status":"registered","node_id":"node"}}`, true},
		{`{"id":"id","type":"res","result":{"status":"registered","node_id":"other"}}`, false},
		{`{"id":"id","type":"res","result":{"status":"pending"}}`, false},
		{`{"id":"id","type":"res"}`, false},
		{`{"id":"id","type":"res","ok":false}`, false},
		{`{"id":"id","type":"res","ok":true,"error":"denied"}`, false},
		{`{"id":"x","type":"res","ok":true}`, false},
	} {
		s := registrationState{id: "id", node: "node"}
		data := binary.LittleEndian.AppendUint32(nil, uint32(len(tc.body)))
		err := s.feed(t.Context(), nil, response{status: 200, data: append(data, tc.body...)})
		if (s.ack && err == nil) != tc.ok {
			t.Fatal(tc)
		}
	}
}

func TestFragments(t *testing.T) {
	data := bytes.Repeat([]byte("x"), maxChunk+1)
	f, err := frames(data)
	must(t, err)
	a := assembler{}
	if b, err := a.add(f[1]); err != nil || b != nil {
		t.Fatal("early completion")
	}
	b, err := a.add(f[0])
	must(t, err)
	if !bytes.Equal(b, data) {
		t.Fatal("order")
	}
	_, err = a.add(f[0])
	must(t, err)
	if _, err = a.add(f[0]); err == nil {
		t.Fatal("duplicate fragment")
	}
}
func TestProbeNoAutoRefresh(t *testing.T) {
	a := fakeAPI(t)
	old := a.state
	old.Saved = time.Now().Add(-5 * time.Hour).Unix()
	must(t, a.save(old))
	before, err := readPrivate(a.path)
	must(t, err)

	var paths []string
	a.http.Transport = roundTrip(func(r *http.Request) *http.Response {
		paths = append(paths, r.URL.Path)
		if r.URL.Path == "/device_token/refresh" {
			t.Fatal("probe must never refresh tokens")
		}
		return reply(401, "")
	})
	if _, err := a.probe(t.Context()); err == nil {
		t.Fatal("expected 401 failure")
	}
	if strings.Join(paths, ",") != "/fetch_vms" {
		t.Fatalf("unexpected paths: %v", paths)
	}
	after, err := readPrivate(a.path)
	must(t, err)
	if !bytes.Equal(before, after) {
		t.Fatal("probe must not modify state file")
	}
}

func TestSelectVMPreferredURL(t *testing.T) {
	list := []vm{
		{ID: "picked", URL: "wss://picked.example", Bearer: "b3"},
		{ID: "def", URL: "wss://def.example", Bearer: "b1", Default: true},
		{ID: "setup", URL: "wss://setup.example", Bearer: "b2"},
	}
	v, count, err := selectVM(list, "setup", "wss://picked.example")
	must(t, err)
	if v.ID != "picked" || count != 3 {
		t.Fatalf("got %+v count=%d", v, count)
	}
	v, count, err = selectVM(list, "setup", "wss://missing.example")
	must(t, err)
	if v.ID != "setup" || count != 3 {
		t.Fatalf("got %+v count=%d", v, count)
	}
}

func TestExplicitRefresh(t *testing.T) {
	a := fakeAPI(t)
	st := a.state
	st.TokenExpiresAt = 123456
	must(t, a.save(st))
	a.http.Transport = roundTrip(func(r *http.Request) *http.Response {
		if r.URL.Path != "/device_token/refresh" {
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
		return reply(200, `{"access_token":"rotated-access","refresh_token":"hatch_refresh:rotated-refresh","expires_in":7200}`)
	})
	must(t, a.rotate(t.Context()))
	raw, err := readPrivate(a.path)
	must(t, err)
	var saved state
	must(t, json.Unmarshal(raw, &saved))
	if saved.Access != "rotated-access" || saved.Refresh != "hatch_refresh:rotated-refresh" || saved.TokenExpiresAt <= saved.Saved {
		t.Fatalf("unexpected rotated state: %+v", saved)
	}
}

func FuzzFrame(f *testing.F) {
	f.Add([]byte{24, 1, 34, 1, 0})
	f.Fuzz(func(t *testing.T, b []byte) {
		a := assembler{}
		if data, err := a.add(b); err == nil && data != nil {
			decodeResponse(data)
		}
	})
}
