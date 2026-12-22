package server

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/HADLakmal/clustoscope/internal/apierr"
	"github.com/HADLakmal/clustoscope/internal/auth"
	"github.com/HADLakmal/clustoscope/internal/gcp"
	"github.com/HADLakmal/clustoscope/internal/kube"
)

// demoBackend serves fake projects, clusters and pods so the UI can be tried
// without GCP access (run with -demo). Sign-in completes after 2 seconds.
// Each cluster and pod is a scenario; docs/TEST_SCENARIOS.md lists them.
type demoBackend struct {
	mu        sync.Mutex
	signedIn  bool
	loginAt   time.Time
	echoAddr  string
	echoOnce  sync.Once
	startedAt time.Time
	expired   bool // the "-expired" cluster has already ended the session once
}

func NewDemoBackend() Backend { return &demoBackend{startedAt: time.Now()} }

func (d *demoBackend) AuthStatus(context.Context) auth.Status {
	d.mu.Lock()
	defer d.mu.Unlock()
	st := auth.Status{GcloudFound: true}
	if !d.loginAt.IsZero() && !d.signedIn {
		if time.Since(d.loginAt) > 2*time.Second {
			d.signedIn = true
		} else {
			st.LoginInProgress = true
			st.LoginURL = "https://accounts.google.com/o/oauth2/auth?demo=1"
			return st
		}
	}
	if d.signedIn {
		st.Authenticated, st.Account, st.Project = true, "you@example.com", "demo-dev"
	} else {
		st.Error = "You do not currently have an active account selected."
	}
	return st
}

func (d *demoBackend) StartLogin() error {
	d.mu.Lock()
	d.loginAt, d.signedIn = time.Now(), false
	d.mu.Unlock()
	return nil
}

func (d *demoBackend) CancelLogin() {
	d.mu.Lock()
	d.loginAt = time.Time{}
	d.mu.Unlock()
}

func (d *demoBackend) requireAuth() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.signedIn {
		return fmt.Errorf("%w: not signed in", apierr.ErrAuth)
	}
	return nil
}

func (d *demoBackend) Projects(context.Context) ([]gcp.Project, error) {
	if err := d.requireAuth(); err != nil {
		return nil, err
	}
	return []gcp.Project{{ID: "demo-dev", Name: "Demo Dev"}, {ID: "demo-staging", Name: "Demo Staging"}, {ID: "demo-prod", Name: "Demo Prod"}}, nil
}

func (d *demoBackend) Clusters(_ context.Context, project string) ([]gcp.Cluster, error) {
	if err := d.requireAuth(); err != nil {
		return nil, err
	}
	env := strings.TrimPrefix(project, "demo-")
	mk := func(name, loc string, nodes int, autopilot bool) gcp.Cluster {
		return gcp.Cluster{
			Project: project, Name: name, Location: loc, Status: "RUNNING",
			MasterVersion: "1.31.4-gke.1256000", NodeVersion: "1.31.4-gke.1256000", NodeCount: nodes,
			Autopilot: autopilot, ReleaseChannel: "regular",
			Endpoints: gcp.Endpoints{Public: "34.116.0.10", Private: "10.10.0.2", DNS: "gke-abc123.us-central1.gke.goog", DNSExternal: true},
			NodePools: []gcp.NodePool{
				{Name: "default-pool", Status: "RUNNING", Version: "1.31.4-gke.1256000", MachineType: "e2-standard-4", Autoscaling: true, MinNodes: 2, MaxNodes: 6},
				{Name: "spot-pool", Status: "RUNNING", Version: "1.31.4-gke.1256000", MachineType: "e2-standard-8", Spot: true, Autoscaling: true, MinNodes: 0, MaxNodes: 10},
			},
			Labels: map[string]string{"env": env},
		}
	}
	private := mk(env+"-private", "europe-west1", 3, false)
	private.Endpoints.Public = ""
	return []gcp.Cluster{
		mk(env+"-apps", "us-central1", 5, false),
		mk(env+"-batch", "us-central1-a", 3, true),
		private,
		mk(env+"-restricted", "us-east1", 2, false),
		mk(env+"-expired", "us-west1", 2, false),
	}, nil
}

