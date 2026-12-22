// Package k3s connects to k3s clusters that run on a Compute Engine VM and
// whose API port is not reachable from outside.
//
// One "gcloud compute ssh" session per VM carries both the tunnel to the API
// server and a small helper loop that hands out short-lived tokens for the
// read-only account in k3s/readonly-account.yaml.
package k3s

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/HADLakmal/clustoscope/internal/kube"
)

// VM is a Compute Engine VM that runs k3s.
type VM struct {
	Project, Zone, Name string
}

var (
	projectRe = regexp.MustCompile(`^([a-z0-9.-]+:)?[a-z][a-z0-9-]*$`)
	nameRe    = regexp.MustCompile(`^[a-z]([a-z0-9-]*[a-z0-9])?$`)
)

// ParseVMs reads "project/zone/vm" entries. The names go on gcloud's command
// line, so anything that could be taken for a flag is refused.
func ParseVMs(entries []string) ([]VM, error) {
	var out []VM
	for _, e := range entries {
		p := strings.Split(e, "/")
		if len(p) != 3 || !projectRe.MatchString(p[0]) || !nameRe.MatchString(p[1]) || !nameRe.MatchString(p[2]) {
			return nil, fmt.Errorf("invalid k3s VM %q (want project/zone/vm)", e)
		}
		out = append(out, VM{Project: p[0], Zone: p[1], Name: p[2]})
	}
	return out, nil
}

const (
	tokenLife      = time.Hour
	refreshEarly   = 5 * time.Minute
	connectTimeout = 60 * time.Second
	tokenTimeout   = 30 * time.Second
	retryAfter     = 5 * time.Second
)

// remoteScript runs on the VM. It prints the cluster CA, then one token per
// line read from stdin. It ends, and the tunnel with it, when stdin closes,
// so nothing is left behind if this program crashes.
const remoteScript = `one() { printf '%s' "$1" | tr '\n' ' '; echo; }
if ca=$(sudo -n cat /var/lib/rancher/k3s/server/tls/server-ca.crt 2>&1); then printf 'CA '; printf '%s\n' "$ca" | base64 | tr -d '\n'; echo
else printf 'ERR '; one "$ca"; exit 1; fi
while read -r _; do
if t=$(sudo -n /usr/local/bin/k3s kubectl -n clustoscope create token clustoscope --duration=1h 2>&1); then printf 'TOKEN '; one "$t"
else printf 'ERR '; one "$t"; fi
done`

// Manager keeps one connection per VM and reopens it when it drops.
type Manager struct {
	vms     []VM
	command func(vm VM, localPort int) *exec.Cmd

	mu    sync.Mutex
	conns map[VM]*conn
}

// NewManager returns a manager for vms. gcloud is the path to the CLI.
func NewManager(gcloud string, vms []VM) *Manager {
	return &Manager{vms: vms, conns: map[VM]*conn{}, command: func(vm VM, port int) *exec.Cmd {
		return exec.Command(gcloud, "compute", "ssh", vm.Name, "--project="+vm.Project, "--zone="+vm.Zone, "--quiet",
			fmt.Sprintf("--ssh-flag=-L 127.0.0.1:%d:127.0.0.1:6443", port),
			"--ssh-flag=-o ExitOnForwardFailure=yes", "--ssh-flag=-o ConnectTimeout=20",
			"--ssh-flag=-o ServerAliveInterval=15", "--ssh-flag=-o ServerAliveCountMax=2",
			"--command="+remoteScript)
	}}
}

// VMs lists the configured VMs of a project.
func (m *Manager) VMs(project string) []VM {
	var out []VM
	for _, vm := range m.vms {
		if vm.Project == project {
			out = append(out, vm)
		}
	}
	return out
}

// Projects lists the projects that have a configured VM.
func (m *Manager) Projects() []string {
	var out []string
	seen := map[string]bool{}
	for _, vm := range m.vms {
		if !seen[vm.Project] {
			seen[vm.Project] = true
			out = append(out, vm.Project)
		}
	}
	return out
}

// Client returns a client for the VM's cluster, connecting if necessary.
// ok is false when the VM is not configured.
func (m *Manager) Client(ctx context.Context, project, zone, name string) (c *kube.Client, ok bool, err error) {
	vm := VM{Project: project, Zone: zone, Name: name}
	for _, v := range m.vms {
		ok = ok || v == vm
	}
	if !ok {
		return nil, false, nil
	}

	m.mu.Lock()
	cn := m.conns[vm]
	// A failed attempt is kept for a moment: the UI sends several requests at once.
	if cn == nil || cn.ended() && time.Since(cn.endedAt) > retryAfter || cn.ended() && cn.client != nil {
		cn = m.start(vm)
		m.conns[vm] = cn
	}
	m.mu.Unlock()

	select {
	case <-cn.ready:
	case <-cn.done:
	case <-ctx.Done():
		return nil, true, ctx.Err()
	}
	if cn.client == nil {
		return nil, true, cn.err
	}
	return cn.client, true, nil
}

// Close ends every connection.
func (m *Manager) Close() {
	m.mu.Lock()
	conns := m.conns
	m.conns = map[VM]*conn{}
	m.mu.Unlock()
	for _, cn := range conns {
		cn.stdin.Close()
	}
	deadline := time.After(2 * time.Second)
	for _, cn := range conns {
		select {
		case <-cn.done:
		case <-deadline:
			return // stdin is closed, so ssh ends by itself
		}
	}
}

// conn is one ssh session. client is set before ready closes; err and
// endedAt are set before done closes.
type conn struct {
	stdin   io.WriteCloser
	lines   chan string
	ready   chan struct{}
	done    chan struct{}
	client  *kube.Client
	err     error
	endedAt time.Time

	mu     sync.Mutex // one token request at a time
	token  string
	expiry time.Time
}

