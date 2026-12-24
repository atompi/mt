package bridge

import (
	"crypto/sha256"
	"crypto/subtle"
	"log/slog"
	"net/http"
	"strings"
)

// EndpointPath is the only HTTP path the bridge serves.
const EndpointPath = "/mcp"

const (
	bearerChallenge    = `Bearer realm="mt"`
	bearerInvalidToken = `Bearer realm="mt", error="invalid_token"`
)

// bearerAuth authenticates requests to the bridge named name with a shared
// bearer token. Failures are answered before the request body is read and
// logged with the bridge's name, since one process serves several bridges;
// the presented credential is never logged.
func bearerAuth(name, token string, logger *slog.Logger, next http.Handler) http.Handler {
	want := sha256.Sum256([]byte(token))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		credential, ok := bearerCredential(r.Header.Get("Authorization"))
		if !ok {
			logger.Warn("missing bearer credential", "component", "bridge", "bridge", name, "remoteAddr", r.RemoteAddr)
			w.Header().Set("WWW-Authenticate", bearerChallenge)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		got := sha256.Sum256([]byte(credential))
		if subtle.ConstantTimeCompare(want[:], got[:]) != 1 {
			logger.Warn("invalid bearer credential", "component", "bridge", "bridge", name, "remoteAddr", r.RemoteAddr)
			w.Header().Set("WWW-Authenticate", bearerInvalidToken)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// bearerCredential extracts the credential from an Authorization header
// value. Any missing scheme, wrong scheme, or empty credential counts as no
// presented credential.
func bearerCredential(header string) (string, bool) {
	scheme, rest, found := strings.Cut(header, " ")
	if !found || !strings.EqualFold(scheme, "Bearer") {
		return "", false
	}
	credential := strings.TrimLeft(rest, " ")
	if credential == "" {
		return "", false
	}
	return credential, true
}
