package api

import (
	"fmt"
	"net"
	"os"
	"strconv"
)

// DefaultBind is the address the browser and computer daemons listen on
// unless told otherwise. Neither daemon authenticates anybody, and either
// one drives a browser that may be logged in, or the desktop itself, so by
// default nothing but this machine can reach them. They used to listen on
// every interface, which put them on the LAN, on a tailnet and on every
// container bridge.
const DefaultBind = "127.0.0.1"

// listen opens the daemon's listener on bind:port and returns the endpoint
// clients should use to reach it. An empty bind means DefaultBind. A
// wildcard bind (0.0.0.0 or ::) is reached on this machine through
// localhost, and anything else through the address it was given.
func listen(bind string, port int) (net.Listener, string, error) {
	if bind == "" {
		bind = DefaultBind
	}
	listener, err := net.Listen("tcp", net.JoinHostPort(bind, strconv.Itoa(port)))
	if err != nil {
		return nil, "", fmt.Errorf("failed to listen on %s port %d: %w", bind, port, err)
	}
	if !isLoopback(bind) {
		fmt.Fprintf(os.Stderr,
			"Warning: listening on %s; the daemon authenticates nobody, so anyone who can reach that address can drive it\n", bind)
	}
	host := bind
	if ip := net.ParseIP(bind); ip != nil && ip.IsUnspecified() {
		host = "localhost"
	}
	actualPort := listener.Addr().(*net.TCPAddr).Port
	return listener, "http://" + net.JoinHostPort(host, strconv.Itoa(actualPort)), nil
}

// isLoopback reports whether bind only accepts connections from this machine.
func isLoopback(bind string) bool {
	if bind == "localhost" {
		return true
	}
	ip := net.ParseIP(bind)
	return ip != nil && ip.IsLoopback()
}
