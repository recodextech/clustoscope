package kube

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/HADLakmal/clustoscope/internal/apierr"
)

const podJSON = `{"items":[{
 "metadata":{"name":"api-7d9","namespace":"default","labels":{"app":"api","tier":"web"},
   "creationTimestamp":"2026-12-01T10:00:00Z","ownerReferences":[{"kind":"ReplicaSet","name":"api-7d"}]},
 "spec":{"nodeName":"node-1","containers":[{"name":"api","image":"api:1","ports":[{"containerPort":8080}]}]},
 "status":{"phase":"Running","podIP":"10.0.0.5","containerStatuses":[
   {"name":"api","ready":false,"restartCount":4,"state":{"waiting":{"reason":"CrashLoopBackOff"}},
    "lastState":{"terminated":{"exitCode":1,"reason":"Error"}}}]}}]}`

// fakeAPIServer emulates the handful of Kubernetes endpoints Clustoscope uses,
// including the v4.channel.k8s.io port-forward WebSocket (echo, upper-cased).
func fakeAPIServer(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	auth := func(w http.ResponseWriter, r *http.Request) bool {
		if r.Header.Get("Authorization") != "Bearer good" {
			w.WriteHeader(http.StatusUnauthorized)
			io.WriteString(w, `{"kind":"Status","message":"Unauthorized"}`)
			return false
		}
		return true
	}
	mux.HandleFunc("/api/v1/namespaces/default/pods", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r) {
			return
		}
		if sel := r.URL.Query().Get("labelSelector"); sel != "" && sel != "app=api" {
			io.WriteString(w, `{"items":[]}`)
			return
		}
		io.WriteString(w, podJSON)
	})
	mux.HandleFunc("/api/v1/namespaces/default/pods/api-7d9/log", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r) {
			return
		}
		fmt.Fprintf(w, "line1 container=%s\nline2 tail=%s\n", r.URL.Query().Get("container"), r.URL.Query().Get("tailLines"))
	})
	mux.HandleFunc("/api/v1/namespaces/default/pods/api-7d9/portforward", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r) {
			return
		}
		if !strings.Contains(r.Header.Get("Sec-WebSocket-Protocol"), "v4.channel.k8s.io") {
			http.Error(w, "bad protocol", http.StatusBadRequest)
			return
		}
		port := r.URL.Query().Get("ports")
		conn, brw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Errorf("hijack: %v", err)
			return
		}
		fmt.Fprintf(brw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n"+
			"Sec-WebSocket-Accept: %s\r\nSec-WebSocket-Protocol: v4.channel.k8s.io\r\n\r\n",
			acceptKey(r.Header.Get("Sec-WebSocket-Key")))
		brw.Flush()
		ws := newServerConn(conn, brw.Reader)
		defer ws.Close()

		var pb [2]byte
		var p int
		fmt.Sscanf(port, "%d", &p)
		binary.LittleEndian.PutUint16(pb[:], uint16(p))
		ws.WriteMessage(opBinary, append([]byte{0}, pb[:]...))
		ws.WriteMessage(opBinary, append([]byte{1}, pb[:]...))
		if p == 9999 {
			ws.WriteMessage(opBinary, append([]byte{1}, []byte("connection refused")...))
			return
		}
		for {
			_, msg, err := ws.ReadMessage()
			if err != nil {
				return
			}
			if len(msg) < 1 || msg[0] != 0 {
				t.Errorf("client wrote to channel %v", msg[:1])
				return
			}
			ws.WriteMessage(opBinary, append([]byte{0}, bytes.ToUpper(msg[1:])...))
		}
	})
	return httptest.NewTLSServer(mux)
}

func newTestClient(t *testing.T, srv *httptest.Server, token string) (*Client, *int) {
	t.Helper()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	unauth := 0
	c, err := New(strings.TrimPrefix(srv.URL, "https://"), ca,
		func(context.Context) (string, error) { return token, nil },
		func() { unauth++ })
	if err != nil {
		t.Fatal(err)
	}
	return c, &unauth
}

