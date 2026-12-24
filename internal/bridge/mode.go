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

// checkMode rejects requests a bridge of the configured mode cannot serve.
// Stateless bridges only serve clients speaking minProtocolVersion or later;
// stateful bridges only serve legacy clients, signalled by the Mcp-Method
// header.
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
		if r.Header.Get(mcpMethodHeader) == discoverMethod {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprintln(w, "this bridge is stateful (configured with stateless: false) and serves legacy protocol versions only")
			return
		}
		next.ServeHTTP(w, r)
	})
}
