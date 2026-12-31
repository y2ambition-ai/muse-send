package muse

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"time"
)

const usage = `muse-send [send] (--new | --session UUIDv4 | --main) [--from LABEL [--reply-via LABEL]]
                 [-m|--message TEXT | -f|--file PATH | stdin]
muse-send probe | refresh
muse-send import-nvs --in PATH
Options: --state-dir DIR --sdk-file FILE --json
Except import-nvs: --lock-timeout DURATION (default 90s, maximum 10m)
Exit 5 or 6: check delivery before any resend.
`

var errArgs = errors.New("invalid_args")

type option struct {
	name    string
	boolean bool
	group   *choice
}
type choice struct {
	name, value string
	invalid     error
}

func (o option) String() string   { return "" }
func (o option) IsBoolFlag() bool { return o.boolean }
func (o option) Set(v string) error {
	c := o.group
	if c.name != "" || o.boolean && v != "true" || v == "" && o.name != "message" && o.name != "m" {
		c.invalid = errArgs
		switch o.name {
		case "main", "new", "session":
			c.invalid = errSession
		case "from", "reply-via":
			c.invalid = errSender
		}
		return c.invalid
	}
	c.name, c.value = o.name, v
	return nil
}

type options struct {
	action, dir, sdk, image string
	timeout                 time.Duration
	json                    bool
	turn
}

func (o *options) parse(ctx context.Context, args []string, in io.Reader) error {
	o.action = "send"
	if len(args) > 0 {
		switch args[0] {
		case "send", "probe", "refresh", "import-nvs":
			o.action, args = args[0], args[1:]
		}
	}
	fs := flag.NewFlagSet("muse-send", flag.ContinueOnError)
	// Never print FlagSet errors: they can quote arbitrary input or defaults.
	fs.SetOutput(io.Discard)
	var dir, sdk, image, timeout, structured, target, from, reply, source choice
	bind := func(c *choice, names ...string) {
		for _, name := range names {
			fs.Var(option{name, name == "json" || name == "new" || name == "main", c}, name, "")
		}
	}
	bind(&dir, "state-dir")
	bind(&sdk, "sdk-file")
	bind(&structured, "json")
	if o.action == "import-nvs" {
		bind(&image, "in")
	} else {
		bind(&timeout, "lock-timeout")
	}
	if o.action == "send" {
		bind(&target, "new", "session", "main")
		bind(&source, "m", "message", "f", "file")
		bind(&from, "from")
		bind(&reply, "reply-via")
	}
	err := fs.Parse(args)
	o.json = structured.name != ""
	if errors.Is(err, flag.ErrHelp) {
		return err
	}
	if err != nil || fs.NArg() != 0 {
		o.json = o.json || slices.Contains(args, "--json") || slices.Contains(args, "-json")
		for _, c := range []choice{target, from, reply} {
			if c.invalid != nil {
				return c.invalid
			}
		}
		return errArgs
	}
	o.dir, o.sdk, o.image = dir.value, sdk.value, image.value
	if o.dir == "" {
		o.dir = os.Getenv("MUSE_STATE_DIR")
	}
	if o.sdk == "" {
		o.sdk = os.Getenv("MUSE_SDK_FILE")
	}
	o.timeout = 90 * time.Second
	if timeout.name != "" {
		o.timeout, err = time.ParseDuration(timeout.value)
		if err != nil || o.timeout <= 0 || o.timeout > 10*time.Minute {
			return errArgs
		}
	}
	if o.action == "import-nvs" && o.image == "" {
		return errArgs
	}
	if o.action != "send" {
		return nil
	}
	if err = o.selectTarget(target.name, target.value); err != nil {
		return err
	}
	body, err := readBody(ctx, source, in)
	if err != nil {
		return err
	}
	envFrom, hasFrom := os.LookupEnv("MUSE_FROM")
	envReply, hasReply := os.LookupEnv("MUSE_REPLY_VIA")
	if from.name == "" && (hasFrom && envFrom == "" || reply.name == "" && hasReply && envReply == "") {
		return errSender
	}
	o.message, err = message(body, from.value, reply.value, envFrom, envReply)
	return err
}

type receiptMeta struct {
	Action  string `json:"action,omitempty"`
	Target  string `json:"target,omitempty"`
	Session string `json:"session_id,omitempty"`
	Code    int    `json:"exit_code"`
	Error   string `json:"error,omitempty"`
}

type result struct {
	receiptMeta
	*Report
	*ProbeReport
	*RefreshReport
	*ImportReport
}

// Embed only the active report: send and probe both define "registered".
// encoding/json drops both fields on collision even if one pointer is nil.
func (v result) MarshalJSON() ([]byte, error) {
	switch v.Action {
	case "probe":
		return json.Marshal(struct {
			receiptMeta
			*ProbeReport
		}{v.receiptMeta, v.ProbeReport})
	case "refresh":
		return json.Marshal(struct {
			receiptMeta
			*RefreshReport
		}{v.receiptMeta, v.RefreshReport})
	case "import-nvs":
		return json.Marshal(struct {
			receiptMeta
			*ImportReport
		}{v.receiptMeta, v.ImportReport})
	default:
		return json.Marshal(struct {
			receiptMeta
			*Report
		}{v.receiptMeta, v.Report})
	}
}

