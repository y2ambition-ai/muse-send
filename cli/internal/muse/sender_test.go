package muse

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func privateDir(t *testing.T) string {
	dir := t.TempDir()
	must(t, os.Chmod(dir, 0700))
	return dir
}
func fixture(t *testing.T) state {
	items, err := parsePlaintextNVS(buildNVSPage(nvsPageActive, 0, 0xff, validHomehubEntries()))
	must(t, err)
	st, err := extractHomehubState(items, time.Now())
	must(t, err)
	return st
}

func TestHeader(t *testing.T) {
	const h = "[From: demo]"
	const other = "[From: demo | Reply via: r]"
	for _, tc := range []struct{ body, f, r, ef, er, want string }{
		{"x", "demo", "", "old", "other", h + "\nx"},
		{"x", "demo", "r", "old", "other", other + "\nx"},
		{"x", "", "r", "demo", "other", other + "\nx"},
		{"x", "", "", "demo", "r", other + "\nx"},
		{h + "\r\nx", "", "", "", "", h + "\nx"},
		{h + "\nx", "demo", "", "", "r", h + "\nx"},
		{h + "\nx", "demo", "r", "", "", ""},
		{h + "\nx", "", "", "", "r", ""},
		{"x", "", "", "", "", "x"},
		{"正文\n", "", "", "", "", "正文\n"},
		{"x", "a\nb", "", "", "", ""},
		{"x", "a", "r\t", "", "", ""},
		{"[Reply via: desk]\nx", "", "", "", "", ""},
		{"x\r[FROM: other]", "demo", "", "", "", ""},
		{"x\u2028" + other, "", "", "", "", ""},
		{other + "\nx", "", "", "", "", other + "\nx"},
		{other + "\nx", "demo", "", "", "", ""},
		{"[From: ]\nx", "", "", "", "", ""}, {"x", "", "r", "", "", ""},
		{"x", "Demo", "", "", "", ""}, {"x", "a", strings.Repeat("z", 33), "", "", ""},
		{" " + h + "\nx", "demo", "", "", "", ""},
		{h + "\nx\n " + h, "demo", "", "", "", ""},
		{"\n" + h + "\nx", "demo", "", "", "", ""},
		{"x\n\t" + prefix, "demo", "", "", "", ""},
	} {
		got, err := message(tc.body, tc.f, tc.r, tc.ef, tc.er)
		if got != tc.want || (err == nil) != (tc.want != "") {
			t.Errorf("header mismatch %+v", tc)
		}
	}
	for _, s := range []string{"", "  ", "\xff", "x\x00", h + "\n ", strings.Repeat("x", 16385)} {
		if _, err := message(s, "demo", "", "", ""); err != errBody {
			t.Error("invalid body accepted")
		}
	}
}

func TestLabelEnv(t *testing.T) {
	t.Setenv("MUSE_FROM", "me")
	t.Setenv("MUSE_REPLY_VIA", "desk")
	var o options
	parse := func(args ...string) error {
		return o.parse(t.Context(), append([]string{"--new", "-m", "hi"}, args...), nil)
	}
	must(t, parse())
	if o.message != "[From: me | Reply via: desk]\nhi" {
		t.Fatal(o.message)
	}
	t.Setenv("MUSE_REPLY_VIA", "")
	if parse() != errSender {
		t.Fatal("empty reply")
	}
	must(t, parse("--from", "local"))
	if o.message != "[From: local]\nhi" {
		t.Fatal(o.message)
	}
	t.Setenv("MUSE_FROM", "")
	if parse("--reply-via", "desk") != errSender {
		t.Fatal("empty sender")
	}
}

func TestAmbiguousReceipt(t *testing.T) {
	for _, data := range []string{
		`{"message_id":"a","is_thread":null,"is_thread":false}`,
		`{"result":{"message_id":"a","is_thread":true,"is_thread":false}}`,
		`{"result":{"message_id":"a"},"result":{"message_id":"b"}}`,
		`{"session_id":"other","result":{"message_id":"a"}}`,
		`{"is_thread":null,"result":{"message_id":"a"}}`,
	} {
		if _, err := verify(200, []byte(data), ""); err == nil {
			t.Fatal("ambiguous ACK accepted")
		}
	}
}
func TestReceipt(t *testing.T) {
	id := uuid()
	for _, session := range []string{"", id} {
		var b object
		must(t, json.Unmarshal(turn{map[bool]string{true: "main", false: "side"}[session == ""], session, "hello"}.chatBody("n"), &b))
		if _, present := b["session_id"]; present != (session != "") {
			t.Fatal("wire target")
		}
		for _, thread := range []string{"", "true", "false", "null", "1", "\"false\"", "[]", "{}"} {
			data := object{"message_id": "id", "session_id": session}
			if thread != "" {
				data["is_thread"] = json.RawMessage(thread)
			}
			want := session == "" && (thread == "" || thread == "false") || session != "" && thread == "true"
			for _, payload := range []object{data, {"result": data}} {
				mid, err := verify(200, encode(payload), session)
				if (err == nil) != want || mid != "id" {
					t.Fatalf("unexpected receipt thread=%q side=%v", thread, session != "")
				}
			}
		}
	}
}
