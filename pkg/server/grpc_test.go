// Copyright 2025 Clastix Labs
// SPDX-License-Identifier: Apache-2.0

package server_test

import (
	"bytes"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// The signer's limits, written out here rather than taken from the package, so that a
// change to one of them shows in the tests.
const (
	maxConnections   = 64
	maxStreams       = 4
	handshakeTimeout = 5 * time.Second

	oneMiB = 1 << 20
	// readBeforeLimit is the most a test lets the signer read of a 1 MiB request or
	// header list: what gRPC and the kernel buffer before a limit applies, with room.
	readBeforeLimit = 256 << 10
)

// A request without the valid token is refused on its headers: the signer does not
// read the 1 MiB body that comes with it.
func TestRefusedBeforeTheBodyIsRead(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	c := f.client(t)
	body := bytes.Repeat([]byte("A"), oneMiB)

	for _, tc := range []struct{ name, token string }{{"no token", ""}, {"a wrong token", wrongToken}} {
		var err error

		read := f.readDuring(func() { _, err = call(t, c, tc.token, body) })

		if status.Code(err) != codes.Unauthenticated {
			t.Errorf("a 1 MiB request with %s: got %v, want Unauthenticated", tc.name, err)
		}

		if read >= readBeforeLimit {
			t.Errorf("a 1 MiB request with %s: the signer read %d bytes before refusing it, want under %d",
				tc.name, read, readBeforeLimit)
		}
	}
}

// A 1 MiB request with the valid token is refused as too large, without its body being
// read, and the signer still signs a CSR on the same connection.
func TestOversizeRequestIsRefused(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	c := f.client(t)

	var err error

	read := f.readDuring(func() { _, err = call(t, c, validToken, bytes.Repeat([]byte("A"), oneMiB)) })

	if status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("a 1 MiB request with the valid token: got %v, want ResourceExhausted", err)
	}

	if read >= readBeforeLimit {
		t.Fatalf("a 1 MiB request with the valid token: the signer read %d bytes, want under %d", read, readBeforeLimit)
	}

	if _, err := call(t, c, validToken, csr(t, "worker-1")); err != nil {
		t.Fatalf("a CSR after the refusal: %v", err)
	}
}

// The signer reads at most 8 KiB of a request's header list, which it reads before it
// checks the token. A client without a token that sends a 1 MiB header, split into
// HEADERS and CONTINUATION frames, has its connection closed after a few frames.
func TestOversizeHeaderListIsCut(t *testing.T) {
	t.Parallel()

	f := newFixture(t)

	conn, err := f.tlsDial(2 * time.Second)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = conn.Close() })

	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))

	var block bytes.Buffer

	enc := hpack.NewEncoder(&block)

	for _, h := range [][2]string{
		{":method", "POST"}, {":scheme", "https"}, {":path", "/securityapi.SecurityService/Certificate"},
		{":authority", "signer"}, {"content-type", "application/grpc"}, {"te", "trailers"},
		{"x-pad", strings.Repeat("a", oneMiB)},
	} {
		if err := enc.WriteField(hpack.HeaderField{Name: h[0], Value: h[1]}); err != nil {
			t.Fatal(err)
		}
	}

	sent := block.Len()
	if sent <= readBeforeLimit {
		t.Fatalf("the header block is %d bytes, not more than the %d the signer may read", sent, readBeforeLimit)
	}

	fr := http2.NewFramer(conn, conn)

	read := f.readDuring(func() {
		if _, err := conn.Write([]byte(http2.ClientPreface)); err != nil {
			t.Error(err)

			return
		}

		if err := fr.WriteSettings(); err != nil {
			t.Error(err)

			return
		}

		const frame = 16 << 10 // the default SETTINGS_MAX_FRAME_SIZE

		b := block.Bytes()
		for i := 0; i < len(b); i += frame {
			chunk, last := b[i:min(i+frame, len(b))], i+frame >= len(b)

			var err error
			if i == 0 {
				err = fr.WriteHeaders(http2.HeadersFrameParam{StreamID: 1, BlockFragment: chunk, EndHeaders: last})
			} else {
				err = fr.WriteContinuation(1, last, chunk)
			}

			if err != nil {
				return // the signer closed the connection
			}
		}
	})

	if read > readBeforeLimit {
		t.Errorf("the signer read %d bytes of a %d-byte header list from a client without a token, want at most %d",
			read, sent, readBeforeLimit)
	}

	// The signer closes the connection rather than leaving it open for more.
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))

	for {
		_, err := fr.ReadFrame()
		if err == nil {
			continue
		}

		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			t.Errorf("the connection that sent a %d-byte header list is still open", sent)
		}

		return
	}
}

// The signer tells each connection that it carries at most 4 requests at once.
func TestStreamsPerConnectionAreCapped(t *testing.T) {
	t.Parallel()

	f := newFixture(t)

	conn, err := f.tlsDial(2 * time.Second)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = conn.Close() })

	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))

	if _, err := conn.Write([]byte(http2.ClientPreface)); err != nil {
		t.Fatal(err)
	}

	fr := http2.NewFramer(conn, conn)
	if err := fr.WriteSettings(); err != nil {
		t.Fatal(err)
	}

	for {
		frame, err := fr.ReadFrame()
		if err != nil {
			t.Fatalf("no SETTINGS from the signer: %v", err)
		}

		s, ok := frame.(*http2.SettingsFrame)
		if !ok || s.IsAck() {
			continue
		}

		if v, ok := s.Value(http2.SettingMaxConcurrentStreams); !ok || v != maxStreams {
			t.Errorf("SETTINGS_MAX_CONCURRENT_STREAMS %d (sent: %v), want %d", v, ok, maxStreams)
		}

		return
	}
}

// The signer serves at most 64 connections at once. A connection that has not finished
// its handshake within 5 seconds is closed, so that 64 connections opened and left
// silent hold every place for seconds, and a request waiting behind them is then served.
func TestConnectionsAreCapped(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	held := make([]net.Conn, 0, maxConnections)

	t.Cleanup(func() {
		for _, c := range held {
			_ = c.Close()
		}
	})

	for range maxConnections {
		c, err := net.Dial("tcp", f.addr)
		if err != nil {
			t.Fatal(err)
		}

		held = append(held, c)
	}

	time.Sleep(200 * time.Millisecond)

	if conn, err := f.tlsDial(time.Second); err == nil {
		_ = conn.Close()

		t.Fatalf("connection %d was served while %d were open", maxConnections+1, maxConnections)
	}

	began := time.Now()

	if _, err := call(t, f.client(t), validToken, csr(t, "worker-1")); err != nil {
		t.Fatalf("a request behind %d silent connections: %v", maxConnections, err)
	}

	if waited := time.Since(began); waited > handshakeTimeout+3*time.Second {
		t.Errorf("a request behind %d silent connections waited %s, want about the handshake timeout (%s)",
			maxConnections, waited, handshakeTimeout)
	}

	_ = held[0].SetReadDeadline(time.Now().Add(time.Second))

	if _, err := held[0].Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Errorf("a silent connection after the handshake timeout: read %v, want it closed by the signer (EOF)", err)
	}
}
