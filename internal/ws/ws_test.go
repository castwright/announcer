package ws

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/castwright/announcer/internal/ws/wstest"
)

const wait = 2 * time.Second

// serve starts a wstest server whose handler sends what the test needs; the
// handler's *Conn comes back on the channel so the test can read replies.
func serve(t *testing.T, h func(*wstest.Conn)) (*wstest.Server, <-chan *wstest.Conn) {
	t.Helper()
	got := make(chan *wstest.Conn, 1)
	s := wstest.NewServer(func(c *wstest.Conn) {
		got <- c
		if h != nil {
			h(c)
		}
	})
	t.Cleanup(s.Close)
	return s, got
}

func dial(t *testing.T, url string, opts *Options) *Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	c, err := Dial(ctx, url, opts)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(func() { c.Close(CloseNormal, "") })
	return c
}

func read(t *testing.T, c *Conn) ([]byte, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	return c.Read(ctx)
}

func next(t *testing.T, ch <-chan *wstest.Conn) *wstest.Conn {
	t.Helper()
	select {
	case c := <-ch:
		return c
	case <-time.After(wait):
		t.Fatal("server never got a connection")
		return nil
	}
}

func TestAcceptMatchesRFCExample(t *testing.T) {
	// RFC 6455 §1.3.
	if got, want := acceptFor("dGhlIHNhbXBsZSBub25jZQ=="), "s3pPLMBiTxaQ9kYGzzhZRbK+xOo="; got != want {
		t.Fatalf("acceptFor = %q, want %q", got, want)
	}
	if got := wstest.Accept("dGhlIHNhbXBsZSBub25jZQ=="); got != "s3pPLMBiTxaQ9kYGzzhZRbK+xOo=" {
		t.Fatalf("wstest.Accept = %q", got)
	}
}

func TestDialSendsTheRightRequest(t *testing.T) {
	s, conns := serve(t, func(c *wstest.Conn) { c.WriteText("hello") })
	c := dial(t, s.URL+"/ws?keepalive_timeout_seconds=30", &Options{
		Header: http.Header{"Authorization": {"Bearer abc"}},
	})
	msg, err := read(t, c)
	if err != nil || string(msg) != "hello" {
		t.Fatalf("Read = %q, %v", msg, err)
	}
	r := next(t, conns).Req
	if r.URL.RequestURI() != "/ws?keepalive_timeout_seconds=30" {
		t.Errorf("path = %q", r.URL.RequestURI())
	}
	if r.Host != strings.TrimPrefix(s.URL, "ws://") {
		t.Errorf("Host = %q", r.Host)
	}
	if r.Header.Get("Authorization") != "Bearer abc" {
		t.Errorf("Authorization = %q", r.Header.Get("Authorization"))
	}
	if r.Header.Get("Sec-WebSocket-Version") != "13" {
		t.Errorf("version = %q", r.Header.Get("Sec-WebSocket-Version"))
	}
}

func TestKeysAreRandom(t *testing.T) {
	keys := make(chan string, 2)
	s := wstest.NewServer(func(c *wstest.Conn) { keys <- c.Req.Header.Get("Sec-WebSocket-Key") })
	defer s.Close()
	dial(t, s.URL, nil)
	dial(t, s.URL, nil)
	if a, b := <-keys, <-keys; a == b {
		t.Fatalf("same key twice: %q", a)
	}
}

func TestLengthEdges(t *testing.T) {
	for _, n := range []int{0, 1, 125, 126, 127, 65535, 65536, 200000} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			want := bytes.Repeat([]byte("x"), n)
			s, _ := serve(t, func(c *wstest.Conn) { c.WriteFrame(true, wstest.OpText, want) })
			c := dial(t, s.URL, nil)
			got, err := read(t, c)
			if err != nil || !bytes.Equal(got, want) {
				t.Fatalf("Read: %d bytes, %v; want %d", len(got), err, n)
			}
		})
	}
}

func TestFragmentedTextWithPingInTheMiddle(t *testing.T) {
	s, conns := serve(t, func(c *wstest.Conn) {
		c.WriteFrame(false, wstest.OpText, []byte("ab"))
		c.Ping("p1")
		c.WriteFrame(false, wstest.OpContinuation, []byte("cd"))
		c.WriteFrame(false, wstest.OpContinuation, nil)
		c.WriteFrame(true, wstest.OpContinuation, []byte("éf"))
		c.WriteText("next")
	})
	c := dial(t, s.URL, nil)
	if msg, err := read(t, c); err != nil || string(msg) != "abcdéf" {
		t.Fatalf("Read = %q, %v", msg, err)
	}
	if msg, err := read(t, c); err != nil || string(msg) != "next" {
		t.Fatalf("second Read = %q, %v", msg, err)
	}
	f, err := next(t, conns).ReadFrame(wait)
	if err != nil || f.Op != wstest.OpPong || string(f.Payload) != "p1" || !f.Fin {
		t.Fatalf("pong = %+v, %v", f, err)
	}
}

