package bridge

import (
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	minProtocolVersion     = "2026-07-28"
	defaultProtocolVersion = "2025-03-26"
	protocolVersionHeader  = "MCP-Protocol-Version"
	mcpMethodHeader        = "Mcp-Method"
	discoverMethod         = "server/discover"
)

type unsupportedVersionError struct {
	JSONRPC string         `json:"jsonrpc"`
	ID      any            `json:"id"`
	Error   rpcErrorObject `json:"error"`
}

type rpcErrorObject struct {
	Code    int                                `json:"code"`
	Message string                             `json:"message"`
	Data    mcp.UnsupportedProtocolVersionData `json:"data"`
}

// statefulRejection is the plain-text body answering a request a stateful
// bridge cannot serve: no modern JSON-RPC error body, which is the shape the
// spec wants a legacy server to give a dual-era client probing with
// server/discover, so that it falls back to initialize.
const statefulRejection = "this bridge is stateful (configured with stateless: false) and serves legacy protocol versions only; set stateless: true to serve protocol 2026-07-28 clients"

// checkMode rejects requests a bridge of the configured mode cannot serve.
// Stateless bridges only serve clients speaking minProtocolVersion or later;
// stateful bridges only serve legacy clients: a request carrying the
// Mcp-Method header is a modern client's, and so is one declaring a modern
// protocol version, whether in the header or (as the SDK still checks) in
// the body's _meta.
func checkMode(stateless bool, next http.Handler) http.Handler {
	if stateless {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requested := r.Header.Get(protocolVersionHeader)
			if requested == "" {
				requested = defaultProtocolVersion
			}
			// Protocol versions are YYYY-MM-DD, so a plain string
			// comparison orders them correctly.
			if requested < minProtocolVersion {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				json.NewEncoder(w).Encode(unsupportedVersionError{
					JSONRPC: "2.0",
					Error: rpcErrorObject{
						Code:    mcp.CodeUnsupportedProtocolVersion,
						Message: fmt.Sprintf("this bridge is stateless and only serves protocol version %s or later; set stateless: false to serve legacy clients", minProtocolVersion),
						Data: mcp.UnsupportedProtocolVersionData{
							Supported: []string{minProtocolVersion},
							Requested: requested,
						},
					},
				})
				return
			}
			next.ServeHTTP(w, r)
		})
	}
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
