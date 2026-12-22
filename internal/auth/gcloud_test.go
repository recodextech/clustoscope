package auth

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/HADLakmal/clustoscope/internal/apierr"
)

// fakeGcloud writes a shell script that behaves like gcloud: config-helper
// fails until `auth login` has run, after which it returns a token.
func fakeGcloud(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake")
	}
	dir := t.TempDir()
	state := filepath.Join(dir, "signed-in")
	script := `#!/bin/sh
if [ "$1" = "config" ]; then
  if [ -f "` + state + `" ]; then
    echo '{"configuration":{"properties":{"core":{"account":"dev@example.com","project":"p1"}}},"credential":{"access_token":"tok-123","token_expiry":"` + time.Now().Add(time.Hour).UTC().Format(time.RFC3339) + `"}}'
    exit 0
  fi
  echo "ERROR: (gcloud.config.config-helper) Reauthentication failed. cannot prompt during non-interactive execution." >&2
  exit 1
fi
if [ "$1" = "auth" ] && [ "$2" = "login" ]; then
  echo "Your browser has been opened to visit:"
  echo "    https://accounts.google.com/o/oauth2/auth?response_type=code&client_id=x"
  sleep 1
  touch "` + state + `"
  exit 0
fi
exit 2
`
	p := filepath.Join(dir, "gcloud")
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestExpiredThenLogin(t *testing.T) {
	m := New(fakeGcloud(t), false)
	ctx := context.Background()

	if _, err := m.Token(ctx); !errors.Is(err, apierr.ErrAuth) {
		t.Fatalf("want ErrAuth before login, got %v", err)
	}
	st := m.Status(ctx)
	if st.Authenticated || st.Error == "" || !st.GcloudFound {
		t.Fatalf("unexpected status before login: %+v", st)
	}

	if err := m.StartLogin(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	st = m.Status(ctx)
	if !st.LoginInProgress || st.LoginURL == "" {
		t.Fatalf("want login in progress with URL, got %+v", st)
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if st = m.Status(ctx); st.Authenticated {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if !st.Authenticated || st.Account != "dev@example.com" || st.Project != "p1" {
		t.Fatalf("want signed in, got %+v", st)
	}
	tok, err := m.Token(ctx)
	if err != nil || tok != "tok-123" {
		t.Fatalf("token %q err %v", tok, err)
	}
}

func TestMissingGcloud(t *testing.T) {
	m := New("/nonexistent/gcloud", false)
	if st := m.Status(context.Background()); st.GcloudFound {
		t.Fatalf("want gcloudFound=false, got %+v", st)
	}
}