func TestPingIsAnsweredWithTheSamePayload(t *testing.T) {
	big := strings.Repeat("z", 125)
	s, conns := serve(t, func(c *wstest.Conn) {
		c.Ping("")
		c.Ping(big)
		c.WriteFrame(true, wstest.OpPong, []byte("unasked")) // ignored
		c.WriteText("done")
	})
	c := dial(t, s.URL, nil)
	if msg, err := read(t, c); err != nil || string(msg) != "done" {
		t.Fatalf("Read = %q, %v", msg, err)
	}
	sc := next(t, conns)
	for _, want := range []string{"", big} {
		f, err := sc.ReadFrame(wait)
		if err != nil || f.Op != wstest.OpPong || string(f.Payload) != want {
			t.Fatalf("pong = %+v, %v; want payload %q", f, err, want)
		}
	}
}

func TestServerCloseIsEchoed(t *testing.T) {
	cases := []struct {
		name       string
		code       int
		reason     string
		wantCode   int
		echoedCode int
	}{
		{"code and reason", 4003, "connection unused", 4003, 4003},
		{"normal", CloseNormal, "", CloseNormal, CloseNormal},
		{"no code", -1, "", CloseNoStatus, CloseNormal},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, conns := serve(t, func(c *wstest.Conn) { c.SendClose(tc.code, tc.reason) })
			c := dial(t, s.URL, nil)
			_, err := read(t, c)
			var ce *CloseError
			if !errors.As(err, &ce) || ce.Code != tc.wantCode || ce.Reason != tc.reason {
				t.Fatalf("Read err = %v, want code %d reason %q", err, tc.wantCode, tc.reason)
			}
			if _, again := read(t, c); again != err {
				t.Errorf("second Read = %v, want the same error", again)
			}
			sc := next(t, conns)
			f, ferr := sc.ReadFrame(wait)
			if ferr != nil || f.Code() != tc.echoedCode {
				t.Fatalf("echo = %+v (code %d), %v; want code %d", f, f.Code(), ferr, tc.echoedCode)
			}
			if !sc.Drain(wait) {
				t.Error("client didn't close the TCP connection after echoing")
			}
		})
	}
}

func TestBadFramesAreRefused(t *testing.T) {
	long := bytes.Repeat([]byte("p"), 126)
	cases := []struct {
		name     string
		send     func(*wstest.Conn)
		wantErr  error
		wantCode int
	}{
		{"masked", func(c *wstest.Conn) { c.WriteRaw([]byte{0x81, 0x80 | 2, 1, 2, 3, 4, 'h' ^ 1, 'i' ^ 2}) }, ErrProtocol, CloseProtocol},
		{"reserved bit", func(c *wstest.Conn) { c.WriteRaw([]byte{0x81 | 0x40, 0}) }, ErrProtocol, CloseProtocol},
		{"unknown opcode", func(c *wstest.Conn) { c.WriteRaw([]byte{0x83, 0}) }, ErrProtocol, CloseProtocol},
		{"unknown control opcode", func(c *wstest.Conn) { c.WriteRaw([]byte{0x8B, 0}) }, ErrProtocol, CloseProtocol},
		{"fragmented ping", func(c *wstest.Conn) { c.WriteFrame(false, wstest.OpPing, nil) }, ErrProtocol, CloseProtocol},
		{"ping over 125", func(c *wstest.Conn) { c.WriteFrame(true, wstest.OpPing, long) }, ErrProtocol, CloseProtocol},
		{"close over 125", func(c *wstest.Conn) { c.WriteFrame(true, wstest.OpClose, long) }, ErrProtocol, CloseProtocol},
		{"one-byte close", func(c *wstest.Conn) { c.WriteFrame(true, wstest.OpClose, []byte{3}) }, ErrProtocol, CloseProtocol},
		{"stray continuation", func(c *wstest.Conn) { c.WriteFrame(true, wstest.OpContinuation, []byte("x")) }, ErrProtocol, CloseProtocol},
		{"text inside a fragment", func(c *wstest.Conn) {
			c.WriteFrame(false, wstest.OpText, []byte("a"))
			c.WriteFrame(true, wstest.OpText, []byte("b"))
		}, ErrProtocol, CloseProtocol},
		{"64-bit length top bit", func(c *wstest.Conn) {
			c.WriteRaw([]byte{0x81, 127, 0x80, 0, 0, 0, 0, 0, 0, 1})
		}, ErrProtocol, CloseProtocol},
		{"binary", func(c *wstest.Conn) { c.WriteFrame(true, wstest.OpBinary, []byte{0xFF}) }, errBinary, CloseUnsupported},
		{"invalid utf-8", func(c *wstest.Conn) { c.WriteFrame(true, wstest.OpText, []byte{0xC3, 0x28}) }, errInvalidUTF8, CloseInvalidData},
		{"invalid utf-8 split across fragments", func(c *wstest.Conn) {
			c.WriteFrame(false, wstest.OpText, []byte{0xE2, 0x82})
			c.WriteFrame(true, wstest.OpContinuation, []byte{0x28})
		}, errInvalidUTF8, CloseInvalidData},
		{"close reason not utf-8", func(c *wstest.Conn) {
			c.WriteFrame(true, wstest.OpClose, []byte{0x03, 0xE8, 0xFF})
		}, errInvalidUTF8, CloseInvalidData},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, conns := serve(t, tc.send)
			c := dial(t, s.URL, nil)
			if _, err := read(t, c); !errors.Is(err, tc.wantErr) {
				t.Fatalf("Read err = %v, want %v", err, tc.wantErr)
			}
			f, err := next(t, conns).ReadFrame(wait)
			if err != nil || f.Code() != tc.wantCode {
				t.Fatalf("client sent %+v (code %d), %v; want close %d", f, f.Code(), err, tc.wantCode)
			}
		})
	}
}

