package muse

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	nvsPageSize    = 4096
	nvsEntrySize   = 32
	nvsEntryCount  = 126
	nvsMaxImageLen = 1 << 20

	nvsPageUninitialized uint32 = 0xffffffff
	nvsPageActive        uint32 = 0xfffffffe
	nvsPageFull          uint32 = 0xfffffffc
	nvsPageFreeing       uint32 = 0xfffffff8
	nvsPageCorrupt       uint32 = 0xfffffff0

	nvsMinSupportedVersion byte = 0xfe // v2 (0xfe) and v1 (0xff); lower values are newer formats

	nvsEntryEmpty   byte = 0x3
	nvsEntryWritten byte = 0x2
	nvsEntryErased  byte = 0x0
	nvsEntryIllegal byte = 0x1

	nvsTypeU8       byte = 0x01
	nvsTypeI8       byte = 0x11
	nvsTypeU16      byte = 0x02
	nvsTypeI16      byte = 0x12
	nvsTypeU32      byte = 0x04
	nvsTypeI32      byte = 0x14
	nvsTypeU64      byte = 0x08
	nvsTypeI64      byte = 0x18
	nvsTypeStr      byte = 0x21
	nvsTypeBlob     byte = 0x41
	nvsTypeBlobData byte = 0x42
	nvsTypeBlobIdx  byte = 0x48
)

var (
	// ErrNVSInput marks an invalid, corrupt, incomplete, or pending-journal NVS image.
	ErrNVSInput = errors.New("invalid NVS input")
	// ErrStateStore marks a local state directory, permission, lock, or overwrite failure.
	ErrStateStore = errors.New("state store error")

	gadgetNodePattern = regexp.MustCompile(`^gadget-([0-9a-f]{6})$`)
)

// ImportReport describes the non-sensitive outcome of an NVS takeover import.
type ImportReport struct {
	Imported          bool   `json:"imported"`
	APIURLV2          string `json:"api_url_v2,omitempty"`
	NoiseHost         string `json:"noise_host,omitempty"`
	HasPreferredVM    bool   `json:"has_preferred_vm"`
	HasPreferredVMURL bool   `json:"has_preferred_vm_url"`
	HasTokenExpiresAt bool   `json:"has_token_expires_at"`
	ImportedAt        int64  `json:"imported_at,omitempty"`
}

type nvsItem struct {
	ns       byte
	typ      byte
	chunkIdx byte
	key      string
	str      string
}

func nvsCRC32(b []byte) uint32 {
	return crc32.Update(0xffffffff, crc32.IEEETable, b)
}

func nvsEntryState(bitmap []byte, idx int) byte {
	return (bitmap[idx/4] >> uint((idx%4)*2)) & 0x03
}

func isScalarNVSType(t byte) bool {
	switch t {
	case nvsTypeU8, nvsTypeI8, nvsTypeU16, nvsTypeI16, nvsTypeU32, nvsTypeI32, nvsTypeU64, nvsTypeI64:
		return true
	default:
		return false
	}
}

