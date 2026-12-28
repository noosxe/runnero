// Package httpconn handles the connections of the supervisor's HTTP servers.
package httpconn

import (
	"net"
	"net/http"
	"sync"
)

// CloseUnusedOnShutdown makes srv.Shutdown close the connections that have
// not sent a request: a browser's preconnect, a port probe. net/http counts
// such a connection as busy for its first 5s, so a shutdown bounded by about
// as much would run into its deadline and report it as a failure. It takes
// srv.ConnState, so call it before srv serves.
func CloseUnusedOnShutdown(srv *http.Server) {
	var (
		mu      sync.Mutex
		closing bool
		unused  = make(map[net.Conn]struct{})
	)
	srv.ConnState = func(conn net.Conn, state http.ConnState) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case state != http.StateNew:
			delete(unused, conn)
		case closing: // accepted just as the listeners were closed
			_ = conn.Close()
		default:
			unused[conn] = struct{}{}
		}
	}
	// Runs once the listeners are closed.
	srv.RegisterOnShutdown(func() {
		mu.Lock()
		defer mu.Unlock()
		closing = true
		for conn := range unused {
			_ = conn.Close()
		}
		clear(unused)
	})
}
