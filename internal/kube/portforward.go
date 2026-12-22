package kube

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sort"
	"strings"
	"sync"
	"time"
)

// DialFunc opens a new stream to the target pod port. It is called once per
// local TCP connection.
type DialFunc func(ctx context.Context) (io.ReadWriteCloser, error)

// ForwardInfo describes an active port-forward.
type ForwardInfo struct {
	ID          string    `json:"id"`
	Project     string    `json:"project"`
	Location    string    `json:"location"`
	Cluster     string    `json:"cluster"`
	Endpoint    string    `json:"endpoint,omitempty"`
	Namespace   string    `json:"namespace"`
	Pod         string    `json:"pod"`
	RemotePort  int       `json:"remotePort"`
	LocalPort   int       `json:"localPort"`
	URL         string    `json:"url"`
	StartedAt   time.Time `json:"startedAt"`
	ActiveConns int       `json:"activeConns"`
	TotalConns  int       `json:"totalConns"`
	LastError   string    `json:"lastError,omitempty"`
	LastErrorAt time.Time `json:"lastErrorAt,omitempty"`
}

type forward struct {
	mu     sync.Mutex
	info   ForwardInfo
	ln     net.Listener
	ctx    context.Context
	cancel context.CancelFunc
	conns  map[net.Conn]struct{}
}

// ForwardManager owns all local listeners.
type ForwardManager struct {
	mu   sync.Mutex
	seq  int
	fwds map[string]*forward
}

func NewForwardManager() *ForwardManager {
	return &ForwardManager{fwds: map[string]*forward{}}
}

// Start listens on 127.0.0.1:info.LocalPort (0 picks a free port) and
// forwards each accepted connection through dial.
func (m *ForwardManager) Start(info ForwardInfo, dial DialFunc) (ForwardInfo, error) {
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", info.LocalPort))
	if err != nil {
		return ForwardInfo{}, fmt.Errorf("local port %d is not available: %w", info.LocalPort, err)
	}
	info.LocalPort = ln.Addr().(*net.TCPAddr).Port
	info.URL = fmt.Sprintf("http://localhost:%d", info.LocalPort)
	info.StartedAt = time.Now()

	m.mu.Lock()
	m.seq++
	info.ID = fmt.Sprintf("pf-%d", m.seq)
	ctx, cancel := context.WithCancel(context.Background())
	f := &forward{info: info, ln: ln, ctx: ctx, cancel: cancel, conns: map[net.Conn]struct{}{}}
	m.fwds[info.ID] = f
	m.mu.Unlock()

	go f.acceptLoop(dial)
	return f.snapshot(), nil
}

func (f *forward) snapshot() ForwardInfo {
	f.mu.Lock()
	defer f.mu.Unlock()
	info := f.info
	info.ActiveConns = len(f.conns)
	return info
}

func (f *forward) setErr(err error) {
	f.mu.Lock()
	f.info.LastError = err.Error()
	f.info.LastErrorAt = time.Now()
	f.mu.Unlock()
}

func (f *forward) acceptLoop(dial DialFunc) {
	for {
		c, err := f.ln.Accept()
		if err != nil {
			if f.ctx.Err() == nil && !errors.Is(err, net.ErrClosed) {
				f.setErr(err)
			}
			return
		}
		f.mu.Lock()
		f.conns[c] = struct{}{}
		f.info.TotalConns++
		f.mu.Unlock()
		go f.handle(c, dial)
	}
}

func (f *forward) handle(c net.Conn, dial DialFunc) {
	defer func() {
		c.Close()
		f.mu.Lock()
		delete(f.conns, c)
		f.mu.Unlock()
	}()

	dctx, cancel := context.WithTimeout(f.ctx, 30*time.Second)
	s, err := dial(dctx)
	cancel()
	if err != nil {
		f.setErr(err)
		return
	}
	defer s.Close()

	// Tear down both sides as soon as either direction ends.
	done := make(chan error, 2)
	go func() { _, err := io.Copy(s, c); done <- err }()
	go func() { _, err := io.Copy(c, s); done <- err }()
	select {
	case err = <-done:
	case <-f.ctx.Done():
	}
	if err != nil && !isClosedErr(err) {
		f.setErr(err)
	}
}

func isClosedErr(err error) bool {
	if errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) {
		return true
	}
	s := err.Error()
	return strings.Contains(s, "use of closed network connection") ||
		strings.Contains(s, "connection reset by peer") ||
		strings.Contains(s, "broken pipe")
}

// List returns all active forwards, oldest first.
func (m *ForwardManager) List() []ForwardInfo {
	m.mu.Lock()
	fs := make([]*forward, 0, len(m.fwds))
	for _, f := range m.fwds {
		fs = append(fs, f)
	}
	m.mu.Unlock()
	out := make([]ForwardInfo, 0, len(fs))
	for _, f := range fs {
		out = append(out, f.snapshot())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].StartedAt.Before(out[j].StartedAt) })
	return out
}

// Stop closes a forward and all of its connections.
func (m *ForwardManager) Stop(id string) error {
	m.mu.Lock()
	f, ok := m.fwds[id]
	delete(m.fwds, id)
	m.mu.Unlock()
	if !ok {
		return fmt.Errorf("port-forward %s not found", id)
	}
	f.cancel()
	f.ln.Close()
	f.mu.Lock()
	for c := range f.conns {
		c.Close()
	}
	f.mu.Unlock()
	return nil
}

// StopAll is called on shutdown.
func (m *ForwardManager) StopAll() {
	for _, f := range m.List() {
		_ = m.Stop(f.ID)
	}
}
