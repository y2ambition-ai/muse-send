package muse

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/textproto"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/coder/websocket"
)

type stage string
type kind string

const (
	rotateCooldown    stage = "rotate_cooldown"
	rotateReserve     stage = "rotate_reserve"
	rotateRequest     stage = "rotate_request"
	rotateCommit      stage = "rotate_commit"
	vmLookup          stage = "vm_lookup"
	wssUpgrade        stage = "wss_upgrade"
	wakeCooldown      stage = "wake_cooldown"
	wakeReserve       stage = "wake_reserve"
	wakeRequest       stage = "wake_request"
	wakeWait          stage = "wake_wait"
	wakeLookup        stage = "wake_lookup"
	wakeVMChanged     stage = "wake_vm_changed"
	wakeWSSUpgrade    stage = "wake_wss_upgrade"
	noiseHandshake    stage = "noise_handshake"
	registrationStage stage = "registration"

	transport       kind = "transport"
	httpFailure     kind = "http"
	invalidResponse kind = "invalid_response"
	persist         kind = "persist"
	canceled        kind = "canceled"
)

// Only this projection crosses the CLI boundary. Never retain a URL, body or cause.
type diagnosis struct {
	Stage      stage `json:"failure_stage,omitempty"`
	Kind       kind  `json:"failure_kind,omitempty"`
	HTTPStatus int   `json:"failure_http_status,omitempty"`
}

type failure struct {
	diagnosis
	transient bool
}

func (f *failure) Error() string      { return string(f.Stage) }
func failed(s stage, k kind) *failure { return &failure{diagnosis: diagnosis{Stage: s, Kind: k}} }

var errCooldown = failed(rotateCooldown, "")

func rejected(s stage, code int) *failure {
	if code < 100 || code > 999 {
		return failed(s, invalidResponse)
	}
	return &failure{diagnosis: diagnosis{s, httpFailure, code}}
}

func interrupted(ctx context.Context, err error) bool {
	if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	// url.Error itself satisfies net.Error but can mask a wrapped Timeout.
	for ; err != nil; err = errors.Unwrap(err) {
		if n, ok := err.(net.Error); ok && n.Timeout() {
			return true
		}
		if joined, ok := err.(interface{ Unwrap() []error }); ok {
			for _, cause := range joined.Unwrap() {
				if interrupted(ctx, cause) {
					return true
				}
			}
		}
	}
	return false
}

// Called only before response headers or on an actual Noise socket read/write.
func isTransientTransport(ctx context.Context, err error) bool {
	var cert *tls.CertificateVerificationError
	var record tls.RecordHeaderError
	var roots x509.SystemRootsError
	var unknown x509.UnknownAuthorityError
	var invalid x509.CertificateInvalidError
	var host x509.HostnameError
	if interrupted(ctx, err) || errors.Is(err, errWire) || websocket.CloseStatus(err) != -1 ||
		errors.As(err, &cert) || errors.As(err, &record) || errors.As(err, &roots) ||
		errors.As(err, &unknown) || errors.As(err, &invalid) || errors.As(err, &host) {
		return false
	}
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.ErrClosedPipe) ||
		errors.Is(err, net.ErrClosed) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNABORTED) || errors.Is(err, syscall.EPIPE)
}

// Do and Dial can both return a nil response on EOF after an earlier
// redirect or informational response. Track headers per logical operation,
// not per client or VM; keep the client's original redirect policy.
func watchHeaders(ctx context.Context, c *http.Client) (context.Context, *http.Client, *atomic.Bool) {
	var seen atomic.Bool
	local := *c
	local.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		seen.Store(true)
		return c.CheckRedirect(req, via)
	}
	trace := &httptrace.ClientTrace{Got1xxResponse: func(int, textproto.MIMEHeader) error {
		seen.Store(true)
		return nil
	}}
	return httptrace.WithClientTrace(ctx, trace), &local, &seen
}

func transportError(ctx context.Context, s stage, err error, headersSeen bool) *failure {
	if interrupted(ctx, err) {
		return failed(s, canceled)
	}
	if errors.Is(err, errWire) || websocket.CloseStatus(err) != -1 {
		return failed(s, invalidResponse)
	}
	f := failed(s, transport)
	f.transient = !headersSeen && isTransientTransport(ctx, err)
	return f
}

// Noise library and control protocol errors are never socket disconnects.
type socketError struct{ error }

func sessionError(ctx context.Context, s stage, err error) *failure {
	var op socketError
	if errors.As(err, &op) {
		return transportError(ctx, s, op.error, false)
	}
	if interrupted(ctx, err) {
		return failed(s, canceled)
	}
	return failed(s, invalidResponse)
}

// The same api owns the lock, action deadline and budget across both lookups.
// nil means the caller may repeat just its failed operation.
func (a *api) waitRetry(ctx context.Context, err error) error {
	f, ok := err.(*failure)
	if !ok || !f.transient || a.transientRetried {
		return err
	}
	switch f.Stage {
	case vmLookup, wakeLookup, wssUpgrade, wakeWSSUpgrade, noiseHandshake:
	default:
		return err
	}
	if ctx.Err() != nil {
		return failed(f.Stage, canceled)
	}
	a.transientRetried = true
	if a.sleep(ctx, 250*time.Millisecond) != nil || ctx.Err() != nil {
		return failed(f.Stage, canceled)
	}
	return nil
}