func TestOversizedMessagesAreRefused(t *testing.T) {
	cases := map[string]func(*wstest.Conn){
		"one frame": func(c *wstest.Conn) { c.WriteFrame(true, wstest.OpText, bytes.Repeat([]byte("x"), 101)) },
		"fragments": func(c *wstest.Conn) {
			c.WriteFrame(false, wstest.OpText, bytes.Repeat([]byte("x"), 60))
			c.WriteFrame(true, wstest.OpContinuation, bytes.Repeat([]byte("x"), 60))
		},
		// A length that would need 1 EiB must fail before allocating.
		"huge length": func(c *wstest.Conn) { c.WriteRaw([]byte{0x81, 127, 0x10, 0, 0, 0, 0, 0, 0, 0}) },
	}
	for name, send := range cases {
		t.Run(name, func(t *testing.T) {
			s, conns := serve(t, send)
			c := dial(t, s.URL, &Options{MaxMessage: 100})
			if _, err := read(t, c); !errors.Is(err, ErrMessageTooBig) {
				t.Fatalf("Read err = %v, want ErrMessageTooBig", err)
			}
			f, err := next(t, conns).ReadFrame(wait)
			if err != nil || f.Code() != CloseMessageTooBig {
				t.Fatalf("client sent %+v, %v; want close 1009", f, err)
			}
		})
	}
	t.Run("exactly the limit", func(t *testing.T) {
		s, _ := serve(t, func(c *wstest.Conn) { c.WriteFrame(true, wstest.OpText, bytes.Repeat([]byte("x"), 100)) })
		c := dial(t, s.URL, &Options{MaxMessage: 100})
		if msg, err := read(t, c); err != nil || len(msg) != 100 {
			t.Fatalf("Read = %d bytes, %v", len(msg), err)
		}
	})
}

func TestReadStopsWhenCtxIsCancelled(t *testing.T) {
	s, conns := serve(t, nil) // never sends anything
	c := dial(t, s.URL, nil)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	got := make(chan error, 1)
	go func() { _, err := c.Read(ctx); got <- err }()
	select {
	case err := <-got:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Read err = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		c.Close(CloseNormal, "") // unblock the goroutine
		t.Fatal("Read didn't notice the cancel")
	}
	if _, err := read(t, c); !errors.Is(err, context.Canceled) {
		t.Fatalf("Read after cancel = %v, want the same error", err)
	}
	if !next(t, conns).Drain(wait) {
		t.Error("connection left open after a cancelled read")
	}
}