func (d *demoBackend) Kube(_ context.Context, ref ClusterRef) (Kube, error) {
	if err := d.requireAuth(); err != nil {
		return nil, err
	}
	switch {
	case strings.HasSuffix(ref.Name, "-expired"):
		d.mu.Lock()
		first := !d.expired
		if first {
			d.expired, d.signedIn, d.loginAt = true, false, time.Time{}
		}
		d.mu.Unlock()
		if first {
			return nil, fmt.Errorf("%w: Reauthentication failed", apierr.ErrAuth)
		}
	case strings.HasSuffix(ref.Name, "-private") && ref.Endpoint != "dns":
		return nil, fmt.Errorf("dial tcp 10.10.0.2:443: i/o timeout")
	}
	d.echoOnce.Do(d.startEcho)
	return &demoKube{d: d, cluster: ref.Name}, nil
}

// startEcho runs a tiny HTTP server that demo port-forwards connect to.
func (d *demoBackend) startEcho() {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return
	}
	d.echoAddr = ln.Addr().String()
	go http.Serve(ln, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, `<body style="font-family:system-ui;padding:2rem"><h2>Clustoscope demo</h2>
<p>This page came through a demo port-forward. With a real cluster it would be your pod's service.</p>
<p>Request: <code>%s %s</code></p></body>`, r.Method, r.URL.Path)
	}))
}

type demoKube struct {
	d       *demoBackend
	cluster string
}

type demoPod struct {
	ns, app, version, team, status string
	ready, total, restarts         int
	ports                          []int
	ageHours                       float64
}

// Every name below is invented for a generic sample store.
var demoPods = []demoPod{
	{"store", "storefront", "v1.4.0", "web", "Running", 1, 1, 0, []int{8080, 9090}, 52},
	{"store", "storefront", "v1.4.0", "web", "Running", 1, 1, 0, []int{8080, 9090}, 52},
	{"store", "storefront", "v1.3.9", "web", "Terminating", 1, 1, 0, []int{8080, 9090}, 190},
	{"store", "cart", "v1.4.0", "web", "Running", 2, 2, 1, []int{8080}, 30},
	{"store", "recommendations", "v1.3.2", "web", "CrashLoopBackOff", 0, 1, 17, []int{8080}, 6},
	{"store", "checkout", "v1.5.0-rc1", "web", "ImagePullBackOff", 0, 1, 0, []int{8080}, 0.4},
	{"catalog", "catalog-api", "v2.0.1", "catalog", "Running", 1, 1, 0, []int{8080}, 120},
	{"catalog", "image-resizer", "v2.0.1", "catalog", "Running", 1, 1, 0, []int{8080, 8081}, 96},
	{"catalog", "image-resizer", "v2.0.1", "catalog", "OOMKilled", 0, 1, 5, []int{8080, 8081}, 96},
	{"catalog", "search-indexer", "v2.0.1", "catalog", "Init:0/1", 0, 1, 0, []int{8080}, 0.1},
	{"cache", "redis", "7.2.5", "infra", "Running", 1, 1, 0, []int{6379}, 400},
	{"monitoring", "prometheus", "2.53.0", "infra", "Running", 2, 2, 0, []int{9090}, 700},
	{"monitoring", "grafana", "11.1.0", "infra", "Running", 1, 1, 0, []int{3000}, 700},
	{"default", "sample-job", "v1.0.0", "catalog", "Completed", 0, 1, 0, nil, 2},
	{"default", "debug-shell", "latest", "infra", "Pending", 0, 1, 0, nil, 0.05},
}

// demoState describes how a pod status shows up elsewhere in the API.
type demoState struct {
	phase, state, detail, lastState string
	waiting                         string // why logs are unavailable; "" when the container has run
	events                          []kube.Event
}

