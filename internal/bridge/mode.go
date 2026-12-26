package bridge

import (
	"fmt"
	"net/http"
)

const (
	minProtocolVersion    = "2026-07-28"
	protocolVersionHeader = "MCP-Protocol-Version"
	mcpMethodHeader       = "Mcp-Method"
	discoverMethod        = "server/discover"
)

// statefulRejection is the plain-text body answering a request a stateful
// bridge cannot serve: no modern JSON-RPC error body, which is the shape the
// spec wants a legacy server to give a dual-era client probing with
// server/discover, so that it falls back to initialize.
const statefulRejection = "this bridge is stateful (configured with stateless: false) and serves legacy protocol versions only; set stateless: true to serve protocol 2026-07-28 clients"

// checkMode rejects requests a stateful bridge cannot serve: a request
// carrying the Mcp-Method header is a modern client's, and so is one
// declaring a modern protocol version, whether in the header or (as the SDK
// still checks) in the body's _meta.
func checkMode(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// server/discover is the dual-era client's probe: it is answered
		// with the plain-text 400 it falls back on, whatever version it
		// declares. Any other request declaring a modern version in the
		// header is a modern client that skipped the probe; the SDK would
		// reject it too, with a JSON-RPC error hinting at a server option
		// an mt user cannot set and a warn mt never logs for a mode
		// rejection, and only after minting a throwaway link for it.
		if r.Header.Get(mcpMethodHeader) == discoverMethod || r.Header.Get(protocolVersionHeader) >= minProtocolVersion {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprintln(w, statefulRejection)
			return
		}
		next.ServeHTTP(w, r)
	})
}
