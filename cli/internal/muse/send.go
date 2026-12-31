package muse

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

const maxControl = 256 << 10

var messageID = regexp.MustCompile(`^[a-zA-Z0-9_.:-]{1,256}$`)

func (t turn) chatBody(node string) []byte {
	payload := object{"message": t.message, "device_id": node, "output_modality": "text"}
	if t.target == "side" {
		payload["session_id"] = t.session
	}
	return encode(payload)
}

func registration(id, node string) object {
	return object{"type": "req", "id": id, "method": "link.register", "params": object{
		"node_id": node, "display_name": "Mac Muse", "platform": "macos", "version": Version,
		"device_family": "gadget", "model_id": "muse-gadget-mac", "metadata": object{"model_name": "Mac Muse"},
		"is_wakeup_supported": false, "commands_v2": object{},
	}}
}
func controlMessage(m object) wire {
	b := encode(m)
	return chunk(control, append(binary.LittleEndian.AppendUint32(nil, uint32(len(b))), b...), false)
}

type registrationState struct {
	id, node  string
	ack, head bool
	buf       []byte
}

func (s *registrationState) feed(ctx context.Context, l *link, r response) error {
	if r.end || r.status != 0 && (s.head || r.status < 200 || r.status >= 300) {
		return errors.New("control refused or closed")
	}
	s.head = s.head || r.status != 0
	s.buf = append(s.buf, r.data...)
	for len(s.buf) >= 4 {
		size := int(binary.LittleEndian.Uint32(s.buf))
		if size < 2 || size > maxControl {
			return errWire
		}
		if len(s.buf) < 4+size {
			break
		}
		var m struct {
			ID, Event, Method, Type string
			OK                      *bool
			Error                   json.RawMessage
			Result                  json.RawMessage
		}
		if json.Unmarshal(s.buf[4:4+size], &m) != nil {
			return errWire
		}
		s.buf = s.buf[4+size:]
		if m.Event == "link.unpaired" || m.Event == "node.unpaired" {
			return errors.New("device unpaired")
		}
		if m.Method != "" {
			// No executor, command parameters or local file access. Reject all RPCs.
			if m.ID == "" || len(m.ID) > 256 {
				return errWire
			}
			reply := object{"method": "link.result", "id": m.ID, "ok": false, "error": "remote commands disabled"}
			if err := l.send(ctx, controlMessage(reply)); err != nil {
				return err
			}
		} else if m.ID == s.id {
			failure := string(m.Error)
			// Accept the Python SDK's explicit ok or the firmware's registered
			// status. A matching id by itself is not a registration.
			var reply struct {
				Status string
				Node   string `json:"node_id"`
			}
			if m.Result != nil && json.Unmarshal(m.Result, &reply) != nil {
				return errWire
			}
			accepted := m.OK != nil && *m.OK || reply.Status == "registered"
			if !accepted || m.Type != "res" || m.OK != nil && !*m.OK || reply.Status != "" && reply.Status != "registered" || reply.Node != "" && reply.Node != s.node || failure != "" && failure != "null" && failure != "false" {
				return errors.New("registration rejected")
			}
			s.ack = true
		}
	}
	return nil
}

func (l *link) register(ctx context.Context, node string) (*registrationState, error) {
	if err := l.send(ctx, post(control, "/api/gadget/control", nil, false)); err != nil {
		return nil, err
	}
	s := &registrationState{id: uuid(), node: node}
	if err := l.send(ctx, controlMessage(registration(s.id, node))); err != nil {
		return nil, err
	}
	for !s.ack {
		r, err := l.receive(ctx)
		if err != nil {
			return nil, err
		}
		if r.stream != control {
			return nil, errWire
		}
		if err = s.feed(ctx, l, r); err != nil {
			return nil, err
		}
	}
	return s, nil
}
func (l *link) upload(ctx context.Context, body []byte) error {
	if len(body) <= 64<<10 {
		return l.send(ctx, post(chat, "/chat/stream", body, true))
	}
	if err := l.send(ctx, post(chat, "/chat/stream", nil, false)); err != nil {
		return err
	}
	for len(body) > 0 {
		n := min(16<<10, len(body))
		if err := l.send(ctx, chunk(chat, body[:n], n == len(body))); err != nil {
			return err
		}
		body = body[n:]
	}
	return nil
}