func TestPodsAndStatus(t *testing.T) {
	srv := fakeAPIServer(t)
	defer srv.Close()
	c, _ := newTestClient(t, srv, "good")

	pods, err := c.Pods(context.Background(), "default", "app=api")
	if err != nil {
		t.Fatal(err)
	}
	if len(pods) != 1 {
		t.Fatalf("want 1 pod, got %d", len(pods))
	}
	p := pods[0]
	if p.Status != "CrashLoopBackOff" || p.Ready != "0/1" || p.Restarts != 4 || p.Labels["tier"] != "web" || p.Owner != "ReplicaSet/api-7d" {
		t.Fatalf("unexpected summary: %+v", p)
	}
	if !p.Containers[0].HasPrevious || p.Containers[0].Ports[0].Port != 8080 {
		t.Fatalf("unexpected container: %+v", p.Containers[0])
	}
}

func TestUnauthorizedTriggersReauth(t *testing.T) {
	srv := fakeAPIServer(t)
	defer srv.Close()
	c, unauth := newTestClient(t, srv, "expired")
	_, err := c.Pods(context.Background(), "default", "")
	if !errors.Is(err, apierr.ErrAuth) {
		t.Fatalf("want ErrAuth, got %v", err)
	}
	if *unauth != 1 {
		t.Fatalf("onUnauthorized called %d times", *unauth)
	}
	if _, err := c.DialPod(context.Background(), "default", "api-7d9", 8080); !errors.Is(err, apierr.ErrAuth) {
		t.Fatalf("websocket: want ErrAuth, got %v", err)
	}
}

func TestLogs(t *testing.T) {
	srv := fakeAPIServer(t)
	defer srv.Close()
	c, _ := newTestClient(t, srv, "good")
	rc, err := c.Logs(context.Background(), "default", "api-7d9", LogOptions{Container: "api", TailLines: 50})
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	b, _ := io.ReadAll(rc)
	if !strings.Contains(string(b), "container=api") || !strings.Contains(string(b), "tail=50") {
		t.Fatalf("unexpected logs %q", b)
	}
}

func TestPortForwardEndToEnd(t *testing.T) {
	srv := fakeAPIServer(t)
	defer srv.Close()
	c, _ := newTestClient(t, srv, "good")

	m := NewForwardManager()
	defer m.StopAll()
	info, err := m.Start(ForwardInfo{Namespace: "default", Pod: "api-7d9", RemotePort: 8080},
		func(ctx context.Context) (io.ReadWriteCloser, error) {
			return c.DialPod(ctx, "default", "api-7d9", 8080)
		})
	if err != nil {
		t.Fatal(err)
	}
	if info.LocalPort == 0 {
		t.Fatal("no local port assigned")
	}

	// Two sequential connections, each with a larger-than-one-frame payload.
	for round := 0; round < 2; round++ {
		conn, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", info.LocalPort))
		if err != nil {
			t.Fatal(err)
		}
		payload := bytes.Repeat([]byte("hello-gke "), 10000) // 100 KB, spans several frames
		go conn.Write(payload)
		conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		got := make([]byte, len(payload))
		if _, err := io.ReadFull(conn, got); err != nil {
			t.Fatalf("round %d: %v", round, err)
		}
		if !bytes.Equal(got, bytes.ToUpper(payload)) {
			t.Fatalf("round %d: echo mismatch", round)
		}
		conn.Close()
	}
	if l := m.List(); len(l) != 1 || l[0].TotalConns != 2 {
		t.Fatalf("unexpected forward list %+v", l)
	}
	if err := m.Stop(info.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", info.LocalPort), time.Second); err == nil {
		t.Fatal("listener still open after Stop")
	}
}

func TestPortForwardRemoteError(t *testing.T) {
	srv := fakeAPIServer(t)
	defer srv.Close()
	c, _ := newTestClient(t, srv, "good")
	s, err := c.DialPod(context.Background(), "default", "api-7d9", 9999)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	_, err = s.Read(make([]byte, 10))
	if err == nil || !strings.Contains(err.Error(), "connection refused") {
		t.Fatalf("want connection refused, got %v", err)
	}
}
