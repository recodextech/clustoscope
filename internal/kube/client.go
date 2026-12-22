// Package kube is a small Kubernetes API client covering what Clustoscope needs:
// namespaces, pods, events, log streaming and port-forwarding.
package kube

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/HADLakmal/clustoscope/internal/apierr"
)

// TokenFunc returns a bearer token for the API server.
type TokenFunc func(ctx context.Context) (string, error)

// Client talks to one cluster's API server.
type Client struct {
	host           string // host[:port], no scheme
	tlsConf        *tls.Config
	http           *http.Client
	token          TokenFunc
	onUnauthorized func()
}

// New creates a client for host. caPEM may be nil to use the system roots.
func New(host string, caPEM []byte, token TokenFunc, onUnauthorized func()) (*Client, error) {
	tlsConf := &tls.Config{MinVersion: tls.VersionTLS12}
	if len(caPEM) > 0 {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(caPEM) {
			return nil, errors.New("cluster CA certificate is not valid PEM")
		}
		tlsConf.RootCAs = pool
	}
	tr := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSClientConfig:       tlsConf,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 60 * time.Second,
		IdleConnTimeout:       90 * time.Second,
		MaxIdleConnsPerHost:   8,
		ForceAttemptHTTP2:     true,
	}
	return &Client{
		host:           host,
		tlsConf:        tlsConf,
		http:           &http.Client{Transport: tr}, // no overall timeout: log streams are long-lived
		token:          token,
		onUnauthorized: onUnauthorized,
	}, nil
}

func (c *Client) do(ctx context.Context, path string, q url.Values) (*http.Response, error) {
	tok, err := c.token(ctx)
	if err != nil {
		return nil, err
	}
	u := "https://" + c.host + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("cannot reach control plane %s: %w", c.host, err)
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusUnauthorized && c.onUnauthorized != nil {
			c.onUnauthorized()
		}
		return nil, apierr.FromResponse(resp)
	}
	return resp, nil
}

func (c *Client) getJSON(ctx context.Context, path string, q url.Values, out any) error {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	resp, err := c.do(ctx, path, q)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return json.NewDecoder(resp.Body).Decode(out)
}

// ---- API types (subset of core/v1) ---------------------------------------

type objectMeta struct {
	Name              string            `json:"name"`
	Namespace         string            `json:"namespace"`
	UID               string            `json:"uid"`
	Labels            map[string]string `json:"labels"`
	Annotations       map[string]string `json:"annotations"`
	CreationTimestamp time.Time         `json:"creationTimestamp"`
	DeletionTimestamp *time.Time        `json:"deletionTimestamp"`
	OwnerReferences   []struct {
		Kind string `json:"kind"`
		Name string `json:"name"`
	} `json:"ownerReferences"`
}

type apiContainer struct {
	Name  string `json:"name"`
	Image string `json:"image"`
	Ports []struct {
		Name          string `json:"name"`
		ContainerPort int    `json:"containerPort"`
		Protocol      string `json:"protocol"`
	} `json:"ports"`
	Resources struct {
		Requests map[string]string `json:"requests"`
		Limits   map[string]string `json:"limits"`
	} `json:"resources"`
}

type containerState struct {
	Waiting *struct {
		Reason  string `json:"reason"`
		Message string `json:"message"`
	} `json:"waiting"`
	Running *struct {
		StartedAt time.Time `json:"startedAt"`
	} `json:"running"`
	Terminated *struct {
		Reason   string `json:"reason"`
		Message  string `json:"message"`
		ExitCode int    `json:"exitCode"`
		Signal   int    `json:"signal"`
	} `json:"terminated"`
}

type apiContainerStatus struct {
	Name         string         `json:"name"`
	Ready        bool           `json:"ready"`
	RestartCount int            `json:"restartCount"`
	Image        string         `json:"image"`
	State        containerState `json:"state"`
	LastState    containerState `json:"lastState"`
}