func parsePlaintextNVS(raw []byte) (map[string]nvsItem, error) {
	if len(raw) == 0 || len(raw)%nvsPageSize != 0 || len(raw) > nvsMaxImageLen {
		return nil, fmt.Errorf("%w: NVS image size must be a positive multiple of 4096 bytes", ErrNVSInput)
	}
	type pageInfo struct {
		state uint32
		seq   uint32
		data  []byte
	}
	var pages []pageInfo
	activeCount, freeingCount := 0, 0
	for off := 0; off < len(raw); off += nvsPageSize {
		p := raw[off : off+nvsPageSize]
		st := binary.LittleEndian.Uint32(p[0:4])
		switch st {
		case nvsPageUninitialized:
			for _, b := range p {
				if b != 0xff {
					return nil, fmt.Errorf("%w: corrupt uninitialized page", ErrNVSInput)
				}
			}
			continue
		case nvsPageActive, nvsPageFull, nvsPageFreeing:
			ver := p[8]
			if ver < nvsMinSupportedVersion {
				return nil, fmt.Errorf("%w: unsupported NVS format version 0x%02x", ErrNVSInput, ver)
			}
			wantCRC := binary.LittleEndian.Uint32(p[28:32])
			if nvsCRC32(p[4:28]) != wantCRC {
				return nil, fmt.Errorf("%w: page header CRC mismatch", ErrNVSInput)
			}
			if st == nvsPageActive {
				activeCount++
			}
			if st == nvsPageFreeing {
				freeingCount++
			}
			pages = append(pages, pageInfo{
				state: st,
				seq:   binary.LittleEndian.Uint32(p[4:8]),
				data:  p,
			})
		case nvsPageCorrupt:
			return nil, fmt.Errorf("%w: corrupt NVS page present", ErrNVSInput)
		default:
			return nil, fmt.Errorf("%w: unknown NVS page state 0x%08x", ErrNVSInput, st)
		}
	}
	if activeCount > 1 || freeingCount > 1 {
		return nil, fmt.Errorf("%w: inconsistent NVS page states (active=%d freeing=%d)", ErrNVSInput, activeCount, freeingCount)
	}
	// Follow ESP-IDF nvs_bootloader.c: if a FREEING page exists, page migration
	// was interrupted and the ACTIVE target page must be skipped.
	filtered := pages[:0]
	for _, p := range pages {
		if freeingCount > 0 && p.state == nvsPageActive {
			continue
		}
		filtered = append(filtered, p)
	}
	slices.SortFunc(filtered, func(a, b pageInfo) int {
		if a.seq < b.seq {
			return -1
		}
		if a.seq > b.seq {
			return 1
		}
		return 0
	})
	for i := 1; i < len(filtered); i++ {
		if filtered[i].seq == filtered[i-1].seq {
			return nil, fmt.Errorf("%w: duplicate NVS page sequence number %d", ErrNVSInput, filtered[i].seq)
		}
	}

	var all []nvsItem
	homehubNS := byte(0)
	homehubFound := false
	for _, pg := range filtered {
		bitmap := pg.data[nvsEntrySize : 2*nvsEntrySize]
		entries := pg.data[2*nvsEntrySize:]
		for i := 0; i < nvsEntryCount; {
			switch nvsEntryState(bitmap, i) {
			case nvsEntryEmpty, nvsEntryErased:
				i++
				continue
			case nvsEntryIllegal:
				return nil, fmt.Errorf("%w: illegal NVS entry state", ErrNVSInput)
			case nvsEntryWritten:
			}
			ent := entries[i*nvsEntrySize : (i+1)*nvsEntrySize]
			hdrCRC := crc32.Update(0xffffffff, crc32.IEEETable, ent[0:4])
			hdrCRC = crc32.Update(hdrCRC, crc32.IEEETable, ent[8:32])
			if hdrCRC != binary.LittleEndian.Uint32(ent[4:8]) {
				return nil, fmt.Errorf("%w: NVS entry header CRC mismatch", ErrNVSInput)
			}
			ns := ent[0]
			typ := ent[1]
			span := int(ent[2])
			chunkIdx := ent[3]
			if span < 1 || i+span > nvsEntryCount {
				return nil, fmt.Errorf("%w: NVS entry span out of bounds", ErrNVSInput)
			}
			for j := 1; j < span; j++ {
				if nvsEntryState(bitmap, i+j) != nvsEntryWritten {
					return nil, fmt.Errorf("%w: truncated NVS multi-entry span", ErrNVSInput)
				}
			}
			nul := bytes.IndexByte(ent[8:24], 0)
			if nul <= 0 {
				return nil, fmt.Errorf("%w: invalid NVS key name", ErrNVSInput)
			}
			key := string(ent[8 : 8+nul])
			item := nvsItem{ns: ns, typ: typ, chunkIdx: chunkIdx, key: key}

			switch {
			case isScalarNVSType(typ), typ == nvsTypeBlobIdx:
				if span != 1 {
					return nil, fmt.Errorf("%w: invalid span for NVS scalar/index entry", ErrNVSInput)
				}
				if typ == nvsTypeBlobIdx {
					const maxBlobIdxSize = 127 * (nvsEntryCount - 1) * nvsEntrySize
					if chunkIdx != 0xff || binary.LittleEndian.Uint32(ent[24:28]) > maxBlobIdxSize {
						return nil, fmt.Errorf("%w: invalid NVS BLOB_IDX metadata", ErrNVSInput)
					}
				}
				if ns == 0 && typ == nvsTypeU8 && key == "homehub" {
					id := ent[24]
					if id == 0 || id == 0xff {
						return nil, fmt.Errorf("%w: invalid homehub namespace id", ErrNVSInput)
					}
					if homehubFound && homehubNS != id {
						return nil, fmt.Errorf("%w: duplicate homehub namespace definition", ErrNVSInput)
					}
					homehubNS = id
					homehubFound = true
				}
			case typ == nvsTypeStr, typ == nvsTypeBlob, typ == nvsTypeBlobData:
				if typ == nvsTypeBlobData && chunkIdx == 0xff {
					return nil, fmt.Errorf("%w: invalid NVS BLOB_DATA chunk index", ErrNVSInput)
				}
				size := int(binary.LittleEndian.Uint16(ent[24:26]))
				wantDataCRC := binary.LittleEndian.Uint32(ent[28:32])
				if typ == nvsTypeStr && size == 0 {
					return nil, fmt.Errorf("%w: empty raw NVS string entry", ErrNVSInput)
				}
				wantSpan := 1 + (size+nvsEntrySize-1)/nvsEntrySize
				if span != wantSpan {
					return nil, fmt.Errorf("%w: NVS entry span mismatch", ErrNVSInput)
				}
				data := entries[(i+1)*nvsEntrySize : (i+1)*nvsEntrySize+size]
				if nvsCRC32(data) != wantDataCRC {
					return nil, fmt.Errorf("%w: NVS entry data CRC mismatch", ErrNVSInput)
				}
				if typ == nvsTypeStr {
					if data[size-1] != 0 || bytes.IndexByte(data[:size-1], 0) >= 0 {
						return nil, fmt.Errorf("%w: malformed NUL termination in NVS string", ErrNVSInput)
					}
					item.str = string(data[:size-1])
				}
			default:
				return nil, fmt.Errorf("%w: unsupported NVS item type 0x%02x", ErrNVSInput, typ)
			}
			all = append(all, item)
			i += span
		}
	}
	if !homehubFound {
		return nil, fmt.Errorf("%w: homehub namespace not found", ErrNVSInput)
	}
	out := make(map[string]nvsItem)
	for _, item := range all {
		if item.ns != homehubNS {
			continue
		}
		if item.typ == nvsTypeBlobData {
			// Record presence of key without treating multi-chunk data as duplicate.
			if _, ok := out[item.key]; !ok {
				out[item.key] = item
			}
			continue
		}
		if _, exists := out[item.key]; exists {
			return nil, fmt.Errorf("%w: duplicate active key in homehub namespace", ErrNVSInput)
		}
		out[item.key] = item
	}
	return out, nil
}

