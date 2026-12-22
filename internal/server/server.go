// Package server exposes the backend as a local JSON API and serves the UI.
package server

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/HADLakmal/clustoscope/internal/apierr"
	"github.com/HADLakmal/clustoscope/internal/kube"
)

const cookieName = "clustoscope_session"

type Options struct {
	SessionToken    string
	DefaultEndpoint string
	Version         string
	Demo            bool
	Static          fs.FS
}

type Server struct {
	b       Backend
	opts    Options
	fw      *kube.ForwardManager
	handler http.Handler
}

func New(b Backend, opts Options) *Server {
	s := &Server{b: b, opts: opts, fw: kube.NewForwardManager()}
	mux := http.NewServeMux()

	mux.HandleFunc("GET /api/meta", s.meta)
	mux.HandleFunc("GET /api/auth/status", s.authStatus)
	mux.HandleFunc("POST /api/auth/login", s.authLogin)
	mux.HandleFunc("POST /api/auth/cancel", s.authCancel)
	mux.HandleFunc("GET /api/projects", s.projects)
	mux.HandleFunc("GET /api/projects/{project}/clusters", s.clusters)

	const c = "/api/clusters/{project}/{location}/{cluster}"
	mux.HandleFunc("GET "+c+"/namespaces", s.namespaces)
	mux.HandleFunc("GET "+c+"/pods", s.pods)
	mux.HandleFunc("GET "+c+"/pods/{namespace}/{pod}", s.pod)
	mux.HandleFunc("GET "+c+"/pods/{namespace}/{pod}/logs", s.logs)

	mux.HandleFunc("GET /api/portforwards", s.listForwards)
	mux.HandleFunc("POST /api/portforwards", s.startForward)
	mux.HandleFunc("DELETE /api/portforwards/{id}", s.stopForward)

	static := http.FileServerFS(opts.Static)
	mux.Handle("GET /", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache")
		static.ServeHTTP(w, r)
	}))

	s.handler = s.guard(mux)
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.handler.ServeHTTP(w, r) }

// Shutdown closes every port-forward listener.
func (s *Server) Shutdown() { s.fw.StopAll() }