type apiPod struct {
	Metadata objectMeta `json:"metadata"`
	Spec     struct {
		NodeName           string         `json:"nodeName"`
		ServiceAccountName string         `json:"serviceAccountName"`
		Containers         []apiContainer `json:"containers"`
		InitContainers     []apiContainer `json:"initContainers"`
	} `json:"spec"`
	Status struct {
		Phase      string     `json:"phase"`
		Reason     string     `json:"reason"`
		Message    string     `json:"message"`
		PodIP      string     `json:"podIP"`
		HostIP     string     `json:"hostIP"`
		QOSClass   string     `json:"qosClass"`
		StartTime  *time.Time `json:"startTime"`
		Conditions []struct {
			Type    string `json:"type"`
			Status  string `json:"status"`
			Reason  string `json:"reason"`
			Message string `json:"message"`
		} `json:"conditions"`
		ContainerStatuses     []apiContainerStatus `json:"containerStatuses"`
		InitContainerStatuses []apiContainerStatus `json:"initContainerStatuses"`
	} `json:"status"`
}

// ---- view models -----------------------------------------------------------

type Port struct {
	Name     string `json:"name,omitempty"`
	Port     int    `json:"port"`
	Protocol string `json:"protocol"`
}

type ContainerInfo struct {
	Name          string            `json:"name"`
	Image         string            `json:"image"`
	Ready         bool              `json:"ready"`
	Restarts      int               `json:"restarts"`
	State         string            `json:"state"`
	StateDetail   string            `json:"stateDetail,omitempty"`
	LastState     string            `json:"lastState,omitempty"`
	Ports         []Port            `json:"ports"`
	Requests      map[string]string `json:"requests,omitempty"`
	Limits        map[string]string `json:"limits,omitempty"`
	HasPrevious   bool              `json:"hasPrevious"`
	InitContainer bool              `json:"init,omitempty"`
}

type PodSummary struct {
	Name       string            `json:"name"`
	Namespace  string            `json:"namespace"`
	Status     string            `json:"status"`
	Phase      string            `json:"phase"`
	Ready      string            `json:"ready"`
	Restarts   int               `json:"restarts"`
	CreatedAt  time.Time         `json:"createdAt"`
	Node       string            `json:"node"`
	IP         string            `json:"ip"`
	Labels     map[string]string `json:"labels"`
	Owner      string            `json:"owner,omitempty"`
	Containers []ContainerInfo   `json:"containers"`
}

type Condition struct {
	Type    string `json:"type"`
	Status  string `json:"status"`
	Reason  string `json:"reason,omitempty"`
	Message string `json:"message,omitempty"`
}

type Event struct {
	Type    string    `json:"type"`
	Reason  string    `json:"reason"`
	Message string    `json:"message"`
	Count   int       `json:"count"`
	Last    time.Time `json:"last"`
	Source  string    `json:"source,omitempty"`
}

type PodDetail struct {
	PodSummary
	Annotations    map[string]string `json:"annotations"`
	HostIP         string            `json:"hostIP"`
	QOSClass       string            `json:"qosClass"`
	ServiceAccount string            `json:"serviceAccount"`
	Message        string            `json:"message,omitempty"`
	StartTime      *time.Time        `json:"startTime,omitempty"`
	Conditions     []Condition       `json:"conditions"`
	InitContainers []ContainerInfo   `json:"initContainers"`
	Events         []Event           `json:"events"`
	EventsError    string            `json:"eventsError,omitempty"`
}

func stateString(s containerState) (string, string) {
	switch {
	case s.Waiting != nil:
		return "Waiting", strings.TrimSpace(s.Waiting.Reason + " " + s.Waiting.Message)
	case s.Running != nil:
		return "Running", "since " + s.Running.StartedAt.Format(time.RFC3339)
	case s.Terminated != nil:
		r := s.Terminated.Reason
		if r == "" {
			r = "exit " + strconv.Itoa(s.Terminated.ExitCode)
		}
		return "Terminated", fmt.Sprintf("%s (exit %d) %s", r, s.Terminated.ExitCode, s.Terminated.Message)
	}
	return "", ""
}

