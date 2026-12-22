// Clustoscope: a local desktop viewer for GKE clusters and k3s on Compute Engine VMs.
//
//	make app            # builds the Mac app (macapp/ wraps this server)
//	go run .            # opens the UI in your browser
//	go run . -demo      # try the UI with fake data, no GCP needed
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/HADLakmal/clustoscope/internal/auth"
	"github.com/HADLakmal/clustoscope/internal/gcp"
	"github.com/HADLakmal/clustoscope/internal/k3s"
	"github.com/HADLakmal/clustoscope/internal/server"
	"github.com/HADLakmal/clustoscope/web"
)

var version = "0.1.0"

func main() {
	port := flag.Int("port", 7420, "local port for the UI (falls back to a free port if busy)")
	noBrowser := flag.Bool("no-browser", false, "don't open the browser automatically")
	endpoint := flag.String("endpoint", "auto", "default control-plane endpoint: auto, public, private or dns")
	projects := flag.String("projects", "", "comma-separated project IDs to show (skips project discovery)")
	k3sVMs := flag.String("k3s", "", "comma-separated VMs that run k3s, each as project/zone/vm")
	gcloudPath := flag.String("gcloud", "", "path to the gcloud CLI (default: found on PATH)")
	updateADC := flag.Bool("update-adc", false, "also refresh Application Default Credentials when signing in")
	demo := flag.Bool("demo", false, "run with fake data (no GCP access needed)")
	showVersion := flag.Bool("version", false, "print version and exit")
	appMode := flag.Bool("app", false, "run as the desktop app's helper: print only the URL, exit when stdin closes")
	flag.Parse()

	if *appMode {
		*noBrowser = true
		importShellEnv()
	}

	if *showVersion {
		fmt.Println("clustoscope", version)
		return
	}
	switch *endpoint {
	case "auto", "public", "private", "dns":
	default:
		log.Fatalf("invalid -endpoint %q (want auto, public, private or dns)", *endpoint)
	}

	var backend server.Backend
	cancelLogin, closeK3s := func() {}, func() {}
	if *demo {
		backend = server.NewDemoBackend()
	} else {
		am := auth.New(*gcloudPath, *updateADC)
		gc := gcp.New(am.Token, am.Invalidate, splitCSV(*projects))
		vms, err := k3s.ParseVMs(splitCSV(*k3sVMs))
		if err != nil {
			log.Fatal(err)
		}
		km := k3s.NewManager(am.Gcloud(), vms)
		closeK3s = km.Close
		backend = server.NewRealBackend(am, gc, km, *endpoint)

		cancelLogin = am.CancelLogin
		if *appMode {
			go logAuthStatus(am) // the window should not wait for gcloud
		} else {
			logAuthStatus(am)
		}
	}

	token := randomToken()
	srv := server.New(backend, server.Options{
		SessionToken:    token,
		DefaultEndpoint: *endpoint,
		Version:         version,
		Demo:            *demo,
		Static:          web.FS,
	})

	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", *port))
	if err != nil {
		log.Printf("port %d busy, picking a free one", *port)
		if ln, err = net.Listen("tcp", "127.0.0.1:0"); err != nil {
			log.Fatal(err)
		}
	}
	url := fmt.Sprintf("http://127.0.0.1:%d/?t=%s", ln.Addr().(*net.TCPAddr).Port, token)
	if *appMode {
		fmt.Println(url)
	} else {
		fmt.Printf("\n  Clustoscope %s running\n  Open: %s\n\n  Press Ctrl+C to stop (active port-forwards close too).\n\n", version, url)
	}

	hs := &http.Server{Handler: srv, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		if err := hs.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatal(err)
		}
	}()
	if !*noBrowser {
		openBrowser(url)
	}

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	if *appMode {
		// The app holds our stdin open, so EOF means it quit or crashed.
		go func() {
			_, _ = io.Copy(io.Discard, os.Stdin)
			sig <- os.Interrupt
		}()
	}
	<-sig
	log.Println("shutting down")
	cancelLogin()
	srv.Shutdown()
	closeK3s()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = hs.Shutdown(ctx)
}

func logAuthStatus(am *auth.Manager) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	st := am.Status(ctx)
	switch {
	case !st.GcloudFound:
		log.Println("warning: gcloud not found; install the Google Cloud SDK or pass -gcloud")
	case st.Authenticated:
		log.Print("signed in to gcloud")
	default:
		log.Printf("not signed in (%s); sign in from the UI", st.Error)
	}
}

func randomToken() string {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		log.Fatal(err)
	}
	return hex.EncodeToString(b)
}

func splitCSV(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func openBrowser(url string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", url)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	if err := cmd.Start(); err != nil {
		log.Printf("could not open browser: %v", err)
	}
}
