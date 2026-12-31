package muse

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"testing"

	"github.com/coder/websocket"
	"github.com/flynn/noise"
)

// A synchronous VM, not a replacement for the client's protocol. It sees only
// encrypted socket traffic. Python SDK tests independently check framing.
type memoryVM struct {
	t           *testing.T
	hs          *noise.HandshakeState
	rx, tx      *noise.CipherState
	pending     assembler
	next        []byte
	uploads     []map[string]string
	acknowledge func(map[string]string) object
}

func newVM(t *testing.T) *memoryVM {
	suite := noise.NewCipherSuite(noise.DH25519, noise.CipherAESGCM, noise.HashSHA256)
	key, err := suite.GenerateKeypair(rand.Reader)
	must(t, err)
	hs, err := noise.NewHandshakeState(noise.Config{Pattern: noise.HandshakeXX, CipherSuite: suite, StaticKeypair: key})
	must(t, err)
	return &memoryVM{t: t, hs: hs, pending: assembler{}, acknowledge: ack}
}
func ack(body map[string]string) object {
	if id, side := body["session_id"]; side {
		return object{"message_id": "mid", "session_id": id, "is_thread": true}
	}
	return object{"message_id": "mid", "session_id": "main"}
}
func (p *memoryVM) open(context.Context, *http.Client, string, http.Header) (connection, int, error) {
	return p, 101, nil
}
func (p *memoryVM) CloseNow() error                          { return nil }
func (p *memoryVM) Close(websocket.StatusCode, string) error { return nil }
func (p *memoryVM) Read(context.Context) (websocket.MessageType, []byte, error) {
	if p.next == nil {
		return 0, nil, io.EOF
	}
	b := p.next
	p.next = nil
	return websocket.MessageBinary, b, nil
}
func (p *memoryVM) Write(_ context.Context, typ websocket.MessageType, b []byte) error {
	if typ != websocket.MessageBinary {
		return errWire
	}
	if p.rx == nil {
		_, rx, tx, err := p.hs.ReadMessage(nil, b)
		if err != nil {
			return err
		}
		if rx == nil {
			p.next, _, _, err = p.hs.WriteMessage(nil, nil)
		} else {
			p.rx, p.tx = rx, tx
		}
		return err
	}
	plain, err := p.rx.Decrypt(nil, nil, b)
	if err != nil {
		return err
	}
	raw, err := p.pending.add(plain)
	if raw == nil || err != nil {
		return err
	}
	env, err := parse(raw, "1", "2")
	must(p.t, err)
	req, err := parse(env.bin[2], "1", "24")
	must(p.t, err)
	switch req.num[1] {
	case control:
		if req.has[2] {
			return nil
		}
		part, err := parse(req.bin[4], "2", "1")
		must(p.t, err)
		var reg struct {
			ID, Method string
			Params     object
		}
		must(p.t, json.Unmarshal(part.bin[1][4:], &reg))
		if reg.Method != "link.register" || string(encode(reg.Params["commands_v2"])) != "{}" || reg.Params["is_wakeup_supported"] != false {
			return errors.New("invalid register")
		}
		msg := encode(object{"type": "res", "id": reg.ID, "ok": true})
		return p.respond(control, append(binary.LittleEndian.AppendUint32(nil, uint32(len(msg))), msg...))
	case chat:
		head, err := parse(req.bin[2], "5", "124")
		must(p.t, err)
		if string(head.bin[2]) != "/chat/stream" || head.num[5] != 1 {
			return errWire
		}
		var body map[string]string
		must(p.t, json.Unmarshal(head.bin[4], &body))
		p.uploads = append(p.uploads, body)
		reply := p.acknowledge(body)
		if reply == nil {
			return nil
		}
		return p.respond(chat, encode(reply))
	default:
		return errWire
	}
}
func (p *memoryVM) respond(id uint64, b []byte) error {
	resp := wire{}.num(1, 200).bin(3, b).end(4, id == chat)
	parts, err := frames(wire{}.bin(1, wire{}.num(1, id).bin(3, resp)))
	if err != nil {
		return err
	}
	p.next, err = p.tx.Encrypt(nil, nil, parts[0])
	return err
}

const vmList = `{"vm_list":[{"vm_id":"vm-fixture","vm_url":"wss://vm.example","vm_auth_token":"vm-bearer"}]}`