func isPendingOrUnsupportedHomehubKey(key string) bool {
	if strings.HasPrefix(key, "rp_") || strings.HasPrefix(key, "dev_key") || strings.HasPrefix(key, "bound_vm_") {
		return true
	}
	switch key {
	case "owner_reset", "owner_wipe", "mg_q_forget", "setup_staged", "tok_update":
		return true
	default:
		return false
	}
}

func extractHomehubState(items map[string]nvsItem, now time.Time) (state, error) {
	for k := range items {
		if isPendingOrUnsupportedHomehubKey(k) {
			return state{}, fmt.Errorf("%w: refusing takeover while pending or device-key state is present", ErrNVSInput)
		}
	}
	getStr := func(key string) (string, bool, error) {
		it, ok := items[key]
		if !ok {
			return "", false, nil
		}
		if it.typ != nvsTypeStr {
			return "", true, fmt.Errorf("%w: key %q is not a string", ErrNVSInput, key)
		}
		return it.str, true, nil
	}

	complete, ok, err := getStr("setup_complete")
	if err != nil {
		return state{}, err
	}
	if !ok || complete != "1" {
		return state{}, fmt.Errorf("%w: setup_complete is not committed (must be \"1\")", ErrNVSInput)
	}
	nodeID, ok, err := getStr("node_id")
	if err != nil || !ok {
		if err != nil {
			return state{}, err
		}
		return state{}, fmt.Errorf("%w: missing node_id", ErrNVSInput)
	}
	m := gadgetNodePattern.FindStringSubmatch(nodeID)
	if m == nil {
		return state{}, fmt.Errorf("%w: unsupported node_id format", ErrNVSInput)
	}
	// Deterministic locally-administered MAC matching node_id's last 3 octets
	// without exposing any physical hardware OUI.
	suffix := m[1]
	macAddr := fmt.Sprintf("02:00:00:%s:%s:%s", suffix[0:2], suffix[2:4], suffix[4:6])

	access, ok, err := getStr("access_token")
	if err != nil || !ok {
		if err != nil {
			return state{}, err
		}
		return state{}, fmt.Errorf("%w: missing access_token", ErrNVSInput)
	}
	refresh, ok, err := getStr("refresh_token")
	if err != nil || !ok {
		if err != nil {
			return state{}, err
		}
		return state{}, fmt.Errorf("%w: missing refresh_token", ErrNVSInput)
	}
	apiURL, _, err := getStr("api_url")
	if err != nil {
		return state{}, err
	}
	apiURL2, _, err := getStr("api_url_v2")
	if err != nil {
		return state{}, err
	}
	if apiURL2 == "" {
		apiURL2 = apiRoot
	}
	host, _, err := getStr("noise_host")
	if err != nil {
		return state{}, err
	}
	if host == "" {
		host = noiseHost
	}
	setupVM, _, err := getStr("setup_vm")
	if err != nil {
		return state{}, err
	}
	if setupVM != "" && (len(setupVM) > 64 || !printable.MatchString(setupVM)) {
		return state{}, fmt.Errorf("%w: invalid setup_vm", ErrNVSInput)
	}
	vmURL, _, err := getStr("vm_url")
	if err != nil {
		return state{}, err
	}
	if vmURL != "" && (len(vmURL) > 256 || !printable.MatchString(vmURL)) {
		return state{}, fmt.Errorf("%w: invalid vm_url", ErrNVSInput)
	}
	var tokenExpiresAt int64
	if expStr, hasExp, err := getStr("tok_exp"); err != nil {
		return state{}, err
	} else if hasExp && expStr != "" {
		v, perr := strconv.ParseInt(expStr, 10, 64)
		if perr != nil || v <= 0 {
			return state{}, fmt.Errorf("%w: invalid tok_exp", ErrNVSInput)
		}
		tokenExpiresAt = v
	}

	creds := credentials{
		tokens:       tokens{Access: access, Refresh: refresh},
		Type:         "device",
		API:          apiURL,
		API2:         apiURL2,
		Host:         host,
		Preferred:    setupVM,
		PreferredURL: vmURL,
	}
	if err := creds.check(); err != nil {
		return state{}, fmt.Errorf("%w: %v", ErrNVSInput, err)
	}
	ts := now.Unix()
	if ts <= 0 {
		return state{}, fmt.Errorf("%w: invalid import timestamp", ErrNVSInput)
	}
	return state{
		identity: identity{
			Node:   nodeID,
			Device: "hatch-link:" + macAddr,
			MAC:    macAddr,
		},
		credentials:    creds,
		Saved:          ts,
		ImportedAt:     ts,
		TokenExpiresAt: tokenExpiresAt,
	}, nil
}