// guard blocks DNS-rebinding (Host must be loopback) and requires the
// session cookie that is set from the one-time link printed at startup, so
// other web pages open in the browser cannot drive the local API.
func (s *Server) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isLoopbackHost(r.Host) {
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Frame-Options", "DENY")

		if t := r.URL.Query().Get("t"); r.URL.Path == "/" && t != "" {
			if !s.tokenOK(t) {
				http.Error(w, "invalid session link", http.StatusForbidden)
				return
			}
			http.SetCookie(w, &http.Cookie{Name: cookieName, Value: s.opts.SessionToken, Path: "/",
				HttpOnly: true, SameSite: http.SameSiteStrictMode})
			http.Redirect(w, r, "/", http.StatusFound)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/") {
			ck, err := r.Cookie(cookieName)
			if err != nil || !s.tokenOK(ck.Value) {
				writeJSON(w, http.StatusUnauthorized, apiError{Error: "Session expired. Open the link printed in the terminal.", Code: "session"})
				return
			}
			if r.Method != http.MethodGet && r.Header.Get("X-Clustoscope") != "1" {
				writeJSON(w, http.StatusForbidden, apiError{Error: "missing X-Clustoscope header", Code: "csrf"})
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) tokenOK(t string) bool {
	return subtle.ConstantTimeCompare([]byte(t), []byte(s.opts.SessionToken)) == 1
}

func isLoopbackHost(hostport string) bool {
	host, _, err := net.SplitHostPort(hostport)
	if err != nil {
		host = hostport
	}
	host = strings.Trim(host, "[]")
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}

// ---- helpers ---------------------------------------------------------------

type apiError struct {
	Error string `json:"error"`
	Code  string `json:"code"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, err error) {
	status, code := http.StatusInternalServerError, "error"
	var ae *apierr.Error
	switch {
	case errors.Is(err, apierr.ErrAuth):
		status, code = http.StatusUnauthorized, "auth_required"
	case errors.As(err, &ae):
		status = ae.Status
		switch ae.Status {
		case http.StatusForbidden:
			code = "forbidden"
		case http.StatusNotFound:
			code = "not_found"
		}
		if status < 400 {
			status = http.StatusBadGateway
		}
	case errors.Is(err, context.DeadlineExceeded):
		status, code = http.StatusGatewayTimeout, "timeout"
	}
	writeJSON(w, status, apiError{Error: err.Error(), Code: code})
}

func badRequest(w http.ResponseWriter, msg string) {
	writeJSON(w, http.StatusBadRequest, apiError{Error: msg, Code: "bad_request"})
}

func validEndpoint(ep string) bool {
	switch ep {
	case "", "auto", "public", "private", "dns":
		return true
	}
	return false
}

func (s *Server) kubeFor(r *http.Request) (Kube, error) {
	ref := ClusterRef{
		Project:  r.PathValue("project"),
		Location: r.PathValue("location"),
		Name:     r.PathValue("cluster"),
		Endpoint: r.URL.Query().Get("ep"),
	}
	if !validEndpoint(ref.Endpoint) {
		return nil, &apierr.Error{Status: http.StatusBadRequest, Message: "invalid endpoint mode"}
	}
	return s.b.Kube(r.Context(), ref)
}

// ---- handlers --------------------------------------------------------------

func (s *Server) meta(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"version": s.opts.Version, "demo": s.opts.Demo, "defaultEndpoint": s.opts.DefaultEndpoint,
	})
}

func (s *Server) authStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.b.AuthStatus(r.Context()))
}

func (s *Server) authLogin(w http.ResponseWriter, r *http.Request) {
	if err := s.b.StartLogin(); err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, s.b.AuthStatus(r.Context()))
}

func (s *Server) authCancel(w http.ResponseWriter, r *http.Request) {
	s.b.CancelLogin()
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) projects(w http.ResponseWriter, r *http.Request) {
	ps, err := s.b.Projects(r.Context())
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, ps)
}

func (s *Server) clusters(w http.ResponseWriter, r *http.Request) {
	cs, err := s.b.Clusters(r.Context(), r.PathValue("project"))
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, cs)
}

func (s *Server) namespaces(w http.ResponseWriter, r *http.Request) {
	k, err := s.kubeFor(r)
	if err != nil {
		fail(w, err)
		return
	}
	ns, err := k.Namespaces(r.Context())
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, ns)
}

func (s *Server) pods(w http.ResponseWriter, r *http.Request) {
	k, err := s.kubeFor(r)
	if err != nil {
		fail(w, err)
		return
	}
	q := r.URL.Query()
	pods, err := k.Pods(r.Context(), q.Get("namespace"), q.Get("labelSelector"))
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, pods)
}

func (s *Server) pod(w http.ResponseWriter, r *http.Request) {
	k, err := s.kubeFor(r)
	if err != nil {
		fail(w, err)
		return
	}
	d, err := k.Pod(r.Context(), r.PathValue("namespace"), r.PathValue("pod"))
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, d)
}

// logs streams the pod log as chunked text/plain; the UI reads it with fetch.
func (s *Server) logs(w http.ResponseWriter, r *http.Request) {
	k, err := s.kubeFor(r)
	if err != nil {
		fail(w, err)
		return
	}
	q := r.URL.Query()
	tail, _ := strconv.Atoi(q.Get("tail"))
	since, _ := strconv.Atoi(q.Get("since"))
	o := kube.LogOptions{
		Container:    q.Get("container"),
		TailLines:    tail,
		SinceSeconds: since,
		Follow:       q.Get("follow") == "true",
		Previous:     q.Get("previous") == "true",
		Timestamps:   q.Get("timestamps") == "true",
	}
	rc, err := k.Logs(r.Context(), r.PathValue("namespace"), r.PathValue("pod"), o)
	if err != nil {
		fail(w, err)
		return
	}
	defer rc.Close()

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	buf := make([]byte, 32<<10)
	for {
		n, err := rc.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if err != nil {
			return
		}
	}
}

func (s *Server) listForwards(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.fw.List())
}

type forwardRequest struct {
	Project    string `json:"project"`
	Location   string `json:"location"`
	Cluster    string `json:"cluster"`
	Endpoint   string `json:"endpoint"`
	Namespace  string `json:"namespace"`
	Pod        string `json:"pod"`
	RemotePort int    `json:"remotePort"`
	LocalPort  int    `json:"localPort"`
}

func (s *Server) startForward(w http.ResponseWriter, r *http.Request) {
	var req forwardRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		badRequest(w, "invalid JSON body")
		return
	}
	switch {
	case req.Project == "" || req.Location == "" || req.Cluster == "" || req.Namespace == "" || req.Pod == "":
		badRequest(w, "project, location, cluster, namespace and pod are required")
		return
	case req.RemotePort < 1 || req.RemotePort > 65535:
		badRequest(w, "remotePort must be 1-65535")
		return
	case req.LocalPort < 0 || req.LocalPort > 65535:
		badRequest(w, "localPort must be 0-65535 (0 = pick a free port)")
		return
	case !validEndpoint(req.Endpoint):
		badRequest(w, "invalid endpoint mode")
		return
	}

	ref := ClusterRef{Project: req.Project, Location: req.Location, Name: req.Cluster, Endpoint: req.Endpoint}
	k, err := s.b.Kube(r.Context(), ref)
	if err != nil {
		fail(w, err)
		return
	}
	pod, err := k.Pod(r.Context(), req.Namespace, req.Pod)
	if err != nil {
		fail(w, err)
		return
	}
	if pod.Phase != "Running" {
		badRequest(w, "pod is "+pod.Status+", port-forward needs a Running pod")
		return
	}

	// Probe once so RBAC (pods/portforward) and connectivity errors surface now
	// instead of on the first local connection.
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	probe, err := k.DialPod(ctx, req.Namespace, req.Pod, req.RemotePort)
	cancel()
	if err != nil {
		fail(w, err)
		return
	}
	probe.Close()

	ns, podName, port := req.Namespace, req.Pod, req.RemotePort
	info, err := s.fw.Start(kube.ForwardInfo{
		Project: req.Project, Location: req.Location, Cluster: req.Cluster, Endpoint: req.Endpoint,
		Namespace: ns, Pod: podName, RemotePort: port, LocalPort: req.LocalPort,
	}, func(ctx context.Context) (io.ReadWriteCloser, error) {
		return k.DialPod(ctx, ns, podName, port)
	})
	if err != nil {
		writeJSON(w, http.StatusConflict, apiError{Error: err.Error(), Code: "port_in_use"})
		return
	}
	writeJSON(w, http.StatusCreated, info)
}

func (s *Server) stopForward(w http.ResponseWriter, r *http.Request) {
	if err := s.fw.Stop(r.PathValue("id")); err != nil {
		writeJSON(w, http.StatusNotFound, apiError{Error: err.Error(), Code: "not_found"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