func (p demoPod) state() demoState {
	switch p.status {
	case "CrashLoopBackOff":
		return demoState{phase: "Running", state: "Waiting", detail: "back-off 5m0s restarting failed container", lastState: "Terminated: Error (exit 2)",
			events: []kube.Event{
				{Type: "Warning", Reason: "BackOff", Message: "Back-off restarting failed container " + p.app, Count: p.restarts * 3, Source: "kubelet"},
				{Type: "Normal", Reason: "Pulled", Message: "Container image already present on machine", Count: p.restarts, Source: "kubelet"},
			}}
	case "OOMKilled":
		return demoState{phase: "Running", state: "Terminated", detail: "OOMKilled (exit 137)", lastState: "Terminated: OOMKilled (exit 137)",
			events: []kube.Event{{Type: "Warning", Reason: "BackOff", Message: "Back-off restarting failed container " + p.app, Count: p.restarts, Source: "kubelet"}}}
	case "ImagePullBackOff":
		img := demoImage(p)
		return demoState{phase: "Pending", state: "Waiting", detail: `Back-off pulling image "` + img + `"`,
			waiting: "trying and failing to pull image",
			events: []kube.Event{
				{Type: "Warning", Reason: "Failed", Message: `Failed to pull image "` + img + `": not found`, Count: 4, Source: "kubelet"},
				{Type: "Normal", Reason: "BackOff", Message: `Back-off pulling image "` + img + `"`, Count: 9, Source: "kubelet"},
			}}
	case "Init:0/1":
		return demoState{phase: "Pending", state: "Waiting", detail: "PodInitializing", waiting: "PodInitializing",
			events: []kube.Event{{Type: "Normal", Reason: "Started", Message: "Started container wait-for-catalog", Count: 1, Source: "kubelet"}}}
	case "Pending":
		return demoState{phase: "Pending", state: "Waiting", waiting: "ContainerCreating",
			events: []kube.Event{
				{Type: "Warning", Reason: "FailedScheduling", Message: "0/5 nodes are available: 5 Insufficient cpu. preemption: 0/5 nodes are available.", Count: 4, Source: "default-scheduler"},
				{Type: "Normal", Reason: "TriggeredScaleUp", Message: "pod triggered scale-up: [{spot-pool 3->4 (max: 10)}]", Count: 1, Source: "cluster-autoscaler"},
			}}
	case "Completed":
		return demoState{phase: "Succeeded", state: "Terminated", detail: "Completed (exit 0)",
			events: []kube.Event{{Type: "Normal", Reason: "Completed", Message: "Job completed", Count: 1, Source: "job-controller"}}}
	case "Terminating":
		return demoState{phase: "Running", state: "Running",
			events: []kube.Event{{Type: "Normal", Reason: "Killing", Message: "Stopping container " + p.app, Count: 1, Source: "kubelet"}}}
	}
	return demoState{phase: "Running", state: "Running",
		events: []kube.Event{{Type: "Normal", Reason: "Started", Message: "Started container " + p.app, Count: 1, Source: "kubelet"}}}
}

func demoImage(p demoPod) string { return "us-docker.pkg.dev/demo/" + p.app + ":" + p.version }

func demoName(i int, p demoPod) string {
	return fmt.Sprintf("%s-7d9f8c6b5-%05x", p.app, uint32(i+1)*2654435761&0xfffff)
}

func (k *demoKube) pods() []kube.PodSummary {
	out := make([]kube.PodSummary, 0, len(demoPods))
	for i, p := range demoPods {
		if !k.visible(p.ns) {
			continue
		}
		st := p.state()
		var ports []kube.Port
		for _, pt := range p.ports {
			name := "http"
			if pt == 9090 || pt == 8081 {
				name = "metrics"
			}
			ports = append(ports, kube.Port{Name: name, Port: pt, Protocol: "TCP"})
		}
		ci := kube.ContainerInfo{Name: p.app, Image: demoImage(p),
			Ready: p.ready == p.total, Restarts: p.restarts, State: st.state, StateDetail: st.detail, LastState: st.lastState, Ports: ports, HasPrevious: p.restarts > 0,
			Requests: map[string]string{"cpu": "250m", "memory": "512Mi"}, Limits: map[string]string{"memory": "1Gi"}}
		containers := []kube.ContainerInfo{ci}
		if p.total == 2 {
			containers = append(containers, kube.ContainerInfo{Name: "istio-proxy", Image: "gcr.io/istio/proxyv2:1.22", Ready: true, State: "Running", Ports: []kube.Port{{Name: "http-envoy-prom", Port: 15090, Protocol: "TCP"}}})
		}
		node := fmt.Sprintf("gke-%s-default-pool-%d", k.cluster, i%3)
		ip := fmt.Sprintf("10.48.%d.%d", i%3, 10+i)
		if p.status == "Pending" {
			node, ip = "", "" // not scheduled yet
		}
		out = append(out, kube.PodSummary{
			Name: demoName(i, p), Namespace: p.ns, Status: p.status, Phase: st.phase,
			Ready: fmt.Sprintf("%d/%d", p.ready, p.total), Restarts: p.restarts,
			CreatedAt: k.d.startedAt.Add(-time.Duration(p.ageHours * float64(time.Hour))),
			Node:      node, IP: ip,
			Labels: map[string]string{"app": p.app, "app.kubernetes.io/version": p.version, "team": p.team,
				"pod-template-hash": "7d9f8c6b5", "env": "demo"},
			Owner: "ReplicaSet/" + p.app + "-7d9f8c6b5", Containers: containers,
		})
	}
	return out
}

// visible limits the batch cluster to its jobs.
func (k *demoKube) visible(ns string) bool {
	return !strings.HasSuffix(k.cluster, "-batch") || ns == "default"
}

