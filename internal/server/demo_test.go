package server

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/HADLakmal/clustoscope/internal/auth"
	"github.com/HADLakmal/clustoscope/internal/gcp"
	"github.com/HADLakmal/clustoscope/internal/kube"
)

// These tests drive the real HTTP API against the demo data. The scenario
// numbers match docs/TEST_SCENARIOS.md.

type harness struct {
	t    *testing.T
	url  string
	demo *demoBackend
}

func newHarness(t *testing.T, signedIn bool) *harness {
	t.Helper()
	b := NewDemoBackend().(*demoBackend)
	b.signedIn = signedIn
	s := New(b, Options{SessionToken: "tok", Demo: true, Static: fstest.MapFS{"index.html": {Data: []byte("ui")}}})
	srv := httptest.NewServer(s)
	t.Cleanup(func() { s.Shutdown(); srv.Close() })
	return &harness{t: t, url: srv.URL, demo: b}
}

func (h *harness) open(ctx context.Context, method, path, body string) *http.Response {
	h.t.Helper()
	req, err := http.NewRequestWithContext(ctx, method, h.url+path, strings.NewReader(body))
	if err != nil {
		h.t.Fatal(err)
	}
	req.AddCookie(&http.Cookie{Name: cookieName, Value: "tok"})
	req.Header.Set("X-Clustoscope", "1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	return resp
}

// call checks the status, decodes JSON into out (if set) and returns the body.
func (h *harness) call(method, path, body string, want int, out any) string {
	h.t.Helper()
	resp := h.open(context.Background(), method, path, body)
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != want {
		h.t.Fatalf("%s %s: status %d, want %d: %s", method, path, resp.StatusCode, want, b)
	}
	if out != nil {
		if err := json.Unmarshal(b, out); err != nil {
			h.t.Fatalf("%s: %v in %s", path, err, b)
		}
	}
	return string(b)
}

func (h *harness) get(path string, want int, out any) string {
	h.t.Helper()
	return h.call("GET", path, "", want, out)
}

func cluster(name, loc string) string {
	return "/api/clusters/demo-dev/" + loc + "/dev-" + name
}

var apps = cluster("apps", "us-central1")

// pod returns the first pod of an app with the given status.
func (h *harness) pod(app, status string) kube.PodSummary {
	h.t.Helper()
	var pods []kube.PodSummary
	h.get(apps+"/pods?labelSelector=app="+app, 200, &pods)
	for _, p := range pods {
		if p.Status == status {
			return p
		}
	}
	h.t.Fatalf("no %s pod with status %s", app, status)
	return kube.PodSummary{}
}

func podPath(p kube.PodSummary) string { return apps + "/pods/" + p.Namespace + "/" + p.Name }

func mustContain(t *testing.T, got string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(got, w) {
			t.Errorf("missing %q in %.600s", w, got)
		}
	}
}

func TestScenario01SignIn(t *testing.T) {
	t.Parallel()
	h := newHarness(t, false)
	mustContain(t, h.get("/api/projects", 401, nil), "auth_required")

	var st auth.Status
	h.call("POST", "/api/auth/login", "", 202, &st)
	if !st.LoginInProgress || st.LoginURL == "" {
		t.Fatalf("want login in progress, got %+v", st)
	}
	h.demo.mu.Lock()
	h.demo.loginAt = time.Now().Add(-3 * time.Second) // skip the simulated wait
	h.demo.mu.Unlock()
	h.get("/api/auth/status", 200, &st)
	if !st.Authenticated {
		t.Fatalf("want signed in, got %+v", st)
	}

	var ps []gcp.Project
	h.get("/api/projects", 200, &ps)
	var cs []gcp.Cluster
	h.get("/api/projects/demo-dev/clusters", 200, &cs)
	if len(ps) != 3 || len(cs) != 5 {
		t.Fatalf("got %d projects and %d clusters", len(ps), len(cs))
	}
}

func TestScenario02CancelSignIn(t *testing.T) {
	t.Parallel()
	h := newHarness(t, false)
	h.call("POST", "/api/auth/login", "", 202, nil)
	h.call("POST", "/api/auth/cancel", "", 200, nil)
	var st auth.Status
	h.get("/api/auth/status", 200, &st)
	if st.Authenticated || st.LoginInProgress {
		t.Fatalf("want signed out, got %+v", st)
	}
}

