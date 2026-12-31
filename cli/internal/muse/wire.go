package muse

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"strings"
	"time"

	pb "google.golang.org/protobuf/encoding/protowire"
)

// The two requests are the only streams on this one-shot connection.
// ServiceRequest field 1: gadget=6 for control, daemon=0 (omitted) for chat.
const (
	control   = 1
	chat      = 2
	maxChunk  = 65489
	maxChunks = 256
)

var errWire = errors.New("invalid Noise service frame")

type wire []byte

func (w wire) num(k pb.Number, n uint64) wire {
	if n == 0 {
		return w
	}
	return pb.AppendVarint(pb.AppendTag(w, k, pb.VarintType), n)
}
func (w wire) bin(k pb.Number, data []byte) wire {
	return pb.AppendBytes(pb.AppendTag(w, k, pb.BytesType), data)
}
func (w wire) str(k pb.Number, s string) wire { return w.bin(k, []byte(s)) }
func (w wire) end(k pb.Number, end bool) wire {
	if end {
		return w.num(k, 1)
	}
	return w
}

func envelope(id uint64, kind pb.Number, msg wire) wire {
	var req wire
	if id == control {
		req = req.num(1, 6)
	}
	return req.bin(2, wire{}.num(1, id).bin(kind, msg))
}
func post(id uint64, path string, body []byte, end bool) wire {
	req := wire{}.str(1, "POST").str(2, path)
	if id == chat {
		for _, h := range [][2]string{{"Content-Type", "application/json"}, {"x-request-id", uuid()}, {"x-app-id", "musegadget"}} {
			req = req.bin(3, wire{}.str(1, h[0]).str(2, h[1]))
		}
	}
	if len(body) > 0 {
		req = req.bin(4, body)
	}
	return envelope(id, 2, req.end(5, end))
}
func chunk(id uint64, b []byte, end bool) wire { return envelope(id, 4, wire{}.bin(1, b).end(2, end)) }

func frames(data []byte) ([]wire, error) {
	count := (len(data) + maxChunk - 1) / maxChunk
	if count < 1 || count > maxChunks {
		return nil, errWire
	}
	var raw [8]byte
	rand.Read(raw[:])
	id := binary.BigEndian.Uint64(raw[:])
	out := make([]wire, count)
	for i := range out {
		n := min(len(data), maxChunk)
		out[i] = wire{}.num(1, id).num(2, uint64(i)).num(3, uint64(count)).bin(4, data[:n])
		data = data[n:]
	}
	return out, nil
}

// Parse known scalar and length-delimited fields; ignore unknowns (including
// repeated response headers). Do not let duplicate fields change a receipt.
type fields struct {
	num [6]uint64
	bin [6][]byte
	has [6]bool
}

func parse(data []byte, ints, bins string) (fields, error) {
	var f fields
	for len(data) > 0 {
		k, typ, n := pb.ConsumeTag(data)
		if n < 0 {
			return f, errWire
		}
		data = data[n:]
		integer := k <= 5 && strings.IndexByte(ints, '0'+byte(k)) >= 0
		blob := k <= 5 && strings.IndexByte(bins, '0'+byte(k)) >= 0
		if !integer && !blob {
			n = pb.ConsumeFieldValue(k, typ, data)
		} else {
			if f.has[k] {
				return f, errWire
			}
			f.has[k] = true
			switch {
			case integer && typ == pb.VarintType:
				f.num[k], n = pb.ConsumeVarint(data)
			case blob && typ == pb.BytesType:
				f.bin[k], n = pb.ConsumeBytes(data)
			default:
				return f, errWire
			}
		}
		if n < 0 {
			return f, errWire
		}
		data = data[n:]
	}
	return f, nil
}

type assembly struct {
	created time.Time
	parts   [][]byte
	count   int
}
type assembler map[uint64]*assembly

func (a assembler) add(raw []byte) ([]byte, error) {
	f, err := parse(raw, "123", "4")
	if err != nil {
		return nil, err
	}
	id, index, total := f.num[1], f.num[2], f.num[3]
	if !f.has[3] {
		total = 1
	}
	if index >= total || total > maxChunks || len(f.bin[4]) > maxChunk {
		return nil, errWire
	}
	now := time.Now()
	for k, p := range a {
		if now.Sub(p.created) > time.Minute {
			delete(a, k)
		}
	}
	p := a[id]
	if p == nil {
		if len(a) >= 16 {
			return nil, errWire
		}
		p = &assembly{created: now, parts: make([][]byte, total)}
		a[id] = p
	}
	if len(p.parts) != int(total) || p.parts[index] != nil {
		return nil, errWire
	}
	p.parts[index] = append([]byte{}, f.bin[4]...)
	p.count++
	if p.count < len(p.parts) {
		return nil, nil
	}
	delete(a, id)
	b := bytes.Join(p.parts, nil)
	if len(b) == 0 {
		return nil, errWire
	}
	return b, nil
}

type response struct {
	stream uint64
	status uint64 // zero only for BodyChunk
	data   []byte
	end    bool
}

func decodeResponse(b []byte) (response, error) {
	var r response
	env, err := parse(b, "", "1")
	if err != nil {
		return r, err
	}
	f, err := parse(env.bin[1], "1", "2345")
	if err != nil || f.has[2] || f.has[5] || f.has[3] == f.has[4] {
		return r, errWire
	}
	r.stream = f.num[1]
	if f.has[3] {
		head, err := parse(f.bin[3], "14", "3")
		if err != nil || head.num[1] < 100 || head.num[1] > 599 {
			return r, errWire
		}
		r.status, r.data, r.end = head.num[1], head.bin[3], head.num[4] != 0
	} else {
		part, err := parse(f.bin[4], "2", "1")
		if err != nil {
			return r, err
		}
		r.data, r.end = part.bin[1], part.num[2] != 0
	}
	return r, nil
}

type object = map[string]any

// Wire objects are composed exclusively of strings, integers, bools and byte-free structs.
func encode(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}
