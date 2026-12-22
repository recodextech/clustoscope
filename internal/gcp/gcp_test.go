package gcp

import (
	"encoding/json"
	"testing"
)

func parse(t *testing.T, js string) *Cluster {
	t.Helper()
	var rc rawCluster
	if err := json.Unmarshal([]byte(js), &rc); err != nil {
		t.Fatal(err)
	}
	return rc.toCluster("p")
}

func TestResolveEndpoints(t *testing.T) {
	// Public cluster.
	c := parse(t, `{"name":"a","location":"l","endpoint":"34.1.1.1","masterAuth":{"clusterCaCertificate":"LS0tLS1CRUdJTg=="}}`)
	if h, ca, err := c.Resolve("auto"); err != nil || h != "34.1.1.1" || ca == nil {
		t.Fatalf("public auto: %q %v %v", h, ca, err)
	}
	if _, _, err := c.Resolve("dns"); err == nil {
		t.Fatal("want error for missing dns endpoint")
	}

	// Private-endpoint-only cluster with DNS endpoint: auto picks DNS, no custom CA.
	c = parse(t, `{"name":"b","location":"l","endpoint":"10.0.0.2",
	  "privateClusterConfig":{"enablePrivateEndpoint":true,"privateEndpoint":"10.0.0.2","publicEndpoint":"34.2.2.2"},
	  "controlPlaneEndpointsConfig":{"dnsEndpointConfig":{"endpoint":"gke-x.us-central1.gke.goog","allowExternalTraffic":true},
	    "ipEndpointsConfig":{"enabled":true,"privateEndpoint":"10.0.0.2","publicEndpoint":"34.2.2.2"}}}`)
	if c.Endpoints.Public != "" || c.Endpoints.Private != "10.0.0.2" {
		t.Fatalf("endpoints %+v", c.Endpoints)
	}
	if h, ca, err := c.Resolve("auto"); err != nil || h != "gke-x.us-central1.gke.goog" || ca != nil {
		t.Fatalf("private auto: %q %v %v", h, ca, err)
	}
	if h, _, _ := c.Resolve("private"); h != "10.0.0.2" {
		t.Fatalf("private: %q", h)
	}
}
