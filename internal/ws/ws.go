// Package ws is a small WebSocket client (RFC 6455) on the standard
// library, copied from duplexchat (castwright/duplexchat, MIT). It does only
// what a Castwright plugin needs: dial one server, read text
// messages, send the odd text message, answer pings and close. There are no
// extensions, no subprotocols, no binary messages and no server side.
//
// One goroutine reads; any goroutine may write or close.
package ws

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/textproto"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// Opcodes (RFC 6455 §5.2).
const (
	opContinuation = 0x0
	opText         = 0x1
	opBinary       = 0x2
	opClose        = 0x8
	opPing         = 0x9
	opPong         = 0xA
)

// Close codes (RFC 6455 §7.4.1) the client sends or reports.
const (
	CloseNormal        = 1000
	CloseGoingAway     = 1001
	CloseProtocol      = 1002
	CloseUnsupported   = 1003
	CloseNoStatus      = 1005 // reported only: the close frame had no code
	CloseInvalidData   = 1007
	CloseMessageTooBig = 1009
)

// DefaultMaxMessage caps one message, fragments included.
const DefaultMaxMessage = 1 << 20

const (
	acceptGUID       = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	handshakeTimeout = 20 * time.Second
	writeTimeout     = 10 * time.Second
	maxControl       = 125
)

var (
	// ErrClosed is a read or write on a connection that this side closed.
	ErrClosed = errors.New("ws: connection closed")
	// ErrProtocol is a frame the server shouldn't have sent.
	ErrProtocol = errors.New("ws: protocol error")
	// ErrMessageTooBig is a message over Options.MaxMessage.
	ErrMessageTooBig = errors.New("ws: message too big")
)

// CloseError is the server closing the connection. Code is CloseNoStatus
// when its close frame carried no code.
type CloseError struct {
	Code   int
	Reason string
}

func (e *CloseError) Error() string {
	if e.Reason == "" {
		return fmt.Sprintf("ws: closed by server (%d)", e.Code)
	}
	return fmt.Sprintf("ws: closed by server (%d %s)", e.Code, e.Reason)
}

// HandshakeError is a server that didn't agree to upgrade.
type HandshakeError struct {
	Status int    // HTTP status; 101 when the headers were wrong
	Reason string // what was wrong
}

func (e *HandshakeError) Error() string {
	return fmt.Sprintf("ws: handshake failed (HTTP %d): %s", e.Status, e.Reason)
}

// Options tunes Dial. The zero value is fine.
type Options struct {
	Header     http.Header // extra request headers, e.g. Authorization
	MaxMessage int         // 0 → DefaultMaxMessage
	TLSConfig  *tls.Config // nil → system roots; ServerName defaults to the URL's host

	// NetDial opens the TCP connection (TLS goes on top for wss). nil → a
	// net.Dialer with a 20 s timeout.
	NetDial func(ctx context.Context, network, addr string) (net.Conn, error)
}

// Conn is an open WebSocket connection.
type Conn struct {
	nc  net.Conn
	br  *bufio.Reader
	max int

	wmu       sync.Mutex // writes
	closeSent bool       // under wmu

	rerr error // sticky read error; touched only by the reading goroutine
}