type receipt struct {
	Message string          `json:"message_id"`
	Session string          `json:"session_id"`
	Thread  json.RawMessage `json:"is_thread"`
}

// Decode one authoritative ACK object. encoding/json normally merges
// duplicate members; never let a later value mask a contradictory target.
func decodeReceipt(b []byte) (receipt, error) {
	if !json.Valid(b) {
		return receipt{}, errWire
	}
	var got receipt
	var mixed bool
	for nested := false; ; nested = true {
		dec := json.NewDecoder(bytes.NewReader(b))
		if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
			return receipt{}, errWire
		}
		var result json.RawMessage
		seen := map[string]bool{}
		for dec.More() {
			key, err := dec.Token()
			if err != nil {
				return receipt{}, errWire
			}
			name := strings.ToLower(key.(string))
			var dest any
			switch name {
			case "message_id":
				dest = &got.Message
			case "session_id":
				dest = &got.Session
			case "is_thread":
				dest = &got.Thread
			case "result":
				dest = &result
			default:
				var ignored json.RawMessage
				if dec.Decode(&ignored) != nil {
					return receipt{}, errWire
				}
				continue
			}
			if seen[name] || dec.Decode(dest) != nil {
				return receipt{}, errWire
			}
			seen[name] = true
		}
		if result == nil {
			if mixed {
				return got, errWire
			}
			return got, nil
		}
		if nested {
			return receipt{}, errWire
		}
		// Keep a sole inner id for reconciliation even if outer target
		// fields invalidate delivery. Never choose between conflicting ids.
		mixed = len(seen) != 1
		if seen["message_id"] {
			return receipt{}, errWire
		}
		got = receipt{}
		b = result
	}
}

func verify(status uint64, b []byte, session string) (string, error) {
	got, parseErr := decodeReceipt(b)
	if status < 200 || status >= 300 {
		id := ""
		if messageID.MatchString(got.Message) {
			id = got.Message
		}
		return id, fmt.Errorf("chat HTTP %d", status)
	}
	if parseErr != nil {
		if messageID.MatchString(got.Message) {
			return got.Message, errWire
		}
		return "", errWire
	}
	if !messageID.MatchString(got.Message) {
		return "", errors.New("unknown message receipt")
	}
	if session == "" {
		if got.Thread != nil && string(got.Thread) != "false" {
			return got.Message, errors.New("message id returned but main chat not verified")
		}
	} else if got.Session != session || string(got.Thread) != "true" {
		return got.Message, errors.New("message id returned but side chat not verified")
	}
	return got.Message, nil
}

func (l *link) wait(ctx context.Context, s *registrationState, session string, result *Report) error {
	var body []byte
	for {
		r, err := l.receive(ctx)
		if err != nil {
			return err
		}
		switch r.stream {
		case control:
			if err = s.feed(ctx, l, r); err != nil {
				return err
			}
		case chat:
			if (result.Status == 0) == (r.status == 0) {
				return errWire
			}
			if r.status != 0 {
				result.Status = r.status
			}
			if len(body)+len(r.data) > 1<<20 {
				return errWire
			}
			body = append(body, r.data...)
			if r.end {
				id, err := verify(result.Status, body, session)
				result.MessageID = id
				if err != nil {
					return err
				}
				result.Verified = true
				return nil
			}
		default:
			return errWire
		}
	}
}

func (r *runtimeIO) deliver(ctx context.Context, ws socket, node, session string, body []byte, result *Report) error {
	handshake, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	l, err := connect(handshake, ws)
	if err != nil {
		return sessionError(handshake, noiseHandshake, err)
	}
	s, err := l.register(handshake, node)
	if err != nil {
		return sessionError(handshake, registrationStage, err)
	}
	result.Registered = true
	r.observe("registered")
	result.Attempted = true
	send, stop := context.WithTimeout(ctx, time.Minute)
	defer stop()
	if err = l.upload(send, body); err == nil {
		result.Sent = true
		err = l.wait(send, s, session, result)
	}
	if err != nil {
		return fmt.Errorf("chat attempted once; check target before any resend: %w", err)
	}
	return nil
}
