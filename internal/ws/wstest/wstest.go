// Package wstest is a scripted WebSocket server for tests. A test gets each
// accepted connection and writes exactly the frames it wants (fragmented,
// interleaved with pings, odd close codes, or nothing at all), then reads
// what the client sent back.
//
// It does its own handshake and framing rather than share ws's, so a bug
// in one isn't hidden by the same bug in the other.
package wstest

import (
	"bufio"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"time"
)

// Opcodes.
const (
	OpContinuation = 0x0
	OpText         = 0x1
	OpBinary       = 0x2
	OpClose        = 0x8
	OpPing         = 0x9
	OpPong         = 0xA
)

// Accept is the Sec-WebSocket-Accept value for a client key (RFC 6455 §4.2.2).
func Accept(key string) string {
	h := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	return base64.StdEncoding.EncodeToString(h[:])
}

// Server is an httptest server that upgrades every request and hands the
// connection to a handler, each on its own goroutine.
type Server struct {
	*httptest.Server
	URL string // ws:// (or wss://) form of Server.URL

	mu    sync.Mutex
	conns []*Conn
	wg    sync.WaitGroup
}

// NewServer starts a plain ws:// server.
func NewServer(h func(*Conn)) *Server { return start(h, false) }

// NewTLSServer starts a wss:// server; use Server.Client().Transport's
// TLS config (or Certificate) to trust it.
func NewTLSServer(h func(*Conn)) *Server { return start(h, true) }

func start(h func(*Conn), tls bool) *Server {
	s := &Server{}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := Upgrade(w, r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		s.conns = append(s.conns, c)
		s.wg.Add(1)
		s.mu.Unlock()
		go func() {
			defer s.wg.Done()
			h(c)
		}()
	})
	if tls {
		s.Server = httptest.NewTLSServer(handler)
		s.URL = "wss" + strings.TrimPrefix(s.Server.URL, "https")
	} else {
		s.Server = httptest.NewServer(handler)
		s.URL = "ws" + strings.TrimPrefix(s.Server.URL, "http")
	}
	return s
}

// Close closes every connection, waits for the handlers to return, then
// stops the server.
func (s *Server) Close() {
	s.mu.Lock()
	for _, c := range s.conns {
		c.Conn.Close()
	}
	s.mu.Unlock()
	s.wg.Wait()
	s.Server.Close()
}

// Conn is the server side of one connection.
type Conn struct {
	net.Conn
	Req *http.Request
	br  *bufio.Reader
	wmu sync.Mutex
}

// Upgrade checks a client's opening handshake and answers 101.
func Upgrade(w http.ResponseWriter, r *http.Request) (*Conn, error) {
	switch {
	case r.Method != http.MethodGet:
		return nil, errors.New("not a GET")
	case !strings.EqualFold(r.Header.Get("Upgrade"), "websocket"):
		return nil, errors.New("no Upgrade: websocket")
	case !strings.Contains(strings.ToLower(r.Header.Get("Connection")), "upgrade"):
		return nil, errors.New("no Connection: Upgrade")
	case r.Header.Get("Sec-WebSocket-Version") != "13":
		return nil, errors.New("not version 13")
	}
	key := r.Header.Get("Sec-WebSocket-Key")
	if b, err := base64.StdEncoding.DecodeString(key); err != nil || len(b) != 16 {
		return nil, errors.New("bad Sec-WebSocket-Key")
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		return nil, errors.New("can't hijack")
	}
	nc, rw, err := hj.Hijack()
	if err != nil {
		return nil, err
	}
	fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", Accept(key))
	if err := rw.Flush(); err != nil {
		nc.Close()
		return nil, err
	}
	return &Conn{Conn: nc, Req: r, br: rw.Reader}, nil
}

