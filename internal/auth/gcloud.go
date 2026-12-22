// Package auth gets Google access tokens from the gcloud CLI and drives
// `gcloud auth login` when the user is signed out or the session expired.
package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/HADLakmal/clustoscope/internal/apierr"
)

// Status is what the UI needs to decide whether to show the sign-in screen.
type Status struct {
	Authenticated   bool   `json:"authenticated"`
	Account         string `json:"account,omitempty"`
	Project         string `json:"project,omitempty"`
	LoginInProgress bool   `json:"loginInProgress"`
	LoginURL        string `json:"loginUrl,omitempty"`
	Error           string `json:"error,omitempty"`
	GcloudFound     bool   `json:"gcloudFound"`
}

// Manager caches the access token until shortly before it expires.
type Manager struct {
	gcloud    string
	updateADC bool

	mu        sync.Mutex
	token     string
	expiry    time.Time
	account   string
	project   string
	lastErr   error
	lastErrAt time.Time

	loginMu sync.Mutex
	login   *loginProc
}

// New finds gcloud on PATH unless an explicit path is given.
func New(gcloudPath string, updateADC bool) *Manager {
	if gcloudPath == "" {
		gcloudPath = findGcloud()
	}
	// LookPath also validates an explicit path (and finds gcloud.cmd on Windows).
	gcloudPath, err := exec.LookPath(gcloudPath)
	if err != nil {
		gcloudPath = ""
	}
	return &Manager{gcloud: gcloudPath, updateADC: updateADC}
}

// Gcloud returns the path to the gcloud CLI, or "" if it was not found.
func (m *Manager) Gcloud() string { return m.gcloud }

// findGcloud prefers PATH, then the usual install locations.
func findGcloud() string {
	if p, err := exec.LookPath("gcloud"); err == nil {
		return p
	}
	home, _ := os.UserHomeDir()
	for _, p := range []string{
		filepath.Join(home, "google-cloud-sdk/bin/gcloud"),
		filepath.Join(home, "Downloads/google-cloud-sdk/bin/gcloud"),
		"/opt/homebrew/bin/gcloud",
		"/usr/local/bin/gcloud",
		"/usr/local/google-cloud-sdk/bin/gcloud",
	} {
		if _, err := exec.LookPath(p); err == nil {
			return p
		}
	}
	return "gcloud"
}

var errNoGcloud = errors.New("gcloud CLI not found on PATH; install the Google Cloud SDK or pass -gcloud")

// Token returns a valid access token, refreshing through gcloud when needed.
// It returns an error wrapping apierr.ErrAuth when the user must sign in.
func (m *Manager) Token(ctx context.Context) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.token != "" && time.Now().Before(m.expiry) {
		return m.token, nil
	}
	// Avoid hammering gcloud while signed out (the UI polls status).
	if m.lastErr != nil && time.Since(m.lastErrAt) < 3*time.Second {
		return "", m.lastErr
	}
	err := m.refreshLocked(ctx)
	if err != nil {
		m.lastErr, m.lastErrAt = err, time.Now()
		return "", err
	}
	m.lastErr = nil
	return m.token, nil
}

// Invalidate drops the cached token, e.g. after an API returned 401.
func (m *Manager) Invalidate() {
	m.mu.Lock()
	m.token, m.lastErr = "", nil
	m.mu.Unlock()
}

