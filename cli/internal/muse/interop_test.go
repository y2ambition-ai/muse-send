package muse

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

type peer struct {
	in  io.WriteCloser
	out io.Reader
}

func (p peer) Write(_ context.Context, _ websocket.MessageType, b []byte) error {
	if err := binary.Write(p.in, binary.LittleEndian, uint32(len(b))); err != nil {
		return err
	}
	_, err := p.in.Write(b)
	return err
}
func (p peer) Read(context.Context) (websocket.MessageType, []byte, error) {
	var n uint32
	if err := binary.Read(p.out, binary.LittleEndian, &n); err != nil {
		return 0, nil, err
	}
	if n > 1<<20 {
		return 0, nil, errWire
	}
	b := make([]byte, n)
	_, err := io.ReadFull(p.out, b)
	return websocket.MessageBinary, b, err
}
func TestPythonPeer(t *testing.T) {
	if os.Getenv("MUSE_SDK_SRC") == "" {
		t.Skip("set MUSE_SDK_SRC to 78ae4c3 linux/src for SDK interop")
	}
	for _, target := range []string{"main", "side"} {
		for _, n := range []int{12, 10870, 16384, 4, 5, 6, 7} {
			t.Run(target+strconv.Itoa(n), func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				session := ""
				if target == "side" {
					session = uuid()
				}
				cmd := exec.CommandContext(ctx, "python3", "-IB", "testdata/peer.py", strconv.Itoa(n), session)
				cmd.Stderr = os.Stderr
				in, err := cmd.StdinPipe()
				must(t, err)
				out, err := cmd.StdoutPipe()
				must(t, err)
				must(t, cmd.Start())
				defer func() { in.Close(); must(t, cmd.Wait()) }()
				p := peer{in, out}
				node := "test-node"
				msg, err := message(strings.Repeat("&", n), "sample", "", "", "")
				must(t, err)
				b := turn{target, session, msg}.chatBody(node)
				if target == "side" && n == 10870 && (len(b) > 65536 || len(b) <= maxChunk-150) {
					t.Fatalf("adjust fixture %d", len(b))
				}
				var report Report
				err = systemIO().deliver(ctx, p, node, session, b, &report)
				if n <= 7 {
					var got object
					must(t, json.Unmarshal(encode(report), &got))
					if err == nil || got["verified"] != false || got["attempted"] != true || got["sent"] != true {
						t.Fatal(got)
					}
					if n == 7 {
						if got["message_id"] != nil || got["http_status"] != nil {
							t.Fatal("unexpected receipt")
						}
					} else if got["message_id"] != "test-id" || got["http_status"] != map[int]float64{4: 200, 5: 200, 6: 409}[n] {
						t.Fatal(got)
					}
					return
				}
				must(t, err)
				if !report.Verified || report.MessageID != "test-id" || !report.Registered || !report.Sent || report.Status != 200 {
					t.Fatal(report)
				}
			})
		}
	}
}
