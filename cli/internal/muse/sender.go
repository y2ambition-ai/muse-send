package muse

import (
	"crypto/rand"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

var sideID = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

func uuid() string {
	var b [16]byte
	rand.Read(b[:])
	b[6] = b[6]&15 | 64
	b[8] = b[8]&63 | 128
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}

const (
	label   = "[a-z0-9][a-z0-9._-]{0,31}"
	prefix  = "[From: "
	middle  = " | Reply via: "
	maxBody = 16384
)

var (
	labelName  = regexp.MustCompile("^" + label + "$")
	header     = regexp.MustCompile("^" + regexp.QuoteMeta(prefix) + "(" + label + ")(?:" + regexp.QuoteMeta(middle) + "(" + label + "))?\\]$")
	reserved   = regexp.MustCompile(`(?i)^(?:\[from\s*:|\[reply via\s*:)`)
	errSender  = errors.New("invalid_sender")
	errSession = errors.New("invalid_session")
	errBody    = errors.New("invalid_body")
)

type turn struct{ target, session, message string }

func (t *turn) selectTarget(mode, value string) error {
	switch mode {
	case "main":
		t.target = "main"
	case "new":
		t.target, t.session = "side", uuid()
	case "session":
		if !sideID.MatchString(value) {
			return errSession
		}
		t.target, t.session = "side", value
	default:
		return errSession
	}
	return nil
}

func message(body, from, reply, envFrom, envReply string) (string, error) {
	if len(body) > maxBody || !utf8.ValidString(body) || strings.ContainsRune(body, 0) || strings.TrimSpace(body) == "" {
		return "", errBody
	}
	// Explicit --from overrides both inherited settings.
	if from == "" {
		from = envFrom
		if reply == "" {
			reply = envReply
		}
	}
	if from != "" && !labelName.MatchString(from) || reply != "" && (from == "" || !labelName.MatchString(reply)) {
		return "", errSender
	}
	first, rest, _ := strings.Cut(body, "\n")
	first = strings.TrimSuffix(first, "\r")
	if h := header.FindStringSubmatch(first); h != nil {
		if from != "" && (h[1] != from || h[2] != reply) {
			return "", errSender
		}
		if strings.TrimSpace(rest) == "" {
			return "", errBody
		}
		body = first + "\n" + rest
	} else {
		rest = body
		if from != "" {
			tag := prefix + from
			if reply != "" {
				tag += middle + reply
			}
			body = tag + "]\n" + body
		}
	}
	for _, line := range strings.FieldsFunc(rest, func(r rune) bool {
		return strings.ContainsRune("\r\n\v\f\u0085\u2028\u2029", r)
	}) {
		if reserved.MatchString(strings.TrimLeftFunc(line, func(r rune) bool { return unicode.IsSpace(r) || r == '\ufeff' })) {
			return "", errSender
		}
	}
	return body, nil
}