func (m *Manager) refreshLocked(ctx context.Context) error {
	if m.gcloud == "" {
		return fmt.Errorf("%w: %v", apierr.ErrAuth, errNoGcloud)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	// config-helper returns account, project, access token and its expiry in
	// one call, and refreshes the token if needed. It fails when the refresh
	// token was revoked or reauthentication is required.
	cmd := exec.CommandContext(ctx, m.gcloud, "config", "config-helper", "--format=json")
	cmd.Env = append(os.Environ(), "CLOUDSDK_CORE_DISABLE_PROMPTS=1")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		msg := cleanGcloudErr(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return fmt.Errorf("%w: %s", apierr.ErrAuth, msg)
	}

	var out struct {
		Configuration struct {
			Properties struct {
				Core struct {
					Account string `json:"account"`
					Project string `json:"project"`
				} `json:"core"`
			} `json:"properties"`
		} `json:"configuration"`
		Credential struct {
			AccessToken string `json:"access_token"`
			TokenExpiry string `json:"token_expiry"`
		} `json:"credential"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		return fmt.Errorf("parsing gcloud config-helper output: %w", err)
	}
	if out.Credential.AccessToken == "" {
		return fmt.Errorf("%w: gcloud returned no access token", apierr.ErrAuth)
	}

	expiry := time.Now().Add(30 * time.Minute)
	if t, err := time.Parse(time.RFC3339, out.Credential.TokenExpiry); err == nil {
		expiry = t
	}
	// Refresh 5 minutes early so long log streams don't start with a dying token.
	m.token = out.Credential.AccessToken
	m.expiry = expiry.Add(-5 * time.Minute)
	m.account = out.Configuration.Properties.Core.Account
	m.project = out.Configuration.Properties.Core.Project
	return nil
}

// Status reports sign-in state without starting a login.
func (m *Manager) Status(ctx context.Context) Status {
	st := Status{GcloudFound: m.gcloud != ""}

	if lp := m.currentLogin(); lp != nil {
		running, url, err := lp.snapshot()
		if running {
			st.LoginInProgress, st.LoginURL = true, url
			m.mu.Lock()
			if m.token != "" && time.Now().Before(m.expiry) {
				st.Authenticated, st.Account, st.Project = true, m.account, m.project
			}
			m.mu.Unlock()
			return st
		}
		if err != nil {
			st.Error = err.Error()
		}
	}

	if _, err := m.Token(ctx); err != nil {
		if st.Error == "" {
			st.Error = strings.TrimPrefix(err.Error(), apierr.ErrAuth.Error()+": ")
		}
		return st
	}
	m.mu.Lock()
	st.Authenticated, st.Account, st.Project = true, m.account, m.project
	m.mu.Unlock()
	st.Error = ""
	return st
}

// ---- interactive login -------------------------------------------------

type loginProc struct {
	mu      sync.Mutex
	cancel  context.CancelFunc
	out     bytes.Buffer
	url     string
	running bool
	err     error
}

var loginURLRe = regexp.MustCompile(`https://accounts\.google\.com/[^\s"'<>]+`)

func (lp *loginProc) Write(p []byte) (int, error) {
	lp.mu.Lock()
	defer lp.mu.Unlock()
	lp.out.Write(p)
	if lp.url == "" {
		if u := loginURLRe.FindString(lp.out.String()); u != "" {
			lp.url = u
		}
	}
	return len(p), nil
}

func (lp *loginProc) snapshot() (bool, string, error) {
	lp.mu.Lock()
	defer lp.mu.Unlock()
	return lp.running, lp.url, lp.err
}

func (m *Manager) currentLogin() *loginProc {
	m.loginMu.Lock()
	defer m.loginMu.Unlock()
	return m.login
}

// StartLogin runs `gcloud auth login`, which opens the browser at Google's
// consent page and receives the result on a localhost redirect. It returns
// immediately; poll Status for the outcome.
func (m *Manager) StartLogin() error {
	if m.gcloud == "" {
		return errNoGcloud
	}
	m.loginMu.Lock()
	defer m.loginMu.Unlock()
	if m.login != nil {
		if running, _, _ := m.login.snapshot(); running {
			return nil
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	args := []string{"auth", "login", "--brief"}
	if m.updateADC {
		args = append(args, "--update-adc")
	}
	cmd := exec.CommandContext(ctx, m.gcloud, args...)
	lp := &loginProc{cancel: cancel, running: true}
	cmd.Stdout, cmd.Stderr = lp, lp
	if err := cmd.Start(); err != nil {
		cancel()
		return fmt.Errorf("starting gcloud auth login: %w", err)
	}
	m.login = lp

	go func() {
		err := cmd.Wait()
		cancel()
		lp.mu.Lock()
		lp.running = false
		if err != nil {
			if ctx.Err() == context.Canceled {
				lp.err = errors.New("sign-in was cancelled")
			} else if ctx.Err() == context.DeadlineExceeded {
				lp.err = errors.New("sign-in timed out")
			} else {
				msg := cleanGcloudErr(lp.out.String())
				if msg == "" {
					msg = err.Error()
				}
				lp.err = fmt.Errorf("sign-in failed: %s", msg)
			}
		}
		lp.mu.Unlock()
		m.Invalidate()
	}()
	return nil
}

// CancelLogin stops a running `gcloud auth login`.
func (m *Manager) CancelLogin() {
	if lp := m.currentLogin(); lp != nil {
		lp.cancel()
	}
}

// cleanGcloudErr keeps the ERROR lines of gcloud output, which hold the reason.
func cleanGcloudErr(s string) string {
	var keep []string
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "ERROR:") {
			keep = append(keep, strings.TrimSpace(strings.TrimPrefix(line, "ERROR:")))
		}
	}
	if len(keep) == 0 {
		s = strings.TrimSpace(s)
		if len(s) > 400 {
			s = s[len(s)-400:]
		}
		return s
	}
	return strings.Join(keep, " ")
}
