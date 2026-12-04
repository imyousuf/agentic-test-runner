package api

import (
	"net"
	"strconv"
	"strings"
	"testing"
)

func TestTheDaemonsListenOnLoopbackByDefault(t *testing.T) {
	l, endpoint, err := listen("", 0)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	addr := l.Addr().(*net.TCPAddr)
	if !addr.IP.IsLoopback() {
		t.Errorf("default listener is on %s, want loopback only", addr)
	}
	if want := "http://127.0.0.1:" + strconv.Itoa(addr.Port); endpoint != want {
		t.Errorf("endpoint = %q, want %q", endpoint, want)
	}
}

func TestAWildcardBindIsReachedThroughLocalhost(t *testing.T) {
	l, endpoint, err := listen("0.0.0.0", 0)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if !strings.HasPrefix(endpoint, "http://localhost:") {
		t.Errorf("endpoint = %q, want it reached through localhost", endpoint)
	}
}

func TestAnIPv6LoopbackBindGetsABracketedEndpoint(t *testing.T) {
	l, endpoint, err := listen("::1", 0)
	if err != nil {
		t.Skipf("no IPv6 loopback here: %v", err)
	}
	defer l.Close()
	if !strings.HasPrefix(endpoint, "http://[::1]:") {
		t.Errorf("endpoint = %q, want http://[::1]:port", endpoint)
	}
}

func TestIsLoopback(t *testing.T) {
	for bind, want := range map[string]bool{
		"127.0.0.1": true, "127.0.0.2": true, "::1": true, "localhost": true,
		"0.0.0.0": false, "::": false, "10.0.0.5": false, "100.64.0.1": false, "example.test": false,
	} {
		if got := isLoopback(bind); got != want {
			t.Errorf("isLoopback(%q) = %v, want %v", bind, got, want)
		}
	}
}

func TestExposureWarning(t *testing.T) {
	for _, bind := range []string{"", "127.0.0.1", "::1", "localhost"} {
		if w := ExposureWarning(bind); w != "" {
			t.Errorf("ExposureWarning(%q) = %q, want none", bind, w)
		}
	}
	for _, bind := range []string{"0.0.0.0", "::", "192.168.1.5", "atr-box.lan"} {
		if w := ExposureWarning(bind); !strings.Contains(w, bind) {
			t.Errorf("ExposureWarning(%q) = %q, want a warning naming it", bind, w)
		}
	}
}