func TestScenario03SessionExpires(t *testing.T) {
	t.Parallel()
	h := newHarness(t, true)
	c := cluster("expired", "us-west1")
	mustContain(t, h.get(c+"/namespaces", 401, nil), "auth_required")
	mustContain(t, h.get("/api/projects", 401, nil), "auth_required")

	h.demo.mu.Lock()
	h.demo.signedIn = true
	h.demo.mu.Unlock()
	h.get(c+"/namespaces", 200, nil) // works after signing in again
}

func TestScenario04FilterPods(t *testing.T) {
	t.Parallel()
	h := newHarness(t, true)
	for _, c := range []struct {
		query string
		want  int
	}{
		{"", len(demoPods)},
		{"namespace=store", 6},
		{"labelSelector=app=storefront", 3},
		{"labelSelector=team!=infra,app", 11},
		{"namespace=cache&labelSelector=team=web", 0},
	} {
		var pods []kube.PodSummary
		h.get(apps+"/pods?"+c.query, 200, &pods)
		if len(pods) != c.want {
			t.Errorf("%q: got %d pods, want %d", c.query, len(pods), c.want)
		}
	}
}

func TestScenario05EmptyNamespace(t *testing.T) {
	t.Parallel()
	h := newHarness(t, true)
	if got := strings.TrimSpace(h.get(apps+"/pods?namespace=kube-system", 200, nil)); got != "[]" {
		t.Fatalf("got %s, want [] (null breaks the UI)", got)
	}
}

// Scenarios 6-13: each pod status with its events and logs.
func TestScenario06PodStatuses(t *testing.T) {
	t.Parallel()
	h := newHarness(t, true)
	for _, c := range []struct {
		app, status, event string
		logStatus          int
		log                string
	}{
		{"storefront", "Running", "Started", 200, "path=/products"},
		{"recommendations", "CrashLoopBackOff", "BackOff", 200, "MODEL_PATH is not set"},
		{"image-resizer", "OOMKilled", "BackOff", 200, "1019Mi of 1024Mi"},
		{"checkout", "ImagePullBackOff", "Failed to pull image", 400, "failing to pull image"},
		{"search-indexer", "Init:0/1", "wait-for-catalog", 400, "PodInitializing"},
		{"debug-shell", "Pending", "FailedScheduling", 400, "waiting to start"},
		{"sample-job", "Completed", "Job completed", 200, "job finished"},
		{"storefront", "Terminating", "Killing", 200, "path=/products"},
	} {
		t.Run(c.status, func(t *testing.T) {
			h := &harness{t: t, url: h.url, demo: h.demo}
			p := h.pod(c.app, c.status)
			var d kube.PodDetail
			mustContain(t, h.get(podPath(p), 200, &d), c.event)
			if d.Status != c.status || len(d.Containers) == 0 {
				t.Errorf("unexpected detail %+v", d)
			}
			mustContain(t, h.get(podPath(p)+"/logs?tail=20&container="+c.app, c.logStatus, nil), c.log)
		})
	}
}

func TestScenario14LogOptions(t *testing.T) {
	t.Parallel()
	h := newHarness(t, true)
	crash, web := podPath(h.pod("recommendations", "CrashLoopBackOff")), podPath(h.pod("storefront", "Running"))

	mustContain(t, h.get(crash+"/logs?tail=10&previous=true&container=recommendations", 200, nil), "panic: runtime error")
	mustContain(t, h.get(web+"/logs?previous=true&container=storefront", 400, nil), "previous terminated container")

	lines := strings.Split(strings.TrimSpace(h.get(web+"/logs?tail=7&timestamps=true&container=storefront", 200, nil)), "\n")
	if len(lines) != 7 {
		t.Fatalf("got %d lines, want 7", len(lines))
	}
	ts, js, _ := strings.Cut(lines[0], " ")
	if _, err := time.Parse(time.RFC3339Nano, ts); err != nil || !json.Valid([]byte(js)) {
		t.Fatalf("bad line %q", lines[0])
	}
}

func TestScenario15FollowLogs(t *testing.T) {
	t.Parallel()
	h := newHarness(t, true)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	resp := h.open(ctx, "GET", podPath(h.pod("storefront", "Running"))+"/logs?tail=2&follow=true&container=storefront", "")
	defer resp.Body.Close()
	sc := bufio.NewScanner(resp.Body)
	for i := 0; i < 4; i++ { // 2 old lines, then 2 that arrive live
		if !sc.Scan() {
			t.Fatalf("stream ended after %d lines: %v", i, sc.Err())
		}
	}
}

