package muse

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"hash/crc32"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

type nvsEntrySpec struct {
	erased bool
	ns     byte
	typ    byte
	key    string
	str    string
	u8     byte
}

func buildNVSPage(pageState, seq uint32, ver byte, entries []nvsEntrySpec) []byte {
	page := bytes.Repeat([]byte{0xff}, nvsPageSize)
	if pageState == nvsPageUninitialized {
		return page
	}
	binary.LittleEndian.PutUint32(page[0:4], pageState)
	binary.LittleEndian.PutUint32(page[4:8], seq)
	page[8] = ver
	binary.LittleEndian.PutUint32(page[28:32], nvsCRC32(page[4:28]))

	bitmap := page[32:64]
	dataArea := page[64:]
	idx := 0
	setState := func(i int, st byte) {
		shift := uint((i % 4) * 2)
		bitmap[i/4] &^= 0x03 << shift
		bitmap[i/4] |= (st & 0x03) << shift
	}

	for _, e := range entries {
		st := nvsEntryWritten
		if e.erased {
			st = nvsEntryErased
		}
		ent := bytes.Repeat([]byte{0xff}, nvsEntrySize)
		ent[0] = e.ns
		ent[1] = e.typ
		ent[3] = 0xff
		keyBytes := make([]byte, 16)
		copy(keyBytes, e.key)
		copy(ent[8:24], keyBytes)

		span := 1
		var payload []byte
		switch e.typ {
		case nvsTypeU8:
			ent[2] = 1
			ent[24] = e.u8
		case nvsTypeStr:
			payload = append([]byte(e.str), 0)
			span = 1 + (len(payload)+nvsEntrySize-1)/nvsEntrySize
			ent[2] = byte(span)
			binary.LittleEndian.PutUint16(ent[24:26], uint16(len(payload)))
			binary.LittleEndian.PutUint16(ent[26:28], 0xffff)
			binary.LittleEndian.PutUint32(ent[28:32], nvsCRC32(payload))
		default:
			panic("unsupported test entry type")
		}
		c := crc32.Update(0xffffffff, crc32.IEEETable, ent[0:4])
		c = crc32.Update(c, crc32.IEEETable, ent[8:32])
		binary.LittleEndian.PutUint32(ent[4:8], c)

		copy(dataArea[idx*nvsEntrySize:(idx+1)*nvsEntrySize], ent)
		setState(idx, st)
		for j := 1; j < span; j++ {
			chunk := bytes.Repeat([]byte{0xff}, nvsEntrySize)
			start := (j - 1) * nvsEntrySize
			end := min(len(payload), start+nvsEntrySize)
			copy(chunk, payload[start:end])
			copy(dataArea[(idx+j)*nvsEntrySize:(idx+j+1)*nvsEntrySize], chunk)
			setState(idx+j, st)
		}
		idx += span
	}
	return page
}

func validHomehubEntries() []nvsEntrySpec {
	return []nvsEntrySpec{
		{ns: 0, typ: nvsTypeU8, key: "nvs.net80211", u8: 1},
		{ns: 0, typ: nvsTypeU8, key: "homehub", u8: 2},
		// Historical erased dirty marker & token must be ignored.
		{erased: true, ns: 2, typ: nvsTypeStr, key: "rp_open", str: "1"},
		{erased: true, ns: 2, typ: nvsTypeStr, key: "access_token", str: "stale-access"},
		// Unrelated Wi-Fi/proxy/username/proof keys must never be copied.
		{ns: 2, typ: nvsTypeStr, key: "ssid", str: "secret-wifi"},
		{ns: 2, typ: nvsTypeStr, key: "password", str: "secret-pass"},
		{ns: 2, typ: nvsTypeStr, key: "wifi_proxy", str: "http://proxy.invalid:7890"},
		{ns: 2, typ: nvsTypeStr, key: "username", str: "alice"},
		{ns: 2, typ: nvsTypeStr, key: "mg_proof_k", str: "deadbeef"},
		{ns: 2, typ: nvsTypeStr, key: "auth_token", str: "legacy-auth"},
		{ns: 2, typ: nvsTypeStr, key: "sdk_token", str: "mgst_" + strings.Repeat("B", 43)},
		// Committed homehub state.
		{ns: 2, typ: nvsTypeStr, key: "setup_complete", str: "1"},
		{ns: 2, typ: nvsTypeStr, key: "node_id", str: "gadget-a1b2c3"},
		{ns: 2, typ: nvsTypeStr, key: "access_token", str: "tok-access-0123456789abcdef0123456789"},
		{ns: 2, typ: nvsTypeStr, key: "refresh_token", str: "hatch_refresh:tok-refresh-9876543210"},
		{ns: 2, typ: nvsTypeStr, key: "api_url_v2", str: "https://api.muse.ai"},
		{ns: 2, typ: nvsTypeStr, key: "noise_host", str: "hatch.metaaivm.com"},
		{ns: 2, typ: nvsTypeStr, key: "setup_vm", str: "vm-preferred-1"},
		{ns: 2, typ: nvsTypeStr, key: "vm_url", str: "wss://vm-picked.example/ws"},
		{ns: 2, typ: nvsTypeStr, key: "tok_exp", str: "1893456000"},
	}
}

