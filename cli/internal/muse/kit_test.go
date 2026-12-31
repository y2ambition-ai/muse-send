package muse

import (
	"bytes"
	"errors"
	"net/http"
	"os"
	"testing"
	"time"
)

func TestImportEndpoints(t *testing.T) {
	for _, key := range []string{"api_url", "api_url_v2", "noise_host"} {
		entries := validHomehubEntries()
		if key == "api_url" {
			entries = append(entries, nvsEntrySpec{ns: 2, typ: nvsTypeStr, key: key})
		}
		for i := range entries {
			if entries[i].key == key {
				entries[i].str = "https://unexpected.invalid"
			}
		}
		items, err := parsePlaintextNVS(buildNVSPage(nvsPageActive, 0, nvsMinSupportedVersion, entries))
		must(t, err)
		if _, err := extractHomehubState(items, time.Now()); !errors.Is(err, ErrNVSInput) {
			t.Errorf("untrusted %s accepted", key)
		}
	}
}

func TestWireLabels(t *testing.T) {
	for _, name := range []string{"MUSE_FROM", "MUSE_REPLY_VIA", "MUSE_SDK_FILE"} {
		t.Setenv(name, "")
		must(t, os.Unsetenv(name))
	}
	for _, tc := range []struct {
		flags []string
		want  string
	}{
		{nil, "hello"},
		{[]string{"--from", "demo"}, "[From: demo]\nhello"},
		{[]string{"--from", "demo", "--reply-via", "desk"}, "[From: demo | Reply via: desk]\nhello"},
	} {
		r := systemIO()
		r.now = func() time.Time { return time.Unix(100, 0) }
		r.http.Transport = roundTrip(func(req *http.Request) *http.Response {
			if req.URL.Path != "/fetch_vms" {
				t.Fatal("unexpected request")
			}
			return reply(200, vmList)
		})
		p := newVM(t)
		r.upgrade = p.open
		var buf bytes.Buffer
		args := append([]string{"--new", "--state-dir", seed(t), "-m", "hello"}, tc.flags...)
		if code := r.run(t.Context(), args, nil, &buf, &buf); code != 0 || len(p.uploads) != 1 || p.uploads[0]["message"] != tc.want {
			t.Fatalf("wire mismatch for %v, exit %d", tc.flags, code)
		}
	}
}
