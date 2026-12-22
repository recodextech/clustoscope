package k3s

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"
)

var vm = VM{"proj", "zone-a", "vm1"}

// TestMain doubles as the fake "gcloud compute ssh": the manager runs this
// test binary again, which serves an API on the tunnel port and answers like
// remoteScript.
func TestMain(m *testing.M) {
	mode := os.Getenv("FAKE_SSH")
	if mode == "" {
		os.Exit(m.Run())
	}
	switch mode {
	case "refused":
		fmt.Fprintln(os.Stderr, "WARNING: ignore\nme\n\nPermission denied (publickey).\n\nRecommendation: try\n--troubleshoot")
		os.Exit(255)
	case "nok3s":
		fmt.Println("ERR cat: server-ca.crt: No such file or directory")
		os.Exit(1)
	}
	n := 0
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != fmt.Sprintf("Bearer tok%d", n) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		fmt.Fprintf(w, `{"items":[{"metadata":{"name":"ns-%d"}}]}`, n)
	}))
	ln, err := net.Listen("tcp", "127.0.0.1:"+os.Getenv("FAKE_PORT"))
	if err != nil {
		os.Exit(1)
	}
	srv.Listener = ln
	srv.StartTLS()
	fmt.Println("Welcome to the VM")
	fmt.Println("CA " + base64.StdEncoding.EncodeToString(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})))
	in := bufio.NewReader(os.Stdin)
	for {
		if _, err := in.ReadString('\n'); err != nil {
			os.Exit(0)
		}
		if mode == "noaccount" {
			fmt.Println(`ERR serviceaccounts "clustoscope" not found`)
			continue
		}
		n++
		fmt.Printf("TOKEN tok%d\n", n)
	}
}

func fakeManager(t *testing.T, mode string) (*Manager, *int) {
	t.Helper()
	m := NewManager("gcloud", []VM{vm})
	starts := 0
	m.command = func(_ VM, port int) *exec.Cmd {
		starts++
		c := exec.Command(os.Args[0])
		c.Env = append(os.Environ(), "FAKE_SSH="+mode, fmt.Sprintf("FAKE_PORT=%d", port))
		return c
	}
	t.Cleanup(m.Close)
	return m, &starts
}

func namespaces(t *testing.T, m *Manager) string {
	t.Helper()
	c, ok, err := m.Client(context.Background(), vm.Project, vm.Zone, vm.Name)
	if !ok || err != nil {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	ns, err := c.Namespaces(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return strings.Join(ns, ",")
}

func TestConnectSharesOneSession(t *testing.T) {
	m, starts := fakeManager(t, "ok")
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, _, err := m.Client(context.Background(), vm.Project, vm.Zone, vm.Name); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if got := namespaces(t, m); got != "ns-1" || *starts != 1 {
		t.Fatalf("got %s after %d sessions", got, *starts)
	}
}

func TestTokenIsRenewed(t *testing.T) {
	m, starts := fakeManager(t, "ok")
	namespaces(t, m)
	cn := m.conns[vm]
	if left := time.Until(cn.expiry); left > tokenLife-refreshEarly || left < tokenLife-refreshEarly-time.Minute {
		t.Fatalf("token renewed in %v", left)
	}
	cn.mu.Lock()
	cn.expiry = time.Now()
	cn.mu.Unlock()
	if got := namespaces(t, m); got != "ns-2" {
		t.Fatalf("got %s", got)
	}
	cn.invalidate()
	if got := namespaces(t, m); got != "ns-3" || *starts != 1 {
		t.Fatalf("got %s after %d sessions", got, *starts)
	}
}

func TestReconnects(t *testing.T) {
	m, starts := fakeManager(t, "ok")
	namespaces(t, m)
	cn := m.conns[vm]
	cn.stdin.Close()
	<-cn.done
	if got := namespaces(t, m); got != "ns-1" || *starts != 2 {
		t.Fatalf("got %s after %d sessions", got, *starts)
	}
}

func TestCloseEndsSession(t *testing.T) {
	m, _ := fakeManager(t, "ok")
	namespaces(t, m)
	cn := m.conns[vm]
	m.Close()
	if !cn.ended() {
		t.Fatal("session still running")
	}
}

func TestErrors(t *testing.T) {
	for mode, want := range map[string]string{
		"refused":   "cannot connect to vm1 over SSH: Permission denied (publickey).",
		"nok3s":     "No such file or directory",
		"noaccount": "readonly-account.yaml",
	} {
		t.Run(mode, func(t *testing.T) {
			m, starts := fakeManager(t, mode)
			for range 2 { // the second call must not start another attempt right away
				_, ok, err := m.Client(context.Background(), vm.Project, vm.Zone, vm.Name)
				if !ok || err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "troubleshoot") {
					t.Fatalf("ok=%v err=%v", ok, err)
				}
			}
			if *starts != 1 {
				t.Fatalf("%d attempts", *starts)
			}
		})
	}
}

func TestUnknownVM(t *testing.T) {
	m, starts := fakeManager(t, "ok")
	if _, ok, err := m.Client(context.Background(), vm.Project, vm.Zone, "other"); ok || err != nil || *starts != 0 {
		t.Fatalf("ok=%v err=%v starts=%d", ok, err, *starts)
	}
}

func TestParseVMs(t *testing.T) {
	if got, err := ParseVMs([]string{"proj/zone-a/vm1"}); err != nil || len(got) != 1 || got[0] != vm {
		t.Fatalf("%v %v", got, err)
	}
	for _, bad := range []string{"vm1", "p/z", "p/z/--ssh-flag=x", "-p/z/v", "p/z/v;id", "p/z/v/x", "p//v"} {
		if _, err := ParseVMs([]string{bad}); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

// The script is what runs on a real VM, so check it with stand-ins for sudo.
func TestRemoteScript(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	dir := t.TempDir()
	stub := "#!/bin/sh\ncase \"$2\" in cat) printf 'line1\\nline2\\n';; *) echo \"tok $4 $6\";; esac\n"
	if err := os.WriteFile(dir+"/sudo", []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	c := exec.Command(sh, "-c", remoteScript)
	c.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"))
	c.Stdin = strings.NewReader("\n\n")
	out, err := c.Output()
	want := "CA " + base64.StdEncoding.EncodeToString([]byte("line1\nline2\n")) + "\nTOKEN tok -n create\nTOKEN tok -n create\n"
	if err != nil && err != io.EOF || string(out) != want {
		t.Fatalf("err=%v\n got %q\nwant %q", err, out, want)
	}
}
