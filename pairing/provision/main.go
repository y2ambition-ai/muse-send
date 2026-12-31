// muse-esp32-provision checks status or provisions an unconfigured board.
package main

import (
	"bytes"
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"syscall"
	"time"

	"go.bug.st/serial"
)

var statusLine = regexp.MustCompile(`^status sdk=[01] link=[01]$`)

type console struct {
	port    io.ReadWriter
	id      string
	line    []byte
	pending []byte
}

func (c *console) write(command string) error {
	frame := ">muse " + c.id + " " + command + "\n"
	n, err := io.WriteString(c.port, frame)
	if err == nil && n != len(frame) {
		return io.ErrShortWrite
	}
	return err
}

// Native serial reads return 0,nil on the short polling timeout. Bound the
// whole exchange even when other firmware logs keep arriving.
func (c *console) next(until time.Time) (string, error) {
	return c.readPrefix("@muse "+c.id+" ", until)
}

func (c *console) readPrefix(prefix string, until time.Time) (string, error) {
	var buf [512]byte
	for time.Now().Before(until) {
		if len(c.pending) == 0 {
			n, err := c.port.Read(buf[:])
			if err != nil {
				return "", err
			}
			c.pending = buf[:n]
			if n == 0 {
				continue
			}
		}
		b := c.pending[0]
		c.pending = c.pending[1:]
		if b != '\n' {
			// A CH340 can deliver an unterminated tail of an old heartbeat
			// on open. Retain the latest frame, not the start of that log.
			if len(c.line) == 1024 {
				c.line = c.line[:copy(c.line, c.line[512:])]
			}
			c.line = append(c.line, b)
			continue
		}
		line := strings.TrimSuffix(string(c.line), "\r")
		c.line = c.line[:0]
		if pos := strings.LastIndex(line, prefix); pos >= 0 {
			value := line[pos+len(prefix):]
			if strings.HasPrefix(value, "error ") || strings.HasPrefix(value, "unknown ") {
				return "", errors.New("board rejected command")
			}
			return value, nil
		}
	}
	return "", errors.New("serial timeout")
}

func (c *console) status() (string, error) {
	if err := c.write("status"); err != nil {
		return "", err
	}
	line, err := c.next(time.Now().Add(5 * time.Second))
	if err != nil {
		return "", err
	}
	if !statusLine.MatchString(line) {
		return "", errors.New("bad status")
	}
	return line, nil
}

func (c *console) provision(path string) error {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() || fi.Mode().Perm() != 0600 || fi.Size() > 256 {
		return errors.New("expected a regular SDK file with mode 0600")
	}
	raw, err := io.ReadAll(io.LimitReader(f, 257))
	if err != nil {
		return err
	}
	m := regexp.MustCompile(`^MUSE_SDK_TOKEN=(mgst_[A-Za-z0-9_-]{42}[AEIMQUYcgkosw048])$`).FindSubmatch(bytes.TrimSpace(raw))
	if m == nil {
		return errors.New("bad SDK file format")
	}
	state, err := c.status()
	if err != nil {
		return err
	}
	if state != "status sdk=0 link=0" {
		return errors.New("expected unconfigured board; refusing to replace SDK token")
	}
	frame := ">sdk_token=" + string(m[1]) + "\n"
	n, err := io.WriteString(c.port, frame)
	if err != nil {
		return err
	}
	if n != len(frame) {
		return io.ErrShortWrite
	}
	answer, err := c.readPrefix("@sdk_token ", time.Now().Add(10*time.Second))
	if err != nil || answer != "ok" {
		return errors.New("no token acknowledgement; check -status after restart")
	}
	fmt.Println("@sdk_token ok")
	return nil
}

func run() error {
	port := flag.String("port", "", "USB UART device (required)")
	status := flag.Bool("status", false, "check board status")
	provision := flag.Bool("provision", false, "write SDK token once")
	path := flag.String("sdk-file", "", "SDK file (required for -provision)")
	flag.Parse()
	if *port == "" || flag.NArg() != 0 || *status == *provision || *provision != (*path != "") {
		return errors.New("usage: muse-esp32-provision -port DEVICE (-status | -provision -sdk-file PATH)")
	}
	p, err := serial.Open(*port, &serial.Mode{BaudRate: 115200, DataBits: 8, InitialStatusBits: &serial.ModemOutputBits{}})
	if err != nil {
		return err
	}
	defer p.Close()
	if err := p.ResetInputBuffer(); err != nil {
		return err
	}
	if err := p.SetReadTimeout(250 * time.Millisecond); err != nil {
		return err
	}
	var rid [8]byte
	rand.Read(rid[:])
	client := console{port: p, id: fmt.Sprintf("%x", rid)}
	if *provision {
		return client.provision(*path)
	}
	line, err := client.status()
	if err != nil {
		return err
	}
	_, err = fmt.Println(line)
	return err
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
