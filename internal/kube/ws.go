package kube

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
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/HADLakmal/clustoscope/internal/apierr"
)

// A minimal RFC 6455 WebSocket implementation, enough for the Kubernetes
// channel protocol used by port-forward. Kept in-tree so the tool builds
// with the standard library only.

const (
	opContinuation = 0x0
	opText         = 0x1
	opBinary       = 0x2
	opClose        = 0x8
	opPing         = 0x9
	opPong         = 0xA

	wsGUID       = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	maxFrameSize = 64 << 20
)

// WSConn is a WebSocket connection. Reads must come from one goroutine;
// writes are safe from many.
type WSConn struct {
	conn   net.Conn
	br     *bufio.Reader
	client bool // clients mask outgoing frames

	wmu       sync.Mutex
	sentClose bool
	closeOnce sync.Once

	Subprotocol string
}

func acceptKey(key string) string {
	h := sha1.Sum([]byte(key + wsGUID))
	return base64.StdEncoding.EncodeToString(h[:])
}

// DialWebSocket opens a WebSocket to rawURL (ws:// or wss://).
func DialWebSocket(ctx context.Context, rawURL string, header http.Header, tlsConf *tls.Config, protocols []string) (*WSConn, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	port := u.Port()
	if port == "" {
		port = "443"
		if u.Scheme == "ws" {
			port = "80"
		}
	}
	hostname := u.Hostname()

	d := net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}
	raw, err := d.DialContext(ctx, "tcp", net.JoinHostPort(hostname, port))
	if err != nil {
		return nil, err
	}
	conn := raw
	if u.Scheme == "wss" {
		cfg := &tls.Config{MinVersion: tls.VersionTLS12}
		if tlsConf != nil {
			cfg = tlsConf.Clone()
		}
		if cfg.ServerName == "" {
			cfg.ServerName = hostname
		}
		cfg.NextProtos = []string{"http/1.1"}
		tc := tls.Client(raw, cfg)
		if err := tc.HandshakeContext(ctx); err != nil {
			raw.Close()
			return nil, err
		}
		conn = tc
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}

	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		conn.Close()
		return nil, err
	}
	key := base64.StdEncoding.EncodeToString(nonce[:])

	var b strings.Builder
	fmt.Fprintf(&b, "GET %s HTTP/1.1\r\n", u.RequestURI())
	fmt.Fprintf(&b, "Host: %s\r\n", u.Host)
	b.WriteString("Upgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Version: 13\r\n")
	fmt.Fprintf(&b, "Sec-WebSocket-Key: %s\r\n", key)
	if len(protocols) > 0 {
		fmt.Fprintf(&b, "Sec-WebSocket-Protocol: %s\r\n", strings.Join(protocols, ", "))
	}
	for k, vs := range header {
		for _, v := range vs {
			fmt.Fprintf(&b, "%s: %s\r\n", k, v)
		}
	}
	b.WriteString("\r\n")
	if _, err := io.WriteString(conn, b.String()); err != nil {
		conn.Close()
		return nil, err
	}

	br := bufio.NewReaderSize(conn, 64<<10)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("websocket handshake: %w", err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		err := apierr.FromResponse(resp)
		resp.Body.Close()
		conn.Close()
		return nil, err
	}
	if !strings.EqualFold(resp.Header.Get("Upgrade"), "websocket") ||
		resp.Header.Get("Sec-WebSocket-Accept") != acceptKey(key) {
		conn.Close()
		return nil, errors.New("websocket handshake: bad upgrade response")
	}
	_ = conn.SetDeadline(time.Time{})
	return &WSConn{conn: conn, br: br, client: true, Subprotocol: resp.Header.Get("Sec-WebSocket-Protocol")}, nil
}

// newServerConn wraps an accepted, already-upgraded connection (tests).
func newServerConn(conn net.Conn, br *bufio.Reader) *WSConn {
	return &WSConn{conn: conn, br: br}
}

// WriteMessage sends one unfragmented message.
func (c *WSConn) WriteMessage(op byte, payload []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if c.sentClose {
		return net.ErrClosed
	}
	return c.writeFrameLocked(op, payload)
}