// Dial connects to a ws:// or wss:// URL and does the opening handshake.
func Dial(ctx context.Context, rawURL string, opts *Options) (*Conn, error) {
	if opts == nil {
		opts = &Options{}
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("ws: bad url: %w", err)
	}
	var secure bool
	switch u.Scheme {
	case "ws":
	case "wss":
		secure = true
	default:
		return nil, fmt.Errorf("ws: url scheme must be ws or wss, not %q", u.Scheme)
	}
	if u.Host == "" {
		return nil, errors.New("ws: url has no host")
	}
	for k, vs := range opts.Header {
		for _, v := range append([]string{k}, vs...) {
			if strings.ContainsAny(v, "\r\n") {
				return nil, fmt.Errorf("ws: header %q has a line break", k)
			}
		}
	}
	addr := u.Host
	if u.Port() == "" {
		port := "80"
		if secure {
			port = "443"
		}
		addr = net.JoinHostPort(u.Hostname(), port)
	}

	ctx, cancel := context.WithTimeout(ctx, handshakeTimeout)
	defer cancel()

	dial := opts.NetDial
	if dial == nil {
		d := &net.Dialer{Timeout: handshakeTimeout}
		dial = d.DialContext
	}
	nc, err := dial(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	if secure {
		cfg := &tls.Config{}
		if opts.TLSConfig != nil {
			cfg = opts.TLSConfig.Clone()
		}
		if cfg.ServerName == "" {
			cfg.ServerName = u.Hostname()
		}
		tc := tls.Client(nc, cfg)
		if err := tc.HandshakeContext(ctx); err != nil {
			nc.Close()
			return nil, err
		}
		nc = tc
	}

	// The handshake obeys ctx; afterwards, Read takes its own. Only the
	// AfterFunc cuts the socket, so by the time a read fails ctx.Err() is
	// set; a socket deadline equal to ctx's could fire first and leak a
	// bare i/o timeout.
	stop := context.AfterFunc(ctx, func() { nc.SetDeadline(time.Unix(1, 0)) })
	c, err := handshake(nc, u, opts)
	if !stop() || err != nil {
		nc.Close()
		if cerr := ctx.Err(); cerr != nil {
			return nil, cerr
		}
		return nil, err
	}
	nc.SetDeadline(time.Time{})
	return c, nil
}

func handshake(nc net.Conn, u *url.URL, opts *Options) (*Conn, error) {
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, err
	}
	key := base64.StdEncoding.EncodeToString(nonce[:])

	uri := u.RequestURI()
	var b strings.Builder
	fmt.Fprintf(&b, "GET %s HTTP/1.1\r\nHost: %s\r\n", uri, u.Host)
	b.WriteString("Upgrade: websocket\r\nConnection: Upgrade\r\n")
	fmt.Fprintf(&b, "Sec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n", key)
	for k, vs := range opts.Header {
		for _, v := range vs {
			fmt.Fprintf(&b, "%s: %s\r\n", textproto.CanonicalMIMEHeaderKey(k), v)
		}
	}
	b.WriteString("\r\n")
	if _, err := io.WriteString(nc, b.String()); err != nil {
		return nil, err
	}

	br := bufio.NewReader(nc)
	req := &http.Request{Method: http.MethodGet, URL: u}
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		resp.Body.Close()
		return nil, &HandshakeError{Status: resp.StatusCode, Reason: "server didn't switch protocols"}
	}
	bad := func(why string) error { return &HandshakeError{Status: resp.StatusCode, Reason: why} }
	if !strings.EqualFold(resp.Header.Get("Upgrade"), "websocket") {
		return nil, bad("missing Upgrade: websocket")
	}
	if !hasToken(resp.Header.Values("Connection"), "upgrade") {
		return nil, bad("missing Connection: Upgrade")
	}
	if resp.Header.Get("Sec-WebSocket-Accept") != acceptFor(key) {
		return nil, bad("wrong Sec-WebSocket-Accept")
	}
	if resp.Header.Get("Sec-WebSocket-Extensions") != "" {
		return nil, bad("server chose an extension the client didn't offer")
	}
	if resp.Header.Get("Sec-WebSocket-Protocol") != "" {
		return nil, bad("server chose a subprotocol the client didn't offer")
	}

	maxMsg := opts.MaxMessage
	if maxMsg <= 0 {
		maxMsg = DefaultMaxMessage
	}
	return &Conn{nc: nc, br: br, max: maxMsg}, nil
}

func acceptFor(key string) string {
	h := sha1.Sum([]byte(key + acceptGUID))
	return base64.StdEncoding.EncodeToString(h[:])
}

func hasToken(values []string, token string) bool {
	for _, v := range values {
		for _, t := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(t), token) {
				return true
			}
		}
	}
	return false
}