func TestReadTimesOutWhenTheServerStalls(t *testing.T) {
	s, _ := serve(t, func(c *wstest.Conn) {
		c.WriteRaw([]byte{0x81, 5, 'h', 'e'}) // half a frame, then nothing
	})
	c := dial(t, s.URL, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := c.Read(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Read err = %v, want DeadlineExceeded", err)
	}
}

func TestClientWritesAreMasked(t *testing.T) {
	s, conns := serve(t, nil)
	c := dial(t, s.URL, nil)
	sc := next(t, conns)
	for _, n := range []int{0, 2, 125, 126, 65535, 65536, 70000} {
		want := bytes.Repeat([]byte("q"), n)
		if err := c.WriteText(context.Background(), want); err != nil {
			t.Fatalf("WriteText(%d): %v", n, err)
		}
		f, err := sc.ReadFrame(wait) // fails on an unmasked frame
		if err != nil || f.Op != wstest.OpText || !f.Fin || !bytes.Equal(f.Payload, want) {
			t.Fatalf("server got %d bytes op %d, %v; want %d", len(f.Payload), f.Op, err, n)
		}
	}
	if err := c.WriteText(context.Background(), []byte{0xFF}); err == nil {
		t.Error("WriteText sent invalid utf-8")
	}
}

func TestCloseFromClient(t *testing.T) {
	s, conns := serve(t, nil)
	c := dial(t, s.URL, nil)
	sc := next(t, conns)

	readErr := make(chan error, 1)
	go func() {
		_, err := c.Read(context.Background())
		readErr <- err
	}()
	time.Sleep(20 * time.Millisecond)
	if err := c.Close(CloseGoingAway, "done"); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := c.Close(CloseNormal, ""); err != nil {
		t.Errorf("second Close: %v", err)
	}
	select {
	case err := <-readErr:
		if !errors.Is(err, ErrClosed) {
			t.Errorf("blocked Read = %v, want ErrClosed", err)
		}
	case <-time.After(wait):
		t.Fatal("Read didn't return after Close")
	}
	f, err := sc.ReadFrame(wait)
	if err != nil || f.Code() != CloseGoingAway || string(f.Payload[2:]) != "done" {
		t.Fatalf("server got %+v, %v", f, err)
	}
	if err := c.WriteText(context.Background(), []byte("late")); !errors.Is(err, ErrClosed) {
		t.Errorf("WriteText after Close = %v", err)
	}
}

func TestCloseTrimsLongReasons(t *testing.T) {
	s, conns := serve(t, nil)
	c := dial(t, s.URL, nil)
	c.Close(CloseNormal, strings.Repeat("é", 100)) // 200 bytes
	f, err := next(t, conns).ReadFrame(wait)
	if err != nil || len(f.Payload) > 125 || !strings.HasPrefix("xx"+strings.Repeat("é", 100), "xx"+string(f.Payload[2:])) {
		t.Fatalf("close frame %d bytes %q, %v", len(f.Payload), f.Payload, err)
	}
}

func TestWSS(t *testing.T) {
	s := wstest.NewTLSServer(func(c *wstest.Conn) { c.WriteText("secure") })
	defer s.Close()
	roots := x509.NewCertPool()
	roots.AddCert(s.Certificate())
	c := dial(t, s.URL, &Options{TLSConfig: &tls.Config{RootCAs: roots}})
	if msg, err := read(t, c); err != nil || string(msg) != "secure" {
		t.Fatalf("Read = %q, %v", msg, err)
	}
	// Without trusting the test certificate, the dial fails.
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	if _, err := Dial(ctx, s.URL, nil); err == nil {
		t.Fatal("dialled an untrusted server")
	}
}

// rawServer answers one connection's handshake with whatever respond says.
func rawServer(t *testing.T, respond func(key string) string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		nc, err := ln.Accept()
		if err != nil {
			return
		}
		defer nc.Close()
		req, err := http.ReadRequest(bufio.NewReader(nc))
		if err != nil {
			return
		}
		if resp := respond(req.Header.Get("Sec-WebSocket-Key")); resp != "" {
			nc.Write([]byte(resp))
		}
		nc.SetReadDeadline(time.Now().Add(wait))
		nc.Read(make([]byte, 1))
	}()
	return "ws://" + ln.Addr().String() + "/"
}