func (c *WSConn) writeFrameLocked(op byte, payload []byte) error {
	n := len(payload)
	buf := make([]byte, 0, 14+n)
	buf = append(buf, 0x80|op)
	var mask byte
	if c.client {
		mask = 0x80
	}
	switch {
	case n <= 125:
		buf = append(buf, mask|byte(n))
	case n <= 0xFFFF:
		buf = append(buf, mask|126, byte(n>>8), byte(n))
	default:
		buf = append(buf, mask|127)
		buf = binary.BigEndian.AppendUint64(buf, uint64(n))
	}
	if c.client {
		var key [4]byte
		if _, err := rand.Read(key[:]); err != nil {
			return err
		}
		buf = append(buf, key[:]...)
		start := len(buf)
		buf = append(buf, payload...)
		for i := 0; i < n; i++ {
			buf[start+i] ^= key[i&3]
		}
	} else {
		buf = append(buf, payload...)
	}
	_, err := c.conn.Write(buf)
	return err
}

func (c *WSConn) readFrame() (fin bool, op byte, payload []byte, err error) {
	var h [2]byte
	if _, err = io.ReadFull(c.br, h[:]); err != nil {
		return
	}
	fin = h[0]&0x80 != 0
	op = h[0] & 0x0F
	masked := h[1]&0x80 != 0
	n := uint64(h[1] & 0x7F)
	switch n {
	case 126:
		var e [2]byte
		if _, err = io.ReadFull(c.br, e[:]); err != nil {
			return
		}
		n = uint64(binary.BigEndian.Uint16(e[:]))
	case 127:
		var e [8]byte
		if _, err = io.ReadFull(c.br, e[:]); err != nil {
			return
		}
		n = binary.BigEndian.Uint64(e[:])
	}
	if n > maxFrameSize {
		err = fmt.Errorf("websocket frame too large (%d bytes)", n)
		return
	}
	var key [4]byte
	if masked {
		if _, err = io.ReadFull(c.br, key[:]); err != nil {
			return
		}
	}
	payload = make([]byte, n)
	if _, err = io.ReadFull(c.br, payload); err != nil {
		return
	}
	if masked {
		for i := range payload {
			payload[i] ^= key[i&3]
		}
	}
	return
}

// ReadMessage returns the next text or binary message. It answers pings and
// returns io.EOF when the peer closes.
func (c *WSConn) ReadMessage() (byte, []byte, error) {
	var msgOp byte
	var msg []byte
	inMsg := false
	for {
		fin, op, p, err := c.readFrame()
		if err != nil {
			return 0, nil, err
		}
		switch op {
		case opPing:
			if err := c.WriteMessage(opPong, p); err != nil {
				return 0, nil, err
			}
			continue
		case opPong:
			continue
		case opClose:
			c.wmu.Lock()
			if !c.sentClose {
				c.sentClose = true
				echo := p
				if len(echo) > 2 {
					echo = echo[:2]
				}
				_ = c.writeFrameLocked(opClose, echo)
			}
			c.wmu.Unlock()
			return 0, nil, io.EOF
		case opContinuation:
			if !inMsg {
				return 0, nil, errors.New("websocket: unexpected continuation frame")
			}
			msg = append(msg, p...)
		case opText, opBinary:
			msgOp, msg, inMsg = op, p, true
		default:
			return 0, nil, fmt.Errorf("websocket: unknown opcode %d", op)
		}
		if fin && inMsg {
			return msgOp, msg, nil
		}
	}
}

// Close sends a normal-closure frame and closes the connection.
func (c *WSConn) Close() error {
	var err error
	c.closeOnce.Do(func() {
		c.wmu.Lock()
		if !c.sentClose {
			c.sentClose = true
			_ = c.conn.SetWriteDeadline(time.Now().Add(time.Second))
			_ = c.writeFrameLocked(opClose, []byte{0x03, 0xE8}) // 1000
		}
		c.wmu.Unlock()
		err = c.conn.Close()
	})
	return err
}