// Header builds a frame header: FIN bit, opcode, length (7, 16 or 64-bit,
// smallest that fits), unmasked. Tests that need a broken header write
// their own bytes with WriteRaw.
func Header(fin bool, op byte, n int) []byte {
	b0 := op
	if fin {
		b0 |= 0x80
	}
	switch {
	case n <= 125:
		return []byte{b0, byte(n)}
	case n <= 0xFFFF:
		return binary.BigEndian.AppendUint16([]byte{b0, 126}, uint16(n))
	default:
		return binary.BigEndian.AppendUint64([]byte{b0, 127}, uint64(n))
	}
}

// WriteRaw writes bytes as they are.
func (c *Conn) WriteRaw(b []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	_, err := c.Conn.Write(b)
	return err
}

// WriteFrame writes one unmasked frame.
func (c *Conn) WriteFrame(fin bool, op byte, payload []byte) error {
	return c.WriteRaw(append(Header(fin, op, len(payload)), payload...))
}

// WriteText writes one unfragmented text message.
func (c *Conn) WriteText(s string) error { return c.WriteFrame(true, OpText, []byte(s)) }

// Ping sends a ping.
func (c *Conn) Ping(payload string) error { return c.WriteFrame(true, OpPing, []byte(payload)) }

// SendClose sends a close frame. code < 0 sends one with no payload.
func (c *Conn) SendClose(code int, reason string) error {
	if code < 0 {
		return c.WriteFrame(true, OpClose, nil)
	}
	p := binary.BigEndian.AppendUint16(nil, uint16(code))
	return c.WriteFrame(true, OpClose, append(p, reason...))
}

// Frame is one frame the client sent, unmasked.
type Frame struct {
	Fin     bool
	Op      byte
	Payload []byte
}

// Code is a close frame's status code, or -1.
func (f Frame) Code() int {
	if f.Op != OpClose || len(f.Payload) < 2 {
		return -1
	}
	return int(binary.BigEndian.Uint16(f.Payload))
}

// ReadFrame reads one client frame, failing if it isn't masked (clients
// must mask every frame), its length isn't in the shortest form (RFC 6455
// §5.2), or it takes longer than timeout.
func (c *Conn) ReadFrame(timeout time.Duration) (Frame, error) {
	c.Conn.SetReadDeadline(time.Now().Add(timeout))
	defer c.Conn.SetReadDeadline(time.Time{})
	var h [2]byte
	if _, err := io.ReadFull(c.br, h[:]); err != nil {
		return Frame{}, err
	}
	if h[1]&0x80 == 0 {
		return Frame{}, errors.New("client frame isn't masked")
	}
	f := Frame{Fin: h[0]&0x80 != 0, Op: h[0] & 0x0F}
	n := uint64(h[1] & 0x7F)
	switch n {
	case 126:
		var b [2]byte
		if _, err := io.ReadFull(c.br, b[:]); err != nil {
			return Frame{}, err
		}
		n = uint64(binary.BigEndian.Uint16(b[:]))
		if n < 126 {
			return Frame{}, fmt.Errorf("16-bit length %d should have been 7-bit", n)
		}
	case 127:
		var b [8]byte
		if _, err := io.ReadFull(c.br, b[:]); err != nil {
			return Frame{}, err
		}
		n = binary.BigEndian.Uint64(b[:])
		if n <= 0xFFFF {
			return Frame{}, fmt.Errorf("64-bit length %d should have been shorter", n)
		}
	}
	if n > 16<<20 {
		return Frame{}, fmt.Errorf("client frame of %d bytes", n)
	}
	var mask [4]byte
	if _, err := io.ReadFull(c.br, mask[:]); err != nil {
		return Frame{}, err
	}
	f.Payload = make([]byte, n)
	if _, err := io.ReadFull(c.br, f.Payload); err != nil {
		return Frame{}, err
	}
	for i := range f.Payload {
		f.Payload[i] ^= mask[i&3]
	}
	return f, nil
}

// Drain waits until the client closes the TCP connection or timeout passes,
// and says which.
func (c *Conn) Drain(timeout time.Duration) bool {
	c.Conn.SetReadDeadline(time.Now().Add(timeout))
	_, err := io.Copy(io.Discard, c.br)
	return err == nil
}