func writeTestSDK(t *testing.T, dir string) string {
	t.Helper()
	sdk := filepath.Join(dir, "muse-sdk-token.env")
	must(t, os.WriteFile(sdk, []byte("MUSE_SDK_TOKEN=mgst_"+strings.Repeat("A", 43)+"\n"), 0600))
	return sdk
}

func TestImportNVSSuccessAndSanitization(t *testing.T) {
	tmp := t.TempDir()
	sdk := writeTestSDK(t, tmp)
	img := append(buildNVSPage(nvsPageActive, 0, nvsMinSupportedVersion, validHomehubEntries()),
		buildNVSPage(nvsPageUninitialized, 0, 0xff, nil)...)
	nvsPath := filepath.Join(tmp, "nvs.bin")
	must(t, os.WriteFile(nvsPath, img, 0600))

	targetDir := filepath.Join(tmp, "takeover")
	rep, err := systemIO().ImportNVS(nvsPath, targetDir, sdk)
	must(t, err)
	if !rep.Imported || rep.APIURLV2 != apiRoot || rep.NoiseHost != noiseHost || !rep.HasPreferredVM || !rep.HasPreferredVMURL || !rep.HasTokenExpiresAt || rep.ImportedAt <= 0 {
		t.Fatalf("unexpected import report: %+v", rep)
	}

	dirInfo, err := os.Lstat(targetDir)
	must(t, err)
	if dirInfo.Mode().Perm() != 0700 {
		t.Fatalf("dir mode=%o", dirInfo.Mode().Perm())
	}
	statePath := filepath.Join(targetDir, "muse-mac-state.json")
	raw, err := readPrivate(statePath)
	must(t, err)
	for _, forbidden := range []string{"secret-wifi", "secret-pass", "proxy.invalid", "alice", "deadbeef", "legacy-auth", "stale-access", "mgst_"} {
		if strings.Contains(string(raw), forbidden) {
			t.Fatalf("forbidden field leaked into state: %s", forbidden)
		}
	}

	var st state
	must(t, json.Unmarshal(raw, &st))
	if st.Node != "gadget-a1b2c3" || st.MAC != "02:00:00:a1:b2:c3" || st.Device != "hatch-link:02:00:00:a1:b2:c3" {
		t.Fatalf("unexpected identity: %+v", st.identity)
	}
	if st.Access != "tok-access-0123456789abcdef0123456789" || st.Refresh != "hatch_refresh:tok-refresh-9876543210" {
		t.Fatalf("unexpected tokens: %+v", st.tokens)
	}
	if st.Preferred != "vm-preferred-1" || st.PreferredURL != "wss://vm-picked.example/ws" {
		t.Fatalf("unexpected VM preference: %+v", st.credentials)
	}
	if st.TokenExpiresAt != 1893456000 || st.Saved == 1893456000 || st.Saved != st.ImportedAt {
		t.Fatalf("tok_exp must not overwrite access_token_saved_at: saved=%d imported=%d exp=%d", st.Saved, st.ImportedAt, st.TokenExpiresAt)
	}

	// Verify Open() accepts the imported state unchanged.
	store, err := systemIO().Open(t.Context(), targetDir, sdk)
	must(t, err)
	must(t, store.Close())

	// Second import into the same directory must refuse to overwrite.
	if _, err := systemIO().ImportNVS(nvsPath, targetDir, sdk); !errors.Is(err, ErrStateStore) {
		t.Fatalf("expected overwrite refusal, got %v", err)
	}
}