func containerInfos(specs []apiContainer, statuses []apiContainerStatus, init bool) []ContainerInfo {
	byName := map[string]apiContainerStatus{}
	for _, s := range statuses {
		byName[s.Name] = s
	}
	out := make([]ContainerInfo, 0, len(specs))
	for _, sp := range specs {
		ci := ContainerInfo{Name: sp.Name, Image: sp.Image, State: "Waiting", InitContainer: init,
			Requests: sp.Resources.Requests, Limits: sp.Resources.Limits, Ports: []Port{}}
		for _, p := range sp.Ports {
			proto := p.Protocol
			if proto == "" {
				proto = "TCP"
			}
			ci.Ports = append(ci.Ports, Port{Name: p.Name, Port: p.ContainerPort, Protocol: proto})
		}
		if st, ok := byName[sp.Name]; ok {
			ci.Ready, ci.Restarts = st.Ready, st.RestartCount
			ci.State, ci.StateDetail = stateString(st.State)
			ls, ld := stateString(st.LastState)
			if ls != "" {
				ci.LastState = strings.TrimSpace(ls + ": " + ld)
				ci.HasPrevious = st.LastState.Terminated != nil
			}
		}
		out = append(out, ci)
	}
	return out
}

// podStatus reproduces the STATUS column of `kubectl get pods`.
func podStatus(p *apiPod) string {
	reason := p.Status.Phase
	if p.Status.Reason != "" {
		reason = p.Status.Reason
	}
	initializing := false
	for i, cs := range p.Status.InitContainerStatuses {
		switch {
		case cs.State.Terminated != nil && cs.State.Terminated.ExitCode == 0:
			continue
		case cs.State.Terminated != nil:
			if cs.State.Terminated.Reason != "" {
				reason = "Init:" + cs.State.Terminated.Reason
			} else {
				reason = fmt.Sprintf("Init:ExitCode:%d", cs.State.Terminated.ExitCode)
			}
		case cs.State.Waiting != nil && cs.State.Waiting.Reason != "" && cs.State.Waiting.Reason != "PodInitializing":
			reason = "Init:" + cs.State.Waiting.Reason
		default:
			reason = fmt.Sprintf("Init:%d/%d", i, len(p.Spec.InitContainers))
		}
		initializing = true
		break
	}
	if !initializing {
		hasRunning := false
		for i := len(p.Status.ContainerStatuses) - 1; i >= 0; i-- {
			cs := p.Status.ContainerStatuses[i]
			switch {
			case cs.State.Waiting != nil && cs.State.Waiting.Reason != "":
				reason = cs.State.Waiting.Reason
			case cs.State.Terminated != nil && cs.State.Terminated.Reason != "":
				reason = cs.State.Terminated.Reason
			case cs.State.Terminated != nil:
				reason = fmt.Sprintf("ExitCode:%d", cs.State.Terminated.ExitCode)
			case cs.Ready && cs.State.Running != nil:
				hasRunning = true
			}
		}
		if reason == "Completed" && hasRunning {
			reason = "Running"
		}
	}
	if p.Metadata.DeletionTimestamp != nil {
		reason = "Terminating"
	}
	return reason
}

func summarize(p *apiPod) PodSummary {
	ready, restarts := 0, 0
	for _, cs := range p.Status.ContainerStatuses {
		if cs.Ready {
			ready++
		}
		restarts += cs.RestartCount
	}
	s := PodSummary{
		Name:       p.Metadata.Name,
		Namespace:  p.Metadata.Namespace,
		Status:     podStatus(p),
		Phase:      p.Status.Phase,
		Ready:      fmt.Sprintf("%d/%d", ready, len(p.Spec.Containers)),
		Restarts:   restarts,
		CreatedAt:  p.Metadata.CreationTimestamp,
		Node:       p.Spec.NodeName,
		IP:         p.Status.PodIP,
		Labels:     p.Metadata.Labels,
		Containers: containerInfos(p.Spec.Containers, p.Status.ContainerStatuses, false),
	}
	if s.Labels == nil {
		s.Labels = map[string]string{}
	}
	if len(p.Metadata.OwnerReferences) > 0 {
		o := p.Metadata.OwnerReferences[0]
		s.Owner = o.Kind + "/" + o.Name
	}
	return s
}

