package main

import (
	"reflect"
	"testing"
)

func TestParseShellEnv(t *testing.T) {
	out := "welcome banner\nPATH=/wrong\n" + envMarker + "\nPATH=/a:/b\x00SECRET=x\x00CLOUDSDK_PYTHON=/p y\x00https_proxy=http://p\x00"
	want := map[string]string{"PATH": "/a:/b", "CLOUDSDK_PYTHON": "/p y", "https_proxy": "http://p"}
	if got := parseShellEnv([]byte(out)); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if got := parseShellEnv([]byte("PATH=/a\x00")); len(got) != 0 {
		t.Fatalf("no marker: got %v, want nothing", got)
	}
}