// Read returns the next text message. Pings are answered on the way. When
// the server closes, Read echoes the close and returns a *CloseError.
//
// Cancelling ctx stops a blocked Read and returns ctx.Err(), but the
// connection is no use after that: close it.
func (c *Conn) Read(ctx context.Context) ([]byte, error) {
	if c.rerr != nil {
		return nil, c.rerr
	}
	stop := context.AfterFunc(ctx, func() { c.nc.SetReadDeadline(time.Unix(1, 0)) })
	msg, err := c.readMessage()
	if !stop() {
		// ctx fired; whatever the read saw, report the cancel.
		c.fail(ctx.Err())
		return nil, c.rerr
	}
	if err != nil {
		c.fail(err)
		return nil, c.rerr
	}
	return msg, nil
}

func (c *Conn) fail(err error) {
	if c.rerr != nil {
		return
	}
	var ce *CloseError
	switch {
	case errors.As(err, &ce):
	case errors.Is(err, ErrMessageTooBig):
		c.Close(CloseMessageTooBig, "message too big")
	case errors.Is(err, errInvalidUTF8):
		c.Close(CloseInvalidData, "invalid utf-8")
	case errors.Is(err, errBinary):
		c.Close(CloseUnsupported, "text only")
	case errors.Is(err, ErrProtocol):
		c.Close(CloseProtocol, "protocol error")
	default:
		c.closeNow()
		if c.isClosed() && errors.Is(err, net.ErrClosed) {
			err = ErrClosed
		}
	}
	c.rerr = err
}

var (
	errInvalidUTF8 = fmt.Errorf("%w: text message isn't valid utf-8", ErrProtocol)
	errBinary      = fmt.Errorf("%w: binary messages aren't supported", ErrProtocol)
)

func (c *Conn) readMessage() ([]byte, error) {
	var msg []byte
	inMessage := false
	for {
		f, err := readFrame(c.br, c.max)
		if err != nil {
			if errors.Is(err, net.ErrClosed) && c.isClosed() {
				return nil, ErrClosed
			}
			return nil, err
		}
		switch f.op {
		case opPing:
			if err := c.write(opPong, f.payload); err != nil {
				return nil, err
			}
		case opPong:
		case opClose:
			ce, err := parseClose(f.payload)
			if err != nil {
				return nil, err
			}
			echo := ce.Code
			if echo == CloseNoStatus {
				echo = CloseNormal
			}
			c.Close(echo, "")
			return nil, ce
		case opBinary:
			return nil, errBinary
		case opText:
			if inMessage {
				return nil, fmt.Errorf("%w: new message inside a fragmented one", ErrProtocol)
			}
			if f.fin {
				return checkText(f.payload)
			}
			msg, inMessage = f.payload, true
		case opContinuation:
			if !inMessage {
				return nil, fmt.Errorf("%w: continuation with no message", ErrProtocol)
			}
			if len(msg)+len(f.payload) > c.max {
				return nil, ErrMessageTooBig
			}
			msg = append(msg, f.payload...)
			if f.fin {
				return checkText(msg)
			}
		}
	}
}

func checkText(b []byte) ([]byte, error) {
	if !utf8.Valid(b) {
		return nil, errInvalidUTF8
	}
	return b, nil
}

func parseClose(p []byte) (*CloseError, error) {
	switch {
	case len(p) == 0:
		return &CloseError{Code: CloseNoStatus}, nil
	case len(p) == 1:
		return nil, fmt.Errorf("%w: one-byte close payload", ErrProtocol)
	}
	ce := &CloseError{Code: int(binary.BigEndian.Uint16(p)), Reason: string(p[2:])}
	if !utf8.ValidString(ce.Reason) {
		return nil, errInvalidUTF8
	}
	return ce, nil
}

type frame struct {
	fin     bool
	op      byte
	payload []byte
}