func forwardBody(p kube.PodSummary, remote, local int) string {
	return fmt.Sprintf(`{"project":"demo-dev","location":"us-central1","cluster":"dev-apps","namespace":%q,"pod":%q,"remotePort":%d,"localPort":%d}`,
		p.Namespace, p.Name, remote, local)
}

func TestScenario16PortForward(t *testing.T) {
	t.Parallel()
	h := newHarness(t, true)
	p := h.pod("storefront", "Running")
	var f kube.ForwardInfo
	h.call("POST", "/api/portforwards", forwardBody(p, 8080, 0), 201, &f)

	local := fmt.Sprintf("http://127.0.0.1:%d/hello", f.LocalPort)
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 5 * time.Second}
	resp, err := client.Get(local)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	mustContain(t, string(b), "GET /hello")

	// The same local port cannot be used twice.
	mustContain(t, h.call("POST", "/api/portforwards", forwardBody(p, 8080, f.LocalPort), 409, nil), "port_in_use")

	h.call("DELETE", "/api/portforwards/"+f.ID, "", 200, nil)
	if _, err := client.Get(local); err == nil {
		t.Fatal("port still open after stopping the forward")
	}
}

func TestScenario17PortForwardFails(t *testing.T) {
	t.Parallel()
	h := newHarness(t, true)
	pending, crash, web := h.pod("debug-shell", "Pending"), h.pod("recommendations", "CrashLoopBackOff"), h.pod("storefront", "Running")
	mustContain(t, h.call("POST", "/api/portforwards", forwardBody(pending, 8080, 0), 400, nil), "needs a Running pod")
	mustContain(t, h.call("POST", "/api/portforwards", forwardBody(crash, 8080, 0), 502, nil), "connection refused")
	mustContain(t, h.call("POST", "/api/portforwards", forwardBody(web, 70000, 0), 400, nil), "1-65535")
	if got := strings.TrimSpace(h.get("/api/portforwards", 200, nil)); got != "[]" {
		t.Fatalf("failed forwards left behind: %s", got)
	}
}

func TestScenario18PrivateCluster(t *testing.T) {
	t.Parallel()
	h := newHarness(t, true)
	c := cluster("private", "europe-west1")
	mustContain(t, h.get(c+"/namespaces", 500, nil), "i/o timeout")
	h.get(c+"/namespaces?ep=dns", 200, nil)
	h.get(c+"/namespaces?ep=bogus", 400, nil)
}

func TestScenario19RestrictedAccess(t *testing.T) {
	t.Parallel()
	h := newHarness(t, true)
	c := cluster("restricted", "us-east1")
	mustContain(t, h.get(c+"/namespaces", 403, nil), "forbidden")
	h.get(c+"/pods?namespace=default", 403, nil)
	var pods []kube.PodSummary
	h.get(c+"/pods?namespace=store", 200, &pods)
	if len(pods) != 6 {
		t.Fatalf("got %d pods, want 6", len(pods))
	}
}

func TestScenario20BatchCluster(t *testing.T) {
	t.Parallel()
	h := newHarness(t, true)
	var pods []kube.PodSummary
	h.get(cluster("batch", "us-central1-a")+"/pods", 200, &pods)
	if len(pods) != 2 {
		t.Fatalf("got %d pods, want 2", len(pods))
	}
	h.get(podPath(kube.PodSummary{Namespace: "store", Name: "missing"}), 404, nil)
}

func TestScenario21LocalAccessOnly(t *testing.T) {
	t.Parallel()
	h := newHarness(t, true)
	for _, c := range []struct {
		name, method, host, cookie, header string
		want                               int
	}{
		{"no session", "GET", "", "", "", 401},
		{"wrong session", "GET", "", "nope", "", 401},
		{"foreign host", "GET", "evil.example", "tok", "", 403},
		{"change without header", "POST", "", "tok", "", 403},
		{"change with header", "POST", "", "tok", "1", 202},
	} {
		path := "/api/auth/status"
		if c.method == "POST" {
			path = "/api/auth/login"
		}
		req, _ := http.NewRequest(c.method, h.url+path, nil)
		req.Host = c.host
		if c.cookie != "" {
			req.AddCookie(&http.Cookie{Name: cookieName, Value: c.cookie})
		}
		if c.header != "" {
			req.Header.Set("X-Clustoscope", c.header)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != c.want {
			t.Errorf("%s: got %d, want %d", c.name, resp.StatusCode, c.want)
		}
	}
}
