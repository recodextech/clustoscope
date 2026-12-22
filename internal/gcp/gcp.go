// Package gcp lists projects and GKE clusters through the Google REST APIs.
package gcp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/HADLakmal/clustoscope/internal/apierr"
)

// TokenFunc returns a Google OAuth access token.
type TokenFunc func(ctx context.Context) (string, error)

type Project struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Number string `json:"number,omitempty"`
}

type NodePool struct {
	Name        string `json:"name"`
	Status      string `json:"status"`
	Version     string `json:"version"`
	MachineType string `json:"machineType"`
	Spot        bool   `json:"spot"`
	Autoscaling bool   `json:"autoscaling"`
	MinNodes    int    `json:"minNodes"`
	MaxNodes    int    `json:"maxNodes"`
}

type Endpoints struct {
	Public      string `json:"public,omitempty"`
	Private     string `json:"private,omitempty"`
	DNS         string `json:"dns,omitempty"`
	DNSExternal bool   `json:"dnsExternal"`
}

type Cluster struct {
	Project        string            `json:"project"`
	Kind           string            `json:"kind,omitempty"` // "" (GKE) or "k3s"
	Name           string            `json:"name"`
	Location       string            `json:"location"`
	Status         string            `json:"status"`
	StatusMessage  string            `json:"statusMessage,omitempty"`
	MasterVersion  string            `json:"masterVersion"`
	NodeVersion    string            `json:"nodeVersion"`
	NodeCount      int               `json:"nodeCount"`
	Autopilot      bool              `json:"autopilot"`
	ReleaseChannel string            `json:"releaseChannel,omitempty"`
	Endpoints      Endpoints         `json:"endpoints"`
	NodePools      []NodePool        `json:"nodePools"`
	Labels         map[string]string `json:"labels,omitempty"`

	caPEM       []byte
	rawEndpoint string
}

// Resolve picks the control-plane host and CA for an endpoint mode:
// auto, public, private or dns. A nil CA means use the system roots
// (the DNS endpoint has a publicly trusted certificate).
func (c *Cluster) Resolve(mode string) (host string, caPEM []byte, err error) {
	e := c.Endpoints
	switch mode {
	case "", "auto":
		switch {
		case e.Public != "":
			return e.Public, c.caPEM, nil
		case e.DNS != "":
			return e.DNS, nil, nil
		case e.Private != "":
			return e.Private, c.caPEM, nil
		}
	case "public":
		if e.Public != "" {
			return e.Public, c.caPEM, nil
		}
		if c.rawEndpoint != "" {
			// Forced: use the endpoint field as-is.
			return c.rawEndpoint, c.caPEM, nil
		}
	case "private":
		if e.Private != "" {
			return e.Private, c.caPEM, nil
		}
	case "dns":
		if e.DNS != "" {
			return e.DNS, nil, nil
		}
	default:
		return "", nil, fmt.Errorf("unknown endpoint mode %q", mode)
	}
	return "", nil, fmt.Errorf("cluster %s has no %s control-plane endpoint", c.Name, mode)
}

// Client talks to Cloud Resource Manager and the GKE API.
type Client struct {
	http           *http.Client
	token          TokenFunc
	onUnauthorized func()
	fixedProjects  []string

	mu       sync.Mutex
	clusters map[string]*Cluster
}

// New creates a client. If projects is non-empty, project discovery is
// skipped and only those project IDs are offered.
func New(token TokenFunc, onUnauthorized func(), projects []string) *Client {
	return &Client{
		http:           &http.Client{Timeout: 30 * time.Second},
		token:          token,
		onUnauthorized: onUnauthorized,
		fixedProjects:  projects,
		clusters:       map[string]*Cluster{},
	}
}

