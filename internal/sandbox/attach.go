package sandbox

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
	"sync"
	"time"
)

// The API server multiplexes attach streams over a WebSocket using the
// Kubernetes channel protocol: each binary message starts with a channel byte
// (0 stdin, 1 stdout, 2 stderr, 3 error status, 255 close in v5). This is a
// minimal RFC 6455 client for that one use, so the worker needs no
// Kubernetes client library.
const (
	channelStdin  = 0
	channelStdout = 1
	channelError  = 3
	channelClose  = 255

	maxFrameBytes = 16 << 20
	wsGUID        = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
)

// ErrAttach is returned when the API server attach stream cannot be opened.
var ErrAttach = errors.New("sandbox attach unavailable")

var errStreamClosed = errors.New("attach stream closed")

type channelStream struct {
	conn net.Conn
	r    *bufio.Reader
	wmu  sync.Mutex
	v5   bool

	pending []byte
	err     error
	once    sync.Once
}

// Dial opens a pods/attach WebSocket and returns the container's stdin and stdout.
func Dial(ctx context.Context, u *url.URL, tc *tls.Config, token string) (io.ReadWriteCloser, error) {
	host := u.Host
	var conn net.Conn
	var err error
	d := &net.Dialer{}
	switch u.Scheme {
	case "https":
		if _, _, e := net.SplitHostPort(host); e != nil {
			host = net.JoinHostPort(host, "443")
		}
		conn, err = (&tls.Dialer{NetDialer: d, Config: tc}).DialContext(ctx, "tcp", host)
	case "http":
		conn, err = d.DialContext(ctx, "tcp", host)
	default:
		return nil, ErrAttach
	}
	if err != nil {
		return nil, fmt.Errorf("%w: attach dial failed", ErrAttach)
	}
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	var nonce [16]byte
	_, _ = rand.Read(nonce[:])
	key := base64.StdEncoding.EncodeToString(nonce[:])
	req := &http.Request{Method: http.MethodGet, URL: u, Host: u.Host, Header: http.Header{
		"Authorization":          {"Bearer " + token},
		"Connection":             {"Upgrade"},
		"Upgrade":                {"websocket"},
		"Sec-Websocket-Version":  {"13"},
		"Sec-Websocket-Key":      {key},
		"Sec-Websocket-Protocol": {"v5.channel.k8s.io, v4.channel.k8s.io"},
	}}
	if err = req.Write(conn); err != nil {
		conn.Close()
		return nil, fmt.Errorf("%w: attach handshake failed", ErrAttach)
	}
	r := bufio.NewReader(conn)
	res, err := http.ReadResponse(r, req)
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("%w: attach handshake failed", ErrAttach)
	}
	res.Body.Close()
	sum := sha1.Sum([]byte(key + wsGUID))
	protocol := res.Header.Get("Sec-Websocket-Protocol")
	if res.StatusCode != http.StatusSwitchingProtocols || res.Header.Get("Sec-Websocket-Accept") != base64.StdEncoding.EncodeToString(sum[:]) || (protocol != "v5.channel.k8s.io" && protocol != "v4.channel.k8s.io") {
		conn.Close()
		return nil, fmt.Errorf("%w: attach upgrade refused (HTTP %d)", ErrAttach, res.StatusCode)
	}
	_ = conn.SetDeadline(time.Time{})
	return &channelStream{conn: conn, r: r, v5: protocol == "v5.channel.k8s.io"}, nil
}

// Read returns the container's stdout. An error-channel status or a close
// message ends the stream.
func (s *channelStream) Read(p []byte) (int, error) {
	for len(s.pending) == 0 {
		if s.err != nil {
			return 0, s.err
		}
		msg, err := s.readMessage()
		if err != nil {
			s.err = err
			continue
		}
		if len(msg) == 0 {
			continue
		}
		switch msg[0] {
		case channelStdout:
			s.pending = msg[1:]
		case channelError:
			if len(msg) > 1 {
				s.err = fmt.Errorf("%w: %s", errStreamClosed, truncate(string(msg[1:]), 256))
			}
		case channelClose:
			s.err = io.EOF
		}
	}
	n := copy(p, s.pending)
	s.pending = s.pending[n:]
	return n, nil
}

