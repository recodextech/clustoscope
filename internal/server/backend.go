package server

import (
	"context"
	"errors"
	"io"
	"log"
	"slices"
	"sync"

	"github.com/HADLakmal/clustoscope/internal/apierr"
	"github.com/HADLakmal/clustoscope/internal/auth"
	"github.com/HADLakmal/clustoscope/internal/gcp"
	"github.com/HADLakmal/clustoscope/internal/k3s"
	"github.com/HADLakmal/clustoscope/internal/kube"
)

// ClusterRef identifies a cluster and which control-plane endpoint to use.
// For k3s on a VM, Location is the zone, Name the VM, and Endpoint is ignored.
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
	k3s       *k3s.Manager
	defaultEP string

	mu      sync.Mutex
	clients map[string]*kube.Client
}

// NewRealBackend wires gcloud auth, the GKE API, k3s VMs and per-cluster clients.
func NewRealBackend(a *auth.Manager, g *gcp.Client, k *k3s.Manager, defaultEndpoint string) Backend {
	return &realBackend{auth: a, gcp: g, k3s: k, defaultEP: defaultEndpoint, clients: map[string]*kube.Client{}}
}

func (b *realBackend) AuthStatus(ctx context.Context) auth.Status { return b.auth.Status(ctx) }
func (b *realBackend) StartLogin() error                          { return b.auth.StartLogin() }
func (b *realBackend) CancelLogin()                               { b.auth.CancelLogin() }

func (b *realBackend) Projects(ctx context.Context) ([]gcp.Project, error) {
	ps, err := b.gcp.Projects(ctx)
	extra := b.k3s.Projects()
	if err != nil {
		if errors.Is(err, apierr.ErrAuth) || len(extra) == 0 {
			return nil, err
		}
		log.Printf("listing projects: %v", err) // still show the k3s ones
	}
	for _, id := range extra {
		if !slices.ContainsFunc(ps, func(p gcp.Project) bool { return p.ID == id }) {
			ps = append(ps, gcp.Project{ID: id, Name: id})
		}
	}
	return ps, nil
}

func (b *realBackend) Clusters(ctx context.Context, project string) ([]gcp.Cluster, error) {
	cs, err := b.gcp.Clusters(ctx, project)
	vms := b.k3s.VMs(project)
	if err != nil {
		// A project without GKE has its API turned off. Still show the k3s VMs.
		if errors.Is(err, apierr.ErrAuth) || len(vms) == 0 {
			return nil, err
		}
		log.Printf("listing GKE clusters in %s: %v", project, err)
	}
	for _, vm := range vms {
		cs = append(cs, gcp.Cluster{Project: vm.Project, Kind: "k3s", Location: vm.Zone, Name: vm.Name, Status: "RUNNING"})
	}
	return cs, nil
}

func (b *realBackend) Kube(ctx context.Context, ref ClusterRef) (Kube, error) {
	if c, ok, err := b.k3s.Client(ctx, ref.Project, ref.Location, ref.Name); ok {
		if err != nil {
			return nil, err
		}
		return c, nil
	}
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