func (c *Client) getJSON(ctx context.Context, rawURL string, out any) error {
	tok, err := c.token(ctx)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		err := apierr.FromResponse(resp)
		if resp.StatusCode == http.StatusUnauthorized && c.onUnauthorized != nil {
			c.onUnauthorized()
		}
		return err
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// Projects lists active projects the signed-in user can see.
func (c *Client) Projects(ctx context.Context) ([]Project, error) {
	if len(c.fixedProjects) > 0 {
		ps := make([]Project, 0, len(c.fixedProjects))
		for _, id := range c.fixedProjects {
			ps = append(ps, Project{ID: id, Name: id})
		}
		return ps, nil
	}

	all := []Project{} // the UI needs [], not null
	pageToken := ""
	for page := 0; page < 20; page++ {
		q := url.Values{"filter": {"lifecycleState:ACTIVE"}, "pageSize": {"500"}}
		if pageToken != "" {
			q.Set("pageToken", pageToken)
		}
		var resp struct {
			Projects []struct {
				ProjectID     string `json:"projectId"`
				Name          string `json:"name"`
				ProjectNumber string `json:"projectNumber"`
			} `json:"projects"`
			NextPageToken string `json:"nextPageToken"`
		}
		if err := c.getJSON(ctx, "https://cloudresourcemanager.googleapis.com/v1/projects?"+q.Encode(), &resp); err != nil {
			return nil, err
		}
		for _, p := range resp.Projects {
			all = append(all, Project{ID: p.ProjectID, Name: p.Name, Number: p.ProjectNumber})
		}
		if resp.NextPageToken == "" {
			break
		}
		pageToken = resp.NextPageToken
	}
	sort.Slice(all, func(i, j int) bool { return all[i].ID < all[j].ID })
	return all, nil
}

// Clusters lists GKE clusters in every location of a project.
func (c *Client) Clusters(ctx context.Context, project string) ([]Cluster, error) {
	var resp struct {
		Clusters     []rawCluster `json:"clusters"`
		MissingZones []string     `json:"missingZones"`
	}
	u := fmt.Sprintf("https://container.googleapis.com/v1/projects/%s/locations/-/clusters", url.PathEscape(project))
	if err := c.getJSON(ctx, u, &resp); err != nil {
		return nil, err
	}
	out := make([]Cluster, 0, len(resp.Clusters))
	c.mu.Lock()
	for _, rc := range resp.Clusters {
		cl := rc.toCluster(project)
		c.clusters[key(project, cl.Location, cl.Name)] = cl
		out = append(out, *cl)
	}
	c.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// Cluster returns one cluster, from cache if it was listed recently.
func (c *Client) Cluster(ctx context.Context, project, location, name string) (*Cluster, error) {
	c.mu.Lock()
	cl, ok := c.clusters[key(project, location, name)]
	c.mu.Unlock()
	if ok {
		return cl, nil
	}
	var rc rawCluster
	u := fmt.Sprintf("https://container.googleapis.com/v1/projects/%s/locations/%s/clusters/%s",
		url.PathEscape(project), url.PathEscape(location), url.PathEscape(name))
	if err := c.getJSON(ctx, u, &rc); err != nil {
		return nil, err
	}
	cl = rc.toCluster(project)
	c.mu.Lock()
	c.clusters[key(project, location, name)] = cl
	c.mu.Unlock()
	return cl, nil
}

func key(p, l, n string) string { return p + "/" + l + "/" + n }

// rawCluster mirrors the parts of the GKE v1 Cluster resource we use.
type rawCluster struct {
	Name                 string `json:"name"`
	Location             string `json:"location"`
	Status               string `json:"status"`
	StatusMessage        string `json:"statusMessage"`
	CurrentMasterVersion string `json:"currentMasterVersion"`
	CurrentNodeVersion   string `json:"currentNodeVersion"`
	CurrentNodeCount     int    `json:"currentNodeCount"`
	Endpoint             string `json:"endpoint"`
	MasterAuth           struct {
		ClusterCaCertificate string `json:"clusterCaCertificate"`
	} `json:"masterAuth"`
	PrivateClusterConfig *struct {
		EnablePrivateEndpoint bool   `json:"enablePrivateEndpoint"`
		PrivateEndpoint       string `json:"privateEndpoint"`
		PublicEndpoint        string `json:"publicEndpoint"`
	} `json:"privateClusterConfig"`
	ControlPlaneEndpointsConfig *struct {
		DNSEndpointConfig *struct {
			Endpoint             string `json:"endpoint"`
			AllowExternalTraffic bool   `json:"allowExternalTraffic"`
		} `json:"dnsEndpointConfig"`
		IPEndpointsConfig *struct {
			Enabled              bool   `json:"enabled"`
			EnablePublicEndpoint bool   `json:"enablePublicEndpoint"`
			PublicEndpoint       string `json:"publicEndpoint"`
			PrivateEndpoint      string `json:"privateEndpoint"`
		} `json:"ipEndpointsConfig"`
	} `json:"controlPlaneEndpointsConfig"`
	NodePools []struct {
		Name    string `json:"name"`
		Status  string `json:"status"`
		Version string `json:"version"`
		Config  struct {
			MachineType string `json:"machineType"`
			Spot        bool   `json:"spot"`
			Preemptible bool   `json:"preemptible"`
		} `json:"config"`
		Autoscaling *struct {
			Enabled           bool `json:"enabled"`
			MinNodeCount      int  `json:"minNodeCount"`
			MaxNodeCount      int  `json:"maxNodeCount"`
			TotalMinNodeCount int  `json:"totalMinNodeCount"`
			TotalMaxNodeCount int  `json:"totalMaxNodeCount"`
		} `json:"autoscaling"`
	} `json:"nodePools"`
	Autopilot *struct {
		Enabled bool `json:"enabled"`
	} `json:"autopilot"`
	ReleaseChannel *struct {
		Channel string `json:"channel"`
	} `json:"releaseChannel"`
	ResourceLabels map[string]string `json:"resourceLabels"`
}

func (rc rawCluster) toCluster(project string) *Cluster {
	cl := &Cluster{
		Project:       project,
		Name:          rc.Name,
		Location:      rc.Location,
		Status:        rc.Status,
		StatusMessage: rc.StatusMessage,
		MasterVersion: rc.CurrentMasterVersion,
		NodeVersion:   rc.CurrentNodeVersion,
		NodeCount:     rc.CurrentNodeCount,
		Labels:        rc.ResourceLabels,
		rawEndpoint:   rc.Endpoint,
	}
	if rc.Autopilot != nil {
		cl.Autopilot = rc.Autopilot.Enabled
	}
	if rc.ReleaseChannel != nil {
		cl.ReleaseChannel = strings.ToLower(rc.ReleaseChannel.Channel)
	}
	if ca, err := base64.StdEncoding.DecodeString(rc.MasterAuth.ClusterCaCertificate); err == nil && len(ca) > 0 {
		cl.caPEM = ca
	}

	pub, priv := rc.Endpoint, ""
	if p := rc.PrivateClusterConfig; p != nil {
		priv = p.PrivateEndpoint
		if p.PublicEndpoint != "" {
			pub = p.PublicEndpoint
		}
		if p.EnablePrivateEndpoint {
			pub = ""
		}
	}
	if cp := rc.ControlPlaneEndpointsConfig; cp != nil {
		if ip := cp.IPEndpointsConfig; ip != nil {
			if ip.PrivateEndpoint != "" {
				priv = ip.PrivateEndpoint
			}
			if ip.PublicEndpoint != "" {
				pub = ip.PublicEndpoint
			}
			if !ip.Enabled || !ip.EnablePublicEndpoint {
				pub = ""
			}
		}
		if d := cp.DNSEndpointConfig; d != nil {
			cl.Endpoints.DNS = d.Endpoint
			cl.Endpoints.DNSExternal = d.AllowExternalTraffic
		}
	}
	if pub == priv {
		// Private-only clusters report the private IP in `endpoint`.
		pub = ""
	}
	cl.Endpoints.Public, cl.Endpoints.Private = pub, priv

	for _, np := range rc.NodePools {
		n := NodePool{
			Name:        np.Name,
			Status:      np.Status,
			Version:     np.Version,
			MachineType: np.Config.MachineType,
			Spot:        np.Config.Spot || np.Config.Preemptible,
		}
		if a := np.Autoscaling; a != nil && a.Enabled {
			n.Autoscaling = true
			n.MinNodes, n.MaxNodes = a.MinNodeCount, a.MaxNodeCount
			if a.TotalMaxNodeCount > 0 {
				n.MinNodes, n.MaxNodes = a.TotalMinNodeCount, a.TotalMaxNodeCount
			}
		}
		cl.NodePools = append(cl.NodePools, n)
	}
	return cl
}