func ensurePrivateDir(dir string) error {
	clean := filepath.Clean(dir)
	_, err := os.Lstat(clean)
	if errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(clean, 0700); err != nil {
			return fmt.Errorf("%w: create state dir: %v", ErrStateStore, err)
		}
		if err := os.Chmod(clean, 0700); err != nil {
			return fmt.Errorf("%w: chmod state dir: %v", ErrStateStore, err)
		}
	}
	if err := checkPrivateDir(clean); err != nil {
		return fmt.Errorf("%w: %v", ErrStateStore, err)
	}
	return nil
}

// ImportNVS parses a plaintext ESP32 NVS partition image, validates the committed
// homehub state, and atomically writes muse-mac-state.json into dir (0700/0600).
// It refuses to overwrite an existing state file and never copies Wi-Fi, proxy,
// username, or device-key fields.
func (r *runtimeIO) ImportNVS(nvsPath, dir, sdkFile string) (ImportReport, error) {
	image, err := os.Open(nvsPath)
	if err != nil {
		return ImportReport{}, ErrNVSInput
	}
	defer image.Close()
	raw, err := io.ReadAll(io.LimitReader(image, nvsMaxImageLen+1))
	if err != nil {
		return ImportReport{}, fmt.Errorf("%w: read NVS image: %v", ErrNVSInput, err)
	}
	items, err := parsePlaintextNVS(raw)
	if err != nil {
		return ImportReport{}, err
	}
	st, err := extractHomehubState(items, r.now())
	if err != nil {
		return ImportReport{}, err
	}
	dir, err = stateDir(dir)
	if err != nil {
		return ImportReport{}, ErrStateStore
	}
	if err := ensurePrivateDir(dir); err != nil {
		return ImportReport{}, err
	}
	path := filepath.Join(dir, "muse-mac-state.json")
	f, err := openPrivateLock(path + ".lock")
	if err != nil {
		return ImportReport{}, fmt.Errorf("%w: open state lock: %v", ErrStateStore, err)
	}
	defer f.Close()
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if err != nil {
		return ImportReport{}, fmt.Errorf("%w: lock state dir: %v", ErrStateStore, err)
	}
	sdk, err := readSDKToken(dir, sdkFile)
	if err != nil {
		return ImportReport{}, ErrStateStore
	}
	if _, err := os.Lstat(path); err == nil {
		return ImportReport{}, fmt.Errorf("%w: refusing to overwrite existing muse-mac-state.json", ErrStateStore)
	} else if !errors.Is(err, os.ErrNotExist) {
		return ImportReport{}, fmt.Errorf("%w: check existing state: %v", ErrStateStore, err)
	}
	s := &Store{path: path, sdk: sdk, lock: f, runtimeIO: r}
	if err := s.writeState(st, true); err != nil {
		return ImportReport{}, fmt.Errorf("%w: %w", ErrStateStore, err)
	}
	return ImportReport{
		Imported:          true,
		APIURLV2:          st.API2,
		NoiseHost:         st.Host,
		HasPreferredVM:    st.Preferred != "",
		HasPreferredVMURL: st.PreferredURL != "",
		HasTokenExpiresAt: st.TokenExpiresAt > 0,
		ImportedAt:        st.ImportedAt,
	}, nil
}
