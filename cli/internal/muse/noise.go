package muse

import (
	"context"
	"crypto/rand"

	"github.com/coder/websocket"
	"github.com/flynn/noise"
)

type socket interface {
	Read(context.Context) (websocket.MessageType, []byte, error)
	Write(context.Context, websocket.MessageType, []byte) error
}

type link struct {
	ws      socket
	tx, rx  *noise.CipherState
	pending assembler
}

func readBinary(ctx context.Context, ws socket) ([]byte, error) {
	typ, b, err := ws.Read(ctx)
	if err != nil {
		return nil, socketError{err}
	}
	if typ != websocket.MessageBinary {
		return nil, errWire
	}
	return b, nil
}
func writeBinary(ctx context.Context, ws socket, b []byte) error {
	if err := ws.Write(ctx, websocket.MessageBinary, b); err != nil {
		return socketError{err}
	}
	return nil
}

func connect(ctx context.Context, ws socket) (*link, error) {
	suite := noise.NewCipherSuite(noise.DH25519, noise.CipherAESGCM, noise.HashSHA256)
	// Linux initiator generates both keys per connection; VM bearer is at HTTP upgrade.
	kp, err := suite.GenerateKeypair(rand.Reader)
	if err != nil {
		return nil, err
	}
	hs, err := noise.NewHandshakeState(noise.Config{Initiator: true, Pattern: noise.HandshakeXX, CipherSuite: suite, StaticKeypair: kp})
	if err != nil {
		return nil, err
	}
	first, _, _, err := hs.WriteMessage(nil, nil)
	if err != nil {
		return nil, err
	}
	if err = writeBinary(ctx, ws, first); err != nil {
		return nil, err
	}
	second, err := readBinary(ctx, ws)
	if err != nil {
		return nil, err
	}
	if _, _, _, err = hs.ReadMessage(nil, second); err != nil {
		return nil, err
	}
	third, tx, rx, err := hs.WriteMessage(nil, nil)
	if err != nil {
		return nil, err
	}
	if err = writeBinary(ctx, ws, third); err != nil {
		return nil, err
	}
	return &link{ws, tx, rx, assembler{}}, nil
}

// One synchronous writer: backpressure from Write stops nonce advancement.
// Any framing, transport or AEAD error terminates this connection.
func (l *link) send(ctx context.Context, b []byte) error {
	parts, err := frames(b)
	if err != nil {
		return err
	}
	for _, p := range parts {
		ct, err := l.tx.Encrypt(nil, nil, p)
		if err != nil {
			return err
		}
		if err = writeBinary(ctx, l.ws, ct); err != nil {
			return err
		}
	}
	return nil
}
func (l *link) receive(ctx context.Context) (response, error) {
	for {
		ct, err := readBinary(ctx, l.ws)
		if err != nil {
			return response{}, err
		}
		p, err := l.rx.Decrypt(nil, nil, ct)
		if err != nil {
			return response{}, err
		}
		b, err := l.pending.add(p)
		if err != nil {
			return response{}, err
		}
		if b != nil {
			return decodeResponse(b)
		}
	}
}