func TestImportNVSRejectsPendingAndDeviceKeyStates(t *testing.T) {
	pendingKeys := []string{
		"owner_reset", "owner_wipe", "mg_q_forget", "setup_staged",
		"rp_open", "rp_token", "tok_update", "rp_at", "rp_rt", "rp_node",
		"dev_key", "dev_key_id", "bound_vm_id", "bound_vm_kind",
	}
	for _, key := range pendingKeys {
		for _, typ := range []byte{nvsTypeStr, nvsTypeU8} {
			entries := append(validHomehubEntries(), nvsEntrySpec{ns: 2, typ: typ, key: key, str: "1", u8: 1})
			img := buildNVSPage(nvsPageActive, 0, nvsMinSupportedVersion, entries)
			tmp := t.TempDir()
			sdk := writeTestSDK(t, tmp)
			nvsPath := filepath.Join(tmp, "nvs.bin")
			must(t, os.WriteFile(nvsPath, img, 0600))
			_, err := systemIO().ImportNVS(nvsPath, filepath.Join(tmp, "out"), sdk)
			if !errors.Is(err, ErrNVSInput) {
				t.Fatalf("key=%s typ=0x%02x expected ErrNVSInput, got %v", key, typ, err)
			}
		}
	}
}

func TestImportNVSRejectsIncompleteOrCorruptImages(t *testing.T) {
	tmp := t.TempDir()
	sdk := writeTestSDK(t, tmp)

	// Missing setup_complete.
	var noComplete []nvsEntrySpec
	for _, e := range validHomehubEntries() {
		if e.key != "setup_complete" {
			noComplete = append(noComplete, e)
		}
	}
	badCases := []struct {
		name string
		img  []byte
	}{
		{"wrong_size", make([]byte, 123)},
		{"no_setup_complete", buildNVSPage(nvsPageActive, 0, nvsMinSupportedVersion, noComplete)},
		{"setup_complete_zero", buildNVSPage(nvsPageActive, 0, nvsMinSupportedVersion, append(noComplete, nvsEntrySpec{ns: 2, typ: nvsTypeStr, key: "setup_complete", str: "0"}))},
		{"unsupported_version", buildNVSPage(nvsPageActive, 0, 0xfd, validHomehubEntries())},
		{"duplicate_active_key", buildNVSPage(nvsPageActive, 0, nvsMinSupportedVersion, append(validHomehubEntries(), nvsEntrySpec{ns: 2, typ: nvsTypeStr, key: "node_id", str: "gadget-a1b2c3"}))},
	}
	// Flip a byte in a valid page header CRC.
	corruptHdr := buildNVSPage(nvsPageActive, 0, nvsMinSupportedVersion, validHomehubEntries())
	corruptHdr[31] ^= 0xff
	badCases = append(badCases, struct {
		name string
		img  []byte
	}{"corrupt_header_crc", corruptHdr})

	// Flip a byte inside a string value payload (data CRC mismatch).
	corruptVal := buildNVSPage(nvsPageActive, 0, nvsMinSupportedVersion, validHomehubEntries())
	idx := bytes.Index(corruptVal, []byte("gadget-a1b2c3"))
	if idx < 0 {
		t.Fatal("missing fixture marker")
	}
	corruptVal[idx] ^= 0x01
	badCases = append(badCases, struct {
		name string
		img  []byte
	}{"corrupt_data_crc", corruptVal})

	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(tmp, tc.name+".bin")
			must(t, os.WriteFile(p, tc.img, 0600))
			if _, err := systemIO().ImportNVS(p, filepath.Join(tmp, "dir-"+tc.name), sdk); !errors.Is(err, ErrNVSInput) {
				t.Fatalf("%s: expected ErrNVSInput, got %v", tc.name, err)
			}
		})
	}
}

func TestImportNVSFreeingSkipsActivePage(t *testing.T) {
	// FREEING page holds committed valid data; ACTIVE page has an incomplete copy
	// with a different token that must be ignored per ESP-IDF nvs_bootloader.c.
	freeing := buildNVSPage(nvsPageFreeing, 1, nvsMinSupportedVersion, validHomehubEntries())
	active := buildNVSPage(nvsPageActive, 2, nvsMinSupportedVersion, []nvsEntrySpec{
		{ns: 2, typ: nvsTypeStr, key: "access_token", str: "incomplete-copy"},
	})
	tmp := t.TempDir()
	sdk := writeTestSDK(t, tmp)
	p := filepath.Join(tmp, "freeing.bin")
	must(t, os.WriteFile(p, append(freeing, active...), 0600))
	outDir := filepath.Join(tmp, "out")
	_, err := systemIO().ImportNVS(p, outDir, sdk)
	must(t, err)
	s, err := systemIO().Open(t.Context(), outDir, sdk)
	must(t, err)
	defer s.Close()
	if s.state.Access != "tok-access-0123456789abcdef0123456789" {
		t.Fatalf("read wrong page: %s", s.state.Access)
	}
}