// readFrame reads one server frame. Server frames are never masked; any
// reserved bit or unknown opcode is a protocol error, and so is a control
// frame that is fragmented or over 125 bytes. A payload over max is
// ErrMessageTooBig, found before anything is allocated.
func readFrame(r *bufio.Reader, max int) (frame, error) {
	var h [2]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		return frame{}, err
	}
	f := frame{fin: h[0]&0x80 != 0, op: h[0] & 0x0F}
	if h[0]&0x70 != 0 {
		return frame{}, fmt.Errorf("%w: reserved bits set", ErrProtocol)
	}
	if h[1]&0x80 != 0 {
		return frame{}, fmt.Errorf("%w: server frame is masked", ErrProtocol)
	}
	control := f.op&0x8 != 0
	switch f.op {
	case opContinuation, opText, opBinary, opClose, opPing, opPong:
	default:
		return frame{}, fmt.Errorf("%w: unknown opcode %#x", ErrProtocol, f.op)
	}

	n := uint64(h[1] & 0x7F)
	switch n {
	case 126:
		var b [2]byte
		if _, err := io.ReadFull(r, b[:]); err != nil {
			return frame{}, unexpected(err)
		}
		n = uint64(binary.BigEndian.Uint16(b[:]))
	case 127:
		var b [8]byte
		if _, err := io.ReadFull(r, b[:]); err != nil {
			return frame{}, unexpected(err)
		}
		n = binary.BigEndian.Uint64(b[:])
		if n>>63 != 0 {
			return frame{}, fmt.Errorf("%w: length has the top bit set", ErrProtocol)
		}
	}
	if control {
		if !f.fin {
			return frame{}, fmt.Errorf("%w: fragmented control frame", ErrProtocol)
		}
		if n > maxControl {
			return frame{}, fmt.Errorf("%w: control frame over 125 bytes", ErrProtocol)
		}
	} else if n > uint64(max) {
		return frame{}, ErrMessageTooBig
	}
	f.payload = make([]byte, n)
	if _, err := io.ReadFull(r, f.payload); err != nil {
		return frame{}, unexpected(err)
	}
	return f, nil
}

func unexpected(err error) error {
	if err == io.EOF {
		return io.ErrUnexpectedEOF
	}
	return err
}

// WriteText sends one text message in a single frame.
func (c *Conn) WriteText(ctx context.Context, msg []byte) error {
	if !utf8.Valid(msg) {
		return errors.New("ws: text message isn't valid utf-8")
	}
	stop := context.AfterFunc(ctx, func() { c.nc.SetWriteDeadline(time.Unix(1, 0)) })
	err := c.write(opText, msg)
	if !stop() && ctx.Err() != nil {
		c.closeNow()
		return ctx.Err()
	}
	return err
}

// write sends one masked frame.
func (c *Conn) write(op byte, payload []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if c.closeSent {
		return ErrClosed
	}
	if op == opClose {
		c.closeSent = true
	}
	return c.writeLocked(op, payload)
}

func (c *Conn) writeLocked(op byte, payload []byte) error {
	buf := make([]byte, 0, 14+len(payload))
	buf = append(buf, 0x80|op)
	switch n := len(payload); {
	case n <= 125:
		buf = append(buf, 0x80|byte(n))
	case n <= 0xFFFF:
		buf = append(buf, 0x80|126)
		buf = binary.BigEndian.AppendUint16(buf, uint16(n))
	default:
		buf = append(buf, 0x80|127)
		buf = binary.BigEndian.AppendUint64(buf, uint64(n))
	}
	var mask [4]byte
	if _, err := rand.Read(mask[:]); err != nil {
		return err
	}
	buf = append(buf, mask[:]...)
	start := len(buf)
	buf = append(buf, payload...)
	for i := range payload {
		buf[start+i] ^= mask[i&3]
	}
	c.nc.SetWriteDeadline(time.Now().Add(writeTimeout))
	_, err := c.nc.Write(buf)
	return err
}

// Close sends a close frame with code and reason, then closes the
// connection without waiting for the server's reply (a reader blocked in
// Read gets ErrClosed). Safe to call more than once and from any goroutine.
func (c *Conn) Close(code int, reason string) error {
	if len(reason) > maxControl-2 {
		reason = reason[:maxControl-2]
		for !utf8.ValidString(reason) {
			reason = reason[:len(reason)-1]
		}
	}
	p := binary.BigEndian.AppendUint16(nil, uint16(code))
	p = append(p, reason...)
	err := c.write(opClose, p)
	c.closeNow()
	if errors.Is(err, ErrClosed) {
		return nil
	}
	return err
}

func (c *Conn) closeNow() {
	c.wmu.Lock()
	c.closeSent = true
	c.wmu.Unlock()
	c.nc.Close()
}

func (c *Conn) isClosed() bool {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	return c.closeSent
}