// ---- API calls -------------------------------------------------------------

// Namespaces lists namespace names.
func (c *Client) Namespaces(ctx context.Context) ([]string, error) {
	var list struct {
		Items []struct {
			Metadata objectMeta `json:"metadata"`
		} `json:"items"`
	}
	if err := c.getJSON(ctx, "/api/v1/namespaces", nil, &list); err != nil {
		return nil, err
	}
	out := make([]string, 0, len(list.Items))
	for _, it := range list.Items {
		out = append(out, it.Metadata.Name)
	}
	sort.Strings(out)
	return out, nil
}

// Pods lists pods in a namespace ("" for all) filtered by a label selector.
func (c *Client) Pods(ctx context.Context, namespace, labelSelector string) ([]PodSummary, error) {
	path := "/api/v1/pods"
	if namespace != "" {
		path = "/api/v1/namespaces/" + url.PathEscape(namespace) + "/pods"
	}
	q := url.Values{}
	if labelSelector != "" {
		q.Set("labelSelector", labelSelector)
	}
	var list struct {
		Items []apiPod `json:"items"`
	}
	if err := c.getJSON(ctx, path, q, &list); err != nil {
		return nil, err
	}
	out := make([]PodSummary, 0, len(list.Items))
	for i := range list.Items {
		out = append(out, summarize(&list.Items[i]))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Namespace != out[j].Namespace {
			return out[i].Namespace < out[j].Namespace
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

// Pod returns one pod with its events.
func (c *Client) Pod(ctx context.Context, namespace, name string) (*PodDetail, error) {
	var p apiPod
	path := "/api/v1/namespaces/" + url.PathEscape(namespace) + "/pods/" + url.PathEscape(name)
	if err := c.getJSON(ctx, path, nil, &p); err != nil {
		return nil, err
	}
	d := &PodDetail{
		PodSummary:     summarize(&p),
		Annotations:    p.Metadata.Annotations,
		HostIP:         p.Status.HostIP,
		QOSClass:       p.Status.QOSClass,
		ServiceAccount: p.Spec.ServiceAccountName,
		Message:        strings.TrimSpace(p.Status.Reason + " " + p.Status.Message),
		StartTime:      p.Status.StartTime,
		InitContainers: containerInfos(p.Spec.InitContainers, p.Status.InitContainerStatuses, true),
		Conditions:     []Condition{},
		Events:         []Event{},
	}
	if d.Annotations == nil {
		d.Annotations = map[string]string{}
	}
	for _, cd := range p.Status.Conditions {
		d.Conditions = append(d.Conditions, Condition(cd))
	}
	ev, err := c.podEvents(ctx, namespace, name)
	if err != nil {
		d.EventsError = err.Error()
	} else {
		d.Events = ev
	}
	return d, nil
}

func (c *Client) podEvents(ctx context.Context, namespace, name string) ([]Event, error) {
	q := url.Values{"fieldSelector": {"involvedObject.kind=Pod,involvedObject.name=" + name}}
	var list struct {
		Items []struct {
			Type           string     `json:"type"`
			Reason         string     `json:"reason"`
			Message        string     `json:"message"`
			Count          int        `json:"count"`
			FirstTimestamp *time.Time `json:"firstTimestamp"`
			LastTimestamp  *time.Time `json:"lastTimestamp"`
			EventTime      *time.Time `json:"eventTime"`
			Source         struct {
				Component string `json:"component"`
			} `json:"source"`
			ReportingController string `json:"reportingComponent"`
		} `json:"items"`
	}
	if err := c.getJSON(ctx, "/api/v1/namespaces/"+url.PathEscape(namespace)+"/events", q, &list); err != nil {
		return nil, err
	}
	out := make([]Event, 0, len(list.Items))
	for _, it := range list.Items {
		e := Event{Type: it.Type, Reason: it.Reason, Message: it.Message, Count: it.Count, Source: it.Source.Component}
		if e.Source == "" {
			e.Source = it.ReportingController
		}
		switch {
		case it.LastTimestamp != nil:
			e.Last = *it.LastTimestamp
		case it.EventTime != nil:
			e.Last = *it.EventTime
		case it.FirstTimestamp != nil:
			e.Last = *it.FirstTimestamp
		}
		if e.Count == 0 {
			e.Count = 1
		}
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Last.After(out[j].Last) })
	return out, nil
}

// LogOptions mirrors the useful parts of `kubectl logs`.
type LogOptions struct {
	Container    string
	TailLines    int
	SinceSeconds int
	Follow       bool
	Previous     bool
	Timestamps   bool
}

// Logs opens a log stream. The caller must close it; cancelling ctx ends it.
func (c *Client) Logs(ctx context.Context, namespace, pod string, o LogOptions) (io.ReadCloser, error) {
	q := url.Values{}
	if o.Container != "" {
		q.Set("container", o.Container)
	}
	if o.TailLines > 0 {
		q.Set("tailLines", strconv.Itoa(o.TailLines))
	}
	if o.SinceSeconds > 0 {
		q.Set("sinceSeconds", strconv.Itoa(o.SinceSeconds))
	}
	if o.Follow {
		q.Set("follow", "true")
	}
	if o.Previous {
		q.Set("previous", "true")
	}
	if o.Timestamps {
		q.Set("timestamps", "true")
	}
	path := "/api/v1/namespaces/" + url.PathEscape(namespace) + "/pods/" + url.PathEscape(pod) + "/log"
	resp, err := c.do(ctx, path, q)
	if err != nil {
		return nil, err
	}
	return resp.Body, nil
}

// DialPod opens a byte stream to a port inside the pod, tunnelled through
// the API server (the same path `kubectl port-forward` uses).
func (c *Client) DialPod(ctx context.Context, namespace, pod string, port int) (io.ReadWriteCloser, error) {
	tok, err := c.token(ctx)
	if err != nil {
		return nil, err
	}
	u := fmt.Sprintf("wss://%s/api/v1/namespaces/%s/pods/%s/portforward?ports=%d",
		c.host, url.PathEscape(namespace), url.PathEscape(pod), port)
	h := http.Header{"Authorization": {"Bearer " + tok}}
	ws, err := DialWebSocket(ctx, u, h, c.tlsConf, []string{"v4.channel.k8s.io"})
	if err != nil {
		if errors.Is(err, apierr.ErrAuth) && c.onUnauthorized != nil {
			c.onUnauthorized()
		}
		return nil, err
	}
	return &pfStream{ws: ws}, nil
}

// pfStream speaks the v4.channel.k8s.io protocol for a single port:
// every message starts with a channel byte (0 = data, 1 = error), and the
// first message on each channel carries the 2-byte port number.
type pfStream struct {
	ws   *WSConn
	buf  []byte
	seen [2]bool
}

func (s *pfStream) Read(p []byte) (int, error) {
	for len(s.buf) == 0 {
		op, data, err := s.ws.ReadMessage()
		if err != nil {
			return 0, err
		}
		if op != opBinary || len(data) == 0 {
			continue
		}
		ch, payload := data[0], data[1:]
		if ch < 2 && !s.seen[ch] {
			s.seen[ch] = true
			if len(payload) >= 2 {
				payload = payload[2:]
			} else {
				payload = nil
			}
		}
		switch ch {
		case 0:
			s.buf = payload
		case 1:
			if msg := strings.TrimSpace(string(payload)); msg != "" {
				return 0, fmt.Errorf("pod port-forward error: %s", msg)
			}
		}
	}
	n := copy(p, s.buf)
	s.buf = s.buf[n:]
	return n, nil
}

func (s *pfStream) Write(p []byte) (int, error) {
	const chunk = 32 << 10
	written := 0
	for len(p) > 0 {
		n := len(p)
		if n > chunk {
			n = chunk
		}
		frame := make([]byte, 1+n)
		copy(frame[1:], p[:n]) // frame[0] = 0: data channel
		if err := s.ws.WriteMessage(opBinary, frame); err != nil {
			return written, err
		}
		written += n
		p = p[n:]
	}
	return written, nil
}

func (s *pfStream) Close() error { return s.ws.Close() }