// allowed models a user who may only read the store namespace.
func (k *demoKube) allowed(ns string) error {
	if strings.HasSuffix(k.cluster, "-restricted") && ns != "store" {
		return &apierr.Error{Status: http.StatusForbidden,
			Message: fmt.Sprintf(`pods is forbidden: User "you@example.com" cannot list resource "pods" in namespace %q`, ns)}
	}
	return nil
}

func (k *demoKube) Namespaces(context.Context) ([]string, error) {
	switch {
	case strings.HasSuffix(k.cluster, "-restricted"):
		return nil, &apierr.Error{Status: http.StatusForbidden, Message: `namespaces is forbidden: User "you@example.com" cannot list resource "namespaces"`}
	case strings.HasSuffix(k.cluster, "-batch"):
		return []string{"default", "kube-system"}, nil
	}
	return []string{"cache", "catalog", "default", "kube-system", "monitoring", "store"}, nil
}

func (k *demoKube) Pods(_ context.Context, ns, selector string) ([]kube.PodSummary, error) {
	if err := k.allowed(ns); err != nil {
		return nil, err
	}
	out := []kube.PodSummary{} // the UI needs [], not null
	for _, p := range k.pods() {
		if ns != "" && p.Namespace != ns {
			continue
		}
		if !matchSelector(p.Labels, selector) {
			continue
		}
		out = append(out, p)
	}
	return out, nil
}

// matchSelector supports k=v, k!=v and bare k terms, comma separated.
func matchSelector(labels map[string]string, sel string) bool {
	for _, term := range strings.Split(sel, ",") {
		term = strings.TrimSpace(term)
		switch {
		case term == "":
		case strings.Contains(term, "!="):
			kv := strings.SplitN(term, "!=", 2)
			if labels[strings.TrimSpace(kv[0])] == strings.TrimSpace(kv[1]) {
				return false
			}
		case strings.Contains(term, "="):
			kv := strings.SplitN(strings.Replace(term, "==", "=", 1), "=", 2)
			if labels[strings.TrimSpace(kv[0])] != strings.TrimSpace(kv[1]) {
				return false
			}
		default:
			if _, ok := labels[term]; !ok {
				return false
			}
		}
	}
	return true
}

// find returns a visible pod together with the data it was built from.
func (k *demoKube) find(ns, name string) (kube.PodSummary, demoPod, error) {
	if err := k.allowed(ns); err != nil {
		return kube.PodSummary{}, demoPod{}, err
	}
	for _, s := range k.pods() {
		if s.Namespace != ns || s.Name != name {
			continue
		}
		for i, p := range demoPods {
			if demoName(i, p) == name {
				return s, p, nil
			}
		}
	}
	return kube.PodSummary{}, demoPod{}, &apierr.Error{Status: http.StatusNotFound, Message: fmt.Sprintf("pods %q not found", name)}
}

func (k *demoKube) Pod(_ context.Context, ns, name string) (*kube.PodDetail, error) {
	s, p, err := k.find(ns, name)
	if err != nil {
		return nil, err
	}
	ready := boolStr(p.status == "Running" || p.status == "Terminating")
	d := &kube.PodDetail{PodSummary: s, HostIP: "10.128.0.12", QOSClass: "Burstable", ServiceAccount: p.app,
		Annotations: map[string]string{"cluster-autoscaler.kubernetes.io/safe-to-evict": "true", "prometheus.io/scrape": "true"},
		Conditions: []kube.Condition{{Type: "Initialized", Status: boolStr(p.status != "Init:0/1")}, {Type: "Ready", Status: ready},
			{Type: "ContainersReady", Status: ready}, {Type: "PodScheduled", Status: boolStr(p.status != "Pending")}},
		InitContainers: []kube.ContainerInfo{}, Events: []kube.Event{}}
	if p.status == "Pending" {
		d.HostIP = ""
	}
	if p.status == "Init:0/1" {
		d.InitContainers = append(d.InitContainers, kube.ContainerInfo{Name: "wait-for-catalog", Image: "busybox:1.36", State: "Running", InitContainer: true, Ports: []kube.Port{}})
	}
	for i, e := range p.state().events {
		e.Last = time.Now().Add(-time.Duration(20+40*i) * time.Second)
		d.Events = append(d.Events, e)
	}
	return d, nil
}

func boolStr(b bool) string {
	if b {
		return "True"
	}
	return "False"
}