func TestHandshakeFailures(t *testing.T) {
	ok := func(key string, extra string) string {
		return "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " +
			wstest.Accept(key) + "\r\n" + extra + "\r\n"
	}
	cases := []struct {
		name    string
		respond func(key string) string
		status  int
	}{
		{"not 101", func(string) string { return "HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n" }, 200},
		{"404", func(string) string { return "HTTP/1.1 404 Not Found\r\nContent-Length: 0\r\n\r\n" }, 404},
		{"wrong accept", func(string) string {
			return "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: s3pPLMBiTxaQ9kYGzzhZRbK+xOo=\r\n\r\n"
		}, 101},
		{"no accept", func(string) string {
			return "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n"
		}, 101},
		{"no upgrade", func(key string) string {
			return "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + wstest.Accept(key) + "\r\n\r\n"
		}, 101},
		{"no connection", func(key string) string {
			return "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nSec-WebSocket-Accept: " + wstest.Accept(key) + "\r\n\r\n"
		}, 101},
		{"unasked extension", func(key string) string { return ok(key, "Sec-WebSocket-Extensions: permessage-deflate\r\n") }, 101},
		{"unasked subprotocol", func(key string) string { return ok(key, "Sec-WebSocket-Protocol: chat\r\n") }, 101},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			url := rawServer(t, tc.respond)
			ctx, cancel := context.WithTimeout(context.Background(), wait)
			defer cancel()
			_, err := Dial(ctx, url, nil)
			var he *HandshakeError
			if !errors.As(err, &he) || he.Status != tc.status {
				t.Fatalf("Dial err = %v, want HandshakeError status %d", err, tc.status)
			}
		})
	}

	t.Run("accepts Connection token lists in any case", func(t *testing.T) {
		url := rawServer(t, func(key string) string {
			return "HTTP/1.1 101 Switching Protocols\r\nUpgrade: WebSocket\r\nConnection: keep-alive, UPGRADE\r\nSec-WebSocket-Accept: " + wstest.Accept(key) + "\r\n\r\n"
		})
		dial(t, url, nil)
	})

	t.Run("server never answers", func(t *testing.T) {
		url := rawServer(t, func(string) string { return "" })
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		if _, err := Dial(ctx, url, nil); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Dial err = %v, want DeadlineExceeded", err)
		}
	})

	t.Run("bad urls and headers", func(t *testing.T) {
		for _, u := range []string{"http://example.com/", "ws:///nohost", "::"} {
			if _, err := Dial(context.Background(), u, nil); err == nil {
				t.Errorf("Dial(%q) worked", u)
			}
		}
		_, err := Dial(context.Background(), "ws://127.0.0.1:1/", &Options{Header: http.Header{"X": {"a\r\nInjected: yes"}}})
		if err == nil || !strings.Contains(err.Error(), "line break") {
			t.Errorf("header with CRLF: %v", err)
		}
	})
}

func TestNetDialSeamAndDefaultPorts(t *testing.T) {
	var got []string
	opts := &Options{NetDial: func(ctx context.Context, network, addr string) (net.Conn, error) {
		got = append(got, addr)
		return nil, errors.New("no network in tests")
	}}
	Dial(context.Background(), "ws://example.test/x", opts)
	Dial(context.Background(), "wss://example.test/x", opts)
	Dial(context.Background(), "wss://example.test:8443/x", opts)
	want := []string{"example.test:80", "example.test:443", "example.test:8443"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("dialled %v, want %v", got, want)
	}
}

// FuzzReadFrame throws arbitrary bytes at the frame parser: it must never
// panic, never return more than the cap, and never accept a frame the
// rules forbid.
func FuzzReadFrame(f *testing.F) {
	for _, seed := range [][]byte{
		{0x81, 0x02, 'h', 'i'},
		append(wstest.Header(true, wstest.OpText, 126), bytes.Repeat([]byte("a"), 126)...),
		{0x81, 127, 0, 0, 0, 0, 0, 1, 0, 0},
		{0x89, 0x00},
		{0x88, 0x02, 0x03, 0xE8},
		{0x01, 0x01, 'a', 0x80, 0x01, 'b'},
		{0x81, 0x85, 1, 2, 3, 4, 0, 0, 0, 0, 0},
		{0xF1, 0x00},
	} {
		f.Add(seed)
	}
	const max = 4096
	f.Fuzz(func(t *testing.T, data []byte) {
		br := bufio.NewReader(bytes.NewReader(data))
		for {
			fr, err := readFrame(br, max)
			if err != nil {
				return
			}
			if fr.op&0x8 != 0 && (len(fr.payload) > 125 || !fr.fin) {
				t.Fatalf("accepted bad control frame %+v", fr)
			}
			if len(fr.payload) > max {
				t.Fatalf("payload %d over cap", len(fr.payload))
			}
			switch fr.op {
			case opContinuation, opText, opBinary, opClose, opPing, opPong:
			default:
				t.Fatalf("accepted opcode %#x", fr.op)
			}
		}
	})
}
