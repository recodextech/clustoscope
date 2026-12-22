package server

import (
	"context"
	"io"
	"sync"

	"github.com/HADLakmal/clustoscope/internal/auth"
	"github.com/HADLakmal/clustoscope/internal/gcp"
	"github.com/HADLakmal/clustoscope/internal/kube"
)

// ClusterRef identifies a GKE cluster and which control-plane endpoint to use.
type ClusterRef struct {
	Project  string
	Location string
	Name     string
	Endpoint string // auto | public | private | dns
}

func (r ClusterRef) key() string {
	return r.Project + "/" + r.Location + "/" + r.Name + "|" + r.Endpoint
}

// Backend is everything the HTTP layer needs. The real implementation uses
// gcloud + Google APIs; the demo implementation serves canned data.
type Backend interface {
	AuthStatus(ctx context.Context) auth.Status
	StartLogin() error
	CancelLogin()
	Projects(ctx context.Context) ([]gcp.Project, error)
	Clusters(ctx context.Context, project string) ([]gcp.Cluster, error)
	Kube(ctx context.Context, ref ClusterRef) (Kube, error)
}

// Kube is the per-cluster API surface. *kube.Client implements it.
type Kube interface {
	Namespaces(ctx context.Context) ([]string, error)
	Pods(ctx context.Context, namespace, labelSelector string) ([]kube.PodSummary, error)
	Pod(ctx context.Context, namespace, name string) (*kube.PodDetail, error)
	Logs(ctx context.Context, namespace, pod string, o kube.LogOptions) (io.ReadCloser, error)
	DialPod(ctx context.Context, namespace, pod string, port int) (io.ReadWriteCloser, error)
}

type realBackend struct {
	auth      *auth.Manager
	gcp       *gcp.Client
	defaultEP string

	mu      sync.Mutex
	clients map[string]*kube.Client
}

// NewRealBackend wires gcloud auth, the GKE API and per-cluster clients.
func NewRealBackend(a *auth.Manager, g *gcp.Client, defaultEndpoint string) Backend {
	return &realBackend{auth: a, gcp: g, defaultEP: defaultEndpoint, clients: map[string]*kube.Client{}}
}

func (b *realBackend) AuthStatus(ctx context.Context) auth.Status { return b.auth.Status(ctx) }
func (b *realBackend) StartLogin() error                          { return b.auth.StartLogin() }
func (b *realBackend) CancelLogin()                               { b.auth.CancelLogin() }

func (b *realBackend) Projects(ctx context.Context) ([]gcp.Project, error) {
	return b.gcp.Projects(ctx)
}

func (b *realBackend) Clusters(ctx context.Context, project string) ([]gcp.Cluster, error) {
	return b.gcp.Clusters(ctx, project)
}

func (b *realBackend) Kube(ctx context.Context, ref ClusterRef) (Kube, error) {
	if ref.Endpoint == "" {
		ref.Endpoint = b.defaultEP
	}
	b.mu.Lock()
	c, ok := b.clients[ref.key()]
	b.mu.Unlock()
	if ok {
		return c, nil
	}
	cl, err := b.gcp.Cluster(ctx, ref.Project, ref.Location, ref.Name)
	if err != nil {
		return nil, err
	}
	host, ca, err := cl.Resolve(ref.Endpoint)
	if err != nil {
		return nil, err
	}
	c, err = kube.New(host, ca, b.auth.Token, b.auth.Invalidate)
	if err != nil {
		return nil, err
	}
	b.mu.Lock()
	b.clients[ref.key()] = c
	b.mu.Unlock()
	return c, nil
}