func TestImportNVSRejectsPermissiveTargetDirAndLock(t *testing.T) {
	tmp := t.TempDir()
	sdk := writeTestSDK(t, tmp)
	p := filepath.Join(tmp, "nvs.bin")
	must(t, os.WriteFile(p, buildNVSPage(nvsPageActive, 0, nvsMinSupportedVersion, validHomehubEntries()), 0600))
	loose := filepath.Join(tmp, "loose")
	must(t, os.Mkdir(loose, 0755))
	must(t, os.Chmod(loose, 0755))
	if _, err := systemIO().ImportNVS(p, loose, sdk); !errors.Is(err, ErrStateStore) {
		t.Fatalf("expected ErrStateStore for loose dir, got %v", err)
	}
	if _, err := systemIO().Open(t.Context(), loose, sdk); err == nil {
		t.Fatal("Open must reject loose dir")
	}

	// Exact 0700 check: 0500 must be rejected.
	readonlyDir := filepath.Join(tmp, "ro")
	must(t, os.Mkdir(readonlyDir, 0700))
	must(t, os.Chmod(readonlyDir, 0500))
	t.Cleanup(func() { _ = os.Chmod(readonlyDir, 0700) })
	if err := checkPrivateDir(readonlyDir); err == nil {
		t.Fatal("checkPrivateDir must reject 0500 dir")
	}

	// Symlink directory even with trailing slash must be rejected.
	realDir := filepath.Join(tmp, "real")
	must(t, os.Mkdir(realDir, 0700))
	must(t, os.Chmod(realDir, 0700))
	symDir := filepath.Join(tmp, "sym")
	must(t, os.Symlink(realDir, symDir))
	if err := checkPrivateDir(symDir + "/"); err == nil {
		t.Fatal("checkPrivateDir must reject symlink with trailing slash")
	}

	// Exact 0600 check on lock file: 0700 must be rejected.
	strict := filepath.Join(tmp, "strict")
	must(t, os.Mkdir(strict, 0700))
	must(t, os.Chmod(strict, 0700))
	must(t, os.WriteFile(filepath.Join(strict, "muse-mac-state.json.lock"), nil, 0700))
	must(t, os.Chmod(filepath.Join(strict, "muse-mac-state.json.lock"), 0700))
	if _, err := systemIO().ImportNVS(p, strict, sdk); !errors.Is(err, ErrStateStore) {
		t.Fatalf("expected ErrStateStore for 0700 lock file, got %v", err)
	}

	// FIFO passed as private file must fail immediately without blocking.
	fifo := filepath.Join(tmp, "named.pipe")
	must(t, syscall.Mkfifo(fifo, 0600))
	if _, err := readPrivate(fifo); err == nil {
		t.Fatal("readPrivate must reject FIFO")
	}

	// Untrusted NVS key names must not be echoed into error messages.
	corruptKeyImg := buildNVSPage(nvsPageActive, 0, nvsMinSupportedVersion, append(validHomehubEntries(),
		nvsEntrySpec{ns: 2, typ: nvsTypeStr, key: "gadget-deadbe", str: "val"},
		nvsEntrySpec{ns: 2, typ: nvsTypeStr, key: "gadget-deadbe", str: "val2"},
	))
	corruptKeyPath := filepath.Join(tmp, "dup-key.bin")
	must(t, os.WriteFile(corruptKeyPath, corruptKeyImg, 0600))
	_, err := systemIO().ImportNVS(corruptKeyPath, filepath.Join(tmp, "out-dup"), sdk)
	if !errors.Is(err, ErrNVSInput) || strings.Contains(err.Error(), "gadget-deadbe") {
		t.Fatalf("error leaked untrusted NVS key: %v", err)
	}

	// Non-0xff byte in body of an uninitialized page must be rejected.
	badEmpty := buildNVSPage(nvsPageUninitialized, 0, 0xff, nil)
	badEmpty[4095] = 0x00
	badPath := filepath.Join(tmp, "bad-empty.bin")
	must(t, os.WriteFile(badPath, append(buildNVSPage(nvsPageActive, 0, nvsMinSupportedVersion, validHomehubEntries()), badEmpty...), 0600))
	if _, err := systemIO().ImportNVS(badPath, filepath.Join(tmp, "out2"), sdk); !errors.Is(err, ErrNVSInput) {
		t.Fatalf("expected ErrNVSInput for corrupt uninitialized page, got %v", err)
	}
}