// Write sends p to the container's stdin as one message.
func (s *channelStream) Write(p []byte) (int, error) {
	msg := make([]byte, 1+len(p))
	msg[0] = channelStdin
	copy(msg[1:], p)
	if err := s.writeFrame(0x2, msg); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (s *channelStream) Close() error {
	s.once.Do(func() {
		// Best-effort close frames must not stall shutdown on a dead peer.
		_ = s.conn.SetWriteDeadline(time.Now().Add(time.Second))
		if s.v5 {
			_ = s.writeFrame(0x2, []byte{channelClose, channelStdin})
		}
		_ = s.writeFrame(0x8, []byte{0x03, 0xe8})
	})
	return s.conn.Close()
}

func (s *channelStream) readMessage() ([]byte, error) {
	var msg []byte
	for {
		fin, opcode, payload, err := s.readFrame()
		if err != nil {
			return nil, err
		}
		switch opcode {
		case 0x8:
			return nil, io.EOF
		case 0x9:
			if err = s.writeFrame(0xA, payload); err != nil {
				return nil, err
			}
			continue
		case 0xA:
			continue
		case 0x0, 0x1, 0x2:
		default:
			return nil, errStreamClosed
		}
		if len(msg)+len(payload) > maxFrameBytes {
			return nil, errStreamClosed
		}
		msg = append(msg, payload...)
		if fin {
			return msg, nil
		}
	}
}

func (s *channelStream) readFrame() (bool, byte, []byte, error) {
	var h [2]byte
	if _, err := io.ReadFull(s.r, h[:]); err != nil {
		return false, 0, nil, err
	}
	fin, opcode, masked := h[0]&0x80 != 0, h[0]&0x0f, h[1]&0x80 != 0
	n := uint64(h[1] & 0x7f)
	switch n {
	case 126:
		var b [2]byte
		if _, err := io.ReadFull(s.r, b[:]); err != nil {
			return false, 0, nil, err
		}
		n = uint64(binary.BigEndian.Uint16(b[:]))
	case 127:
		var b [8]byte
		if _, err := io.ReadFull(s.r, b[:]); err != nil {
			return false, 0, nil, err
		}
		n = binary.BigEndian.Uint64(b[:])
	}
	if n > maxFrameBytes {
		return false, 0, nil, errStreamClosed
	}
	var mask [4]byte
	if masked {
		if _, err := io.ReadFull(s.r, mask[:]); err != nil {
			return false, 0, nil, err
		}
	}
	payload := make([]byte, n)
	if _, err := io.ReadFull(s.r, payload); err != nil {
		return false, 0, nil, err
	}
	if masked {
		for i := range payload {
			payload[i] ^= mask[i%4]
		}
	}
	return fin, opcode, payload, nil
}

// writeFrame sends one masked frame, as RFC 6455 requires of clients.
func (s *channelStream) writeFrame(opcode byte, payload []byte) error {
	s.wmu.Lock()
	defer s.wmu.Unlock()
	frame := []byte{0x80 | opcode}
	switch n := len(payload); {
	case n < 126:
		frame = append(frame, 0x80|byte(n))
	case n <= 0xffff:
		frame = append(frame, 0x80|126, byte(n>>8), byte(n))
	default:
		frame = append(frame, 0x80|127)
		frame = binary.BigEndian.AppendUint64(frame, uint64(n))
	}
	var mask [4]byte
	_, _ = rand.Read(mask[:])
	frame = append(frame, mask[:]...)
	start := len(frame)
	frame = append(frame, payload...)
	for i := range payload {
		frame[start+i] ^= mask[i%4]
	}
	_, err := s.conn.Write(frame)
	return err
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// Channel bytes in the Kubernetes attach protocol.
const (
	ChanStdin  = channelStdin
	ChanStdout = channelStdout
	ChanClose  = channelClose
	// WebSocketGUID is the RFC 6455 handshake GUID.
	WebSocketGUID = wsGUID
)

// Peer is the API-server side of an attach stream, used by tests that hijack
// the upgrade and bridge stdout back to the client.
type Peer struct{ s *channelStream }

// NewPeer wraps an upgraded connection as the server side of an attach stream.
func NewPeer(conn net.Conn, r *bufio.Reader) *Peer {
	return &Peer{s: &channelStream{conn: conn, r: r, v5: true}}
}

// ReadMessage returns the next complete WebSocket message.
func (p *Peer) ReadMessage() ([]byte, error) { return p.s.readMessage() }

// WriteBinary sends one binary frame.
func (p *Peer) WriteBinary(payload []byte) error { return p.s.writeFrame(0x2, payload) }
