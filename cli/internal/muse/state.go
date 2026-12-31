// Package muse sends single turns through an exclusively locked Muse device.
package muse

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	Version   = "1.0.0"
	apiRoot   = "https://api.muse.ai"
	noiseHost = "hatch.metaaivm.com"
)

type identity struct {
	Node   string `json:"node_id"`
	Device string `json:"device_id"`
	MAC    string `json:"mac"`
}

type tokens struct {
	Access  string `json:"access_token"`
	Refresh string `json:"refresh_token"`
}

type credentials struct {
	tokens
	Type         string `json:"token_type"`
	API          string `json:"api_url"`
	API2         string `json:"api_url_v2"`
	Host         string `json:"noise_host"`
	Preferred    string `json:"preferred_vm_id"`
	PreferredURL string `json:"preferred_vm_url,omitempty"`
}
type state struct {
	identity
	credentials
	Saved          int64 `json:"access_token_saved_at"`
	RotatedAt      int64 `json:"rotated_at,omitempty"`
	ImportedAt     int64 `json:"imported_at,omitempty"`
	TokenExpiresAt int64 `json:"access_token_expires_at,omitempty"`
	RefreshAfter   int64 `json:"refresh_after,omitempty"`
	WakeAfter      int64 `json:"wake_after,omitempty"`
	WakeBackoff    int64 `json:"wake_backoff,omitempty"`
}

func allowedAPI(s string) bool { return s == "" || s == apiRoot || s == "https://hatch-api.meta.ai" }

var printable = regexp.MustCompile("^[!-~]+$")

func (c credentials) check() error {
	if c.Type != "device" || !printable.MatchString(c.Access) || !printable.MatchString(c.Refresh) {
		return errors.New("error_missing_credentials")
	}
	if !allowedAPI(c.API) || !allowedAPI(c.API2) || (c.Host != "" && c.Host != noiseHost) {
		return errors.New("error_invalid_host")
	}
	if c.PreferredURL != "" && (len(c.PreferredURL) > 256 || !printable.MatchString(c.PreferredURL)) {
		return errors.New("error_invalid_preferred_vm_url")
	}
	return nil
}

// A separate lock inode survives state replacement. Hold it through refresh and use.
type Store struct {
	path, sdk string
	lock      *os.File
	*runtimeIO
	state state
}

func readSDKToken(dir, sdkFile string) (string, error) {
	if sdkFile == "" {
		sdkFile = filepath.Join(dir, "muse-sdk-token.env")
	}
	sdk, err := readPrivate(sdkFile)
	if err != nil {
		return "", err
	}
	m := regexp.MustCompile(`^MUSE_SDK_TOKEN=(mgst_[A-Za-z0-9_-]{42}[AEIMQUYcgkosw048])$`).FindSubmatch(bytes.TrimSpace(sdk))
	if m == nil {
		return "", errors.New("invalid SDK token file")
	}
	return string(m[1]), nil
}

func checkPrivateDir(dir string) error {
	clean := filepath.Clean(dir)
	info, err := os.Lstat(clean)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("state dir must be a real directory")
	}
	if info.Mode() != os.ModeDir|0700 {
		return errors.New("state dir must have mode 0700")
	}
	return nil
}

func openPrivateLock(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0600)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode() != 0600 {
		f.Close()
		return nil, errors.New("lock file must be a regular file with mode 0600")
	}
	return f, nil
}

func stateDir(dir string) (string, error) {
	if dir != "" {
		return filepath.Clean(dir), nil
	}
	home, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(home) {
		return "", errStore
	}
	return filepath.Join(home, ".config", "muse-send"), nil
}

var (
	errCommitted = errors.New("state committed, directory sync failed")
	errStore     = errors.New("store_invalid")
	errLock      = errors.New("lock_timeout")
)

func waitLock(ctx context.Context, f *os.File) error {
	for backoff := 5 * time.Millisecond; ; backoff = min(100*time.Millisecond, backoff*2) {
		if ctx.Err() != nil {
			return errLock
		}
		err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return nil
		}
		if err != unix.EWOULDBLOCK && err != unix.EINTR {
			return errStore
		}
		select {
		case <-ctx.Done():
			return errLock
		case <-time.After(backoff):
		}
	}
}

func (r *runtimeIO) Open(ctx context.Context, dir, sdkFile string) (*Store, error) {
	dir, err := stateDir(dir)
	if err != nil || checkPrivateDir(dir) != nil {
		return nil, errStore
	}
	path := filepath.Join(dir, "muse-mac-state.json")
	f, err := openPrivateLock(path + ".lock")
	if err != nil {
		return nil, errStore
	}
	owned := false
	defer func() {
		if !owned {
			f.Close()
		}
	}()
	r.observe("wait_lock")
	if err = waitLock(ctx, f); err != nil {
		return nil, err
	}
	sdk, err := readSDKToken(dir, sdkFile)
	if err != nil {
		return nil, errStore
	}
	s := &Store{path: path, sdk: sdk, lock: f, runtimeIO: r}
	data, err := readPrivate(path)
	if err != nil {
		return nil, errStore
	}
	st := &s.state
	if json.Unmarshal(data, st) != nil || st.check() != nil || st.API2 == "" || st.Host == "" || !regexp.MustCompile(`^([0-9a-f]{2}:){5}[0-9a-f]{2}$`).MatchString(st.MAC) || st.Device != "hatch-link:"+st.MAC || st.Node != "gadget-"+st.MAC[9:11]+st.MAC[12:14]+st.MAC[15:] || st.Saved <= 0 {
		return nil, errStore
	}
	owned = true
	return s, nil
}
func (s *Store) Close() error { return s.lock.Close() }

func readPrivate(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode() != 0600 {
		return nil, errors.New("private files must be regular files with mode 0600")
	}
	return io.ReadAll(f)
}

func (s *Store) writeState(st state, exclusive bool) error {
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	dir := filepath.Dir(s.path)
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	f, err := os.CreateTemp(dir, ".muse-state-*")
	if err != nil {
		return err
	}
	tmpName := f.Name()
	defer os.Remove(tmpName)
	if err = f.Chmod(0600); err == nil {
		_, err = f.Write(b)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if exclusive {
		// Kernel-atomic no-overwrite commit: fails with EEXIST if target already exists.
		if err = s.linkFile(tmpName, s.path); err != nil {
			return err
		}
		_ = os.Remove(tmpName)
	} else {
		if err = s.rename(tmpName, s.path); err != nil {
			return err
		}
	}
	s.state = st
	// Rename/Link is the commit point. A directory sync failure after this
	// point affects crash durability, not whether a reader sees the new pair.
	if err := s.syncDir(d); err != nil {
		return fmt.Errorf("%w: %w", errCommitted, err)
	}
	return nil
}

func (s *Store) save(st state) error { return s.writeState(st, false) }