func (v *result) fail(code int, msg string) { v.Code = code; v.Error = msg }
func (v result) text() string {
	if v.Code != 0 {
		if v.Target == "" {
			return v.Error + "\n"
		}
		detail := "target=" + v.Target
		if v.Session != "" {
			detail += " session_id=" + v.Session
		}
		if v.Code == 4 {
			detail += " failure_stage=" + string(v.Stage)
			if v.Kind != "" {
				detail += " failure_kind=" + string(v.Kind)
			}
			if v.HTTPStatus != 0 {
				detail += fmt.Sprintf(" failure_http_status=%d", v.HTTPStatus)
			}
		}
		if v.MessageID != "" {
			detail += " message_id=" + v.MessageID
		}
		return v.Error + " (" + detail + ")\n"
	}
	switch v.Action {
	case "probe":
		p := v.ProbeReport
		return fmt.Sprintf("probe ok fetched=%t vm_count=%d noise=%t registered=%t commands=%d\n", p.Fetched, p.VMCount, p.NoiseConnected, p.Registered, p.Commands)
	case "refresh":
		return fmt.Sprintf("refresh ok rotated=%t access_token_saved_at=%d\n", v.Rotated, v.SavedAt)
	case "import-nvs":
		return fmt.Sprintf("import-nvs ok api_url_v2=%s noise_host=%s\n", v.APIURLV2, v.NoiseHost)
	}
	target := "target=main_verified thread=false"
	if v.Target == "side" {
		target = "session_id=" + v.Session + " target=verified thread=true"
	}
	return fmt.Sprintf("registered commands=0\nsent\nok %d %s %s\n", v.Status, v.MessageID, target)
}

func (r *runtimeIO) execute(ctx context.Context, o options, startAt int64, v *result) {
	if o.action == "import-nvs" {
		rep, err := r.ImportNVS(o.image, o.dir, o.sdk)
		if errors.Is(err, errCommitted) {
			v.fail(3, "store_io: state committed, directory sync failed")
		} else if errors.Is(err, ErrStateStore) {
			v.fail(3, "store_invalid: check permissions, lock or existing state")
		} else if err != nil {
			v.fail(2, "invalid_nvs")
		} else {
			*v.ImportReport = rep
		}
		return
	}
	v.Target, v.Session = o.target, o.session
	waiting, cancel := context.WithTimeout(ctx, o.timeout)
	s, err := r.Open(waiting, o.dir, o.sdk)
	cancel()
	if err != nil {
		v.fail(3, err.Error())
		return
	}
	defer s.Close()
	r.observe("locked")
	a := api{Store: s, http: r.http}
	defer a.http.CloseIdleConnections()
	limit := 3 * time.Minute
	if o.action == "probe" {
		limit = 45 * time.Second
	} else if o.action == "refresh" {
		limit = 30 * time.Second
	}
	action, stop := context.WithTimeout(ctx, limit)
	defer stop()
	switch o.action {
	case "probe":
		*v.ProbeReport, err = a.probe(action)
	case "refresh":
		*v.RefreshReport, err = a.Refresh(action, startAt)
	case "send":
		*v.Report, err = a.Send(action, o.turn)
		if err != nil && v.Attempted {
			r.observe("attempt_failed")
			v.fail(5, "delivery_unverified: check target before any resend")
			return
		}
	}
	if err != nil {
		switch {
		case errors.Is(err, errCooldown):
			v.fail(4, "refresh_cooldown")
		case o.action == "refresh":
			v.fail(4, "rotation_failed")
		default:
			v.fail(4, "pre_send_failed")
		}
		if o.action == "send" {
			v.diagnosis = err.(*failure).diagnosis
		}
	}
}

func Run(ctx context.Context, args []string, in io.Reader, out, stderr io.Writer) int {
	return systemIO().run(ctx, args, in, out, stderr)
}

func (r *runtimeIO) run(ctx context.Context, args []string, in io.Reader, out, stderr io.Writer) int {
	startAt := r.now().Unix()
	var o options
	err := o.parse(ctx, args, in)
	if errors.Is(err, flag.ErrHelp) {
		if _, err = io.WriteString(out, usage); err != nil {
			return 6
		}
		return 0
	}
	var v result
	v.Action = o.action
	switch o.action {
	case "probe":
		v.ProbeReport = &ProbeReport{}
	case "refresh":
		v.RefreshReport = &RefreshReport{}
	case "import-nvs":
		v.ImportReport = &ImportReport{}
	default:
		v.Action = ""
		v.Report = &Report{}
	}
	if err != nil {
		v.fail(2, err.Error())
	} else {
		r.execute(ctx, o, startAt, &v)
	}
	// execute closes the store even when a consumer stalls or breaks the pipe.
	if o.json {
		err = json.NewEncoder(out).Encode(v)
	} else {
		if v.Code != 0 {
			out = stderr
		}
		_, err = io.WriteString(out, v.text())
	}
	if err != nil {
		fmt.Fprintln(stderr, "output_failed; do not resend blindly")
		return 6
	}
	return v.Code
}