func (k *demoKube) Logs(ctx context.Context, ns, pod string, o kube.LogOptions) (io.ReadCloser, error) {
	_, p, err := k.find(ns, pod)
	if err != nil {
		return nil, err
	}
	badLogs := func(format string, args ...any) error {
		return &apierr.Error{Status: http.StatusBadRequest, Message: fmt.Sprintf(format, args...)}
	}
	if w := p.state().waiting; w != "" && o.Container != "wait-for-catalog" {
		return nil, badLogs("container %q in pod %q is waiting to start: %s", o.Container, pod, w)
	}
	if o.Previous && p.restarts == 0 {
		return nil, badLogs("previous terminated container %q in pod %q not found", o.Container, pod)
	}

	msgs := demoLogs[p.app]
	switch {
	case o.Container == "istio-proxy":
		msgs = []string{"info upstream request completed code=200", "info xds: updated clusters=14"}
	case o.Container == "wait-for-catalog":
		msgs = []string{"info waiting for catalog-api:8080"}
	case len(msgs) == 0:
		msgs = []string{"info health check ok"}
	}
	// A stopped container ends with the lines that explain why it stopped.
	var last []string
	switch p.status {
	case "CrashLoopBackOff":
		last = []string{"error config: MODEL_PATH is not set", "error panic: runtime error: invalid memory address or nil pointer dereference"}
	case "OOMKilled":
		last = []string{"warn memory usage 1019Mi of 1024Mi limit"}
	case "Completed":
		last = []string{"info job finished rows=1200 duration=41s"}
	}
	stopped := len(last) > 0 || o.Previous

	pr, pw := io.Pipe()
	go func() {
		defer pw.Close()
		write := func(t time.Time, entry string) bool {
			lvl, msg, _ := strings.Cut(entry, " ")
			s := fmt.Sprintf(`{"level":"%s","ts":"%s","pod":"%s","container":"%s","msg":"%s"}`,
				lvl, t.UTC().Format(time.RFC3339Nano), pod, o.Container, msg)
			if o.Timestamps {
				s = t.UTC().Format(time.RFC3339Nano) + " " + s
			}
			_, err := io.WriteString(pw, s+"\n")
			return err == nil
		}
		n := o.TailLines
		if n <= 0 || n > 2000 {
			n = 300
		}
		start := time.Now().Add(-time.Duration(n) * 2 * time.Second)
		for i := 0; i < n; i++ {
			entry := msgs[i%len(msgs)]
			if left := n - i; left <= len(last) {
				entry = last[len(last)-left]
			}
			if !write(start.Add(time.Duration(i)*2*time.Second), entry) {
				return
			}
		}
		if !o.Follow || stopped {
			return
		}
		t := time.NewTicker(700 * time.Millisecond)
		defer t.Stop()
		for i := n; ; i++ {
			select {
			case <-ctx.Done():
				return
			case now := <-t.C:
				if !write(now, msgs[i%len(msgs)]) {
					return
				}
			}
		}
	}()
	return pr, nil
}

// demoLogs holds "level message" lines per app.
var demoLogs = map[string][]string{
	"storefront": {
		"info request method=GET path=/ status=200 duration=9ms",
		"info request method=GET path=/products status=200 duration=12ms",
		"info request method=GET path=/products/42 status=200 duration=7ms",
		"warn slow request path=/products duration=1.2s",
		"info request method=GET path=/healthz status=200 duration=1ms",
		"error request method=GET path=/recommendations status=503 upstream connect error",
	},
	"cart":            {"info request method=POST path=/cart/items status=201 duration=48ms", "info session started", "info cache hit ratio=0.97"},
	"recommendations": {"info starting version=v1.3.2", "info loading model"},
	"catalog-api":     {"info request method=GET path=/items status=200 duration=5ms", "info refreshed product list items=128"},
	"image-resizer":   {"info resized image width=640 height=480", "warn large image width=12000 height=9000", "info queue length=3"},
	"redis":           {"info 100 changes in 300 seconds. Saving...", "info DB saved on disk"},
	"prometheus":      {"info write block completed", "info head GC completed"},
	"grafana":         {"info request completed path=/api/health status=200"},
	"sample-job":      {"info imported batch rows=100"},
}

func (k *demoKube) DialPod(ctx context.Context, ns, pod string, port int) (io.ReadWriteCloser, error) {
	_, p, err := k.find(ns, pod)
	if err != nil {
		return nil, err
	}
	if p.ready == 0 {
		return nil, &apierr.Error{Status: http.StatusBadGateway, Message: fmt.Sprintf("port %d: connection refused", port)}
	}
	if k.d.echoAddr == "" {
		return nil, fmt.Errorf("demo echo server not running")
	}
	var dl net.Dialer
	return dl.DialContext(ctx, "tcp", k.d.echoAddr)
}