func (cn *conn) ended() bool {
	select {
	case <-cn.done:
		return true
	default:
		return false
	}
}

func failed(err error) *conn {
	cn := &conn{stdin: nopWriteCloser{}, ready: make(chan struct{}), done: make(chan struct{}), err: err, endedAt: time.Now()}
	close(cn.done)
	return cn
}

type nopWriteCloser struct{}

func (nopWriteCloser) Write(p []byte) (int, error) { return len(p), nil }
func (nopWriteCloser) Close() error                { return nil }

func (m *Manager) start(vm VM) *conn {
	port, err := freePort()
	if err != nil {
		return failed(err)
	}
	cmd := m.command(vm, port)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return failed(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return failed(err)
	}
	var stderr tailBuffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return failed(fmt.Errorf("starting gcloud compute ssh: %w", err))
	}

	cn := &conn{stdin: stdin, lines: make(chan string, 1), ready: make(chan struct{}), done: make(chan struct{})}
	var setupErr error
	setupDone := make(chan struct{})
	go func() {
		defer close(setupDone)
		if setupErr = cn.setup(port); setupErr != nil {
			stdin.Close()
			return
		}
		log.Printf("connected to k3s on %s", vm.Name)
		close(cn.ready)
	}()
	go func() {
		sc := bufio.NewScanner(stdout)
		sc.Buffer(nil, 1<<20)
		for sc.Scan() {
			// Skip anything the VM's shell profile prints.
			for _, p := range []string{"CA ", "TOKEN ", "ERR "} {
				if strings.HasPrefix(sc.Text(), p) {
					cn.lines <- sc.Text()
					break
				}
			}
		}
		close(cn.lines)
		waitErr := cmd.Wait()
		<-setupDone
		switch msg := stderr.reason(); {
		case setupErr != nil && !errors.Is(setupErr, errClosed):
			cn.err = fmt.Errorf("k3s on %s: %w", vm.Name, setupErr)
		case msg != "":
			cn.err = fmt.Errorf("cannot connect to %s over SSH: %s", vm.Name, msg)
		default:
			cn.err = fmt.Errorf("the SSH connection to %s ended (%v)", vm.Name, waitErr)
		}
		cn.endedAt = time.Now()
		log.Print(cn.err)
		close(cn.done)
	}()
	return cn
}

var errClosed = errors.New("the SSH connection closed")

func (cn *conn) setup(port int) error {
	line, err := cn.read(connectTimeout)
	if err != nil {
		return err
	}
	b64, ok := strings.CutPrefix(line, "CA ")
	if !ok {
		return fmt.Errorf("cannot read the cluster certificate (is k3s installed, and can you use sudo without a password?): %s", strings.TrimPrefix(line, "ERR "))
	}
	ca, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return fmt.Errorf("unexpected answer from the VM: %w", err)
	}
	if _, err := cn.Token(context.Background()); err != nil {
		return err
	}
	cn.client, err = kube.New(fmt.Sprintf("127.0.0.1:%d", port), ca, cn.Token, cn.invalidate)
	return err
}

func (cn *conn) read(timeout time.Duration) (string, error) {
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case line, ok := <-cn.lines:
		if !ok {
			return "", errClosed
		}
		return line, nil
	case <-t.C:
		cn.stdin.Close() // a late answer would be taken for the next one
		return "", errors.New("the VM did not answer in time")
	}
}

// Token returns a token for the read-only account, asking the VM for a new
// one shortly before the old one expires.
func (cn *conn) Token(context.Context) (string, error) {
	cn.mu.Lock()
	defer cn.mu.Unlock()
	if cn.token != "" && time.Now().Before(cn.expiry) {
		return cn.token, nil
	}
	asked := time.Now()
	if _, err := io.WriteString(cn.stdin, "\n"); err != nil {
		return "", errClosed
	}
	line, err := cn.read(tokenTimeout)
	if err != nil {
		return "", err
	}
	tok, ok := strings.CutPrefix(line, "TOKEN ")
	if !ok {
		msg := strings.TrimSpace(strings.TrimPrefix(line, "ERR "))
		if strings.Contains(msg, "not found") {
			msg += ". Apply k3s/readonly-account.yaml to the cluster first"
		}
		return "", errors.New("cannot get an access token: " + msg)
	}
	cn.token, cn.expiry = strings.TrimSpace(tok), asked.Round(0).Add(tokenLife-refreshEarly) // wall clock, which also runs while the Mac sleeps
	return cn.token, nil
}

func (cn *conn) invalidate() {
	cn.mu.Lock()
	cn.token = ""
	cn.mu.Unlock()
}

func freePort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port, nil
}

// tailBuffer keeps the last 4 KiB that ssh and gcloud print.
type tailBuffer struct {
	mu  sync.Mutex
	buf []byte
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf = append(b.buf, p...)
	if n := len(b.buf) - 4096; n > 0 {
		b.buf = b.buf[n:]
	}
	return len(p), nil
}

// reason joins the lines that explain a failure, without gcloud's warnings.
func (b *tailBuffer) reason() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	var keep []string
	skip := false
	for _, l := range strings.Split(string(bytes.TrimSpace(b.buf)), "\n") {
		l = strings.TrimSpace(l)
		if strings.HasPrefix(l, "Recommendation:") {
			break // gcloud's general advice; the cause is above it
		}
		if strings.HasPrefix(l, "WARNING:") {
			skip = true
			continue
		}
		if l == "" {
			skip = false
			continue
		}
		if !skip {
			keep = append(keep, l)
		}
	}
	s := strings.Join(keep, " ")
	if len(s) > 400 {
		s = s[:400] + "…"
	}
	return s
}
