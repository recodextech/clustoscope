package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

const envMarker = "__CLUSTOSCOPE_ENV__"

// importShellEnv copies the settings gcloud depends on from the user's login
// shell. Apps opened from Finder get a minimal PATH, so gcloud (and the Python
// it needs) would otherwise not be found.
func importShellEnv() {
	shell := os.Getenv("SHELL")
	if shell == "" {
		shell = "/bin/zsh"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, shell, "-ilc", "echo "+envMarker+"; /usr/bin/env -0")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} // never touch a controlling terminal
	cmd.WaitDelay = time.Second                          // don't wait on background jobs from rc files
	out, _ := cmd.Output()
	for k, v := range parseShellEnv(out) {
		os.Setenv(k, v)
	}
}

// parseShellEnv reads NUL-separated variables after the marker (rc files may
// print anything before it) and keeps only those relevant to gcloud and HTTP.
func parseShellEnv(out []byte) map[string]string {
	env := map[string]string{}
	_, rest, ok := bytes.Cut(out, []byte(envMarker+"\n"))
	if !ok {
		return env
	}
	for _, kv := range strings.Split(string(rest), "\x00") {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || v == "" {
			continue
		}
		switch strings.ToUpper(k) {
		case "PATH", "HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "ALL_PROXY":
			env[k] = v
		default:
			if strings.HasPrefix(k, "CLOUDSDK_") {
				env[k] = v
			}
		}
	}
	return env
}
