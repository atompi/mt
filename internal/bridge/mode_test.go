package bridge

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

var okHandler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusOK)
})

func request(method string, headers map[string]string) *http.Request {
	req := httptest.NewRequest(method, EndpointPath, nil)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	return req
}

func TestCheckMode_StatelessRejectsLegacyClients(t *testing.T) {
	for _, tt := range []struct{ version, wantRequested string }{{"", "2025-03-26"}, {"2025-11-25", "2025-11-25"}} {
		rec := httptest.NewRecorder()
		checkMode(true, okHandler).ServeHTTP(rec, request(http.MethodPost, map[string]string{"MCP-Protocol-Version": tt.version}))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, body %s", rec.Code, rec.Body)
		}
		var body struct {
			ID    any `json:"id"`
			Error struct {
				Code    int64                              `json:"code"`
				Message string                             `json:"message"`
				Data    mcp.UnsupportedProtocolVersionData `json:"data"`
			} `json:"error"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("body is not JSON: %v (%s)", err, rec.Body)
		}
		if body.ID != nil || body.Error.Code != mcp.CodeUnsupportedProtocolVersion {
			t.Errorf("body = %s", rec.Body)
		}
		if !slices.Equal(body.Error.Data.Supported, []string{"2026-07-28"}) || body.Error.Data.Requested != tt.wantRequested {
			t.Errorf("data = %+v, want requested %q", body.Error.Data, tt.wantRequested)
		}
		if !strings.Contains(body.Error.Message, "stateless") {
			t.Errorf("message = %q", body.Error.Message)
		}
	}
}

func TestCheckMode_StatelessPassesModernRequests(t *testing.T) {
	rec := httptest.NewRecorder()
	checkMode(true, okHandler).ServeHTTP(rec, request(http.MethodPost, map[string]string{"MCP-Protocol-Version": "2026-07-28"}))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
}

func TestCheckMode_StatefulRejectsDiscover(t *testing.T) {
	rec := httptest.NewRecorder()
	checkMode(false, okHandler).ServeHTTP(rec, request(http.MethodPost, map[string]string{"Mcp-Method": "server/discover"}))
	if rec.Code != http.StatusBadRequest || strings.Contains(rec.Body.String(), "jsonrpc") || !strings.Contains(rec.Body.String(), "stateless: false") {
		t.Fatalf("status = %d, body %q", rec.Code, rec.Body)
	}
}

func TestCheckMode_StatefulPassesEverythingElse(t *testing.T) {
	for _, headers := range []map[string]string{{"Mcp-Method": "tools/list"}, {}} {
		rec := httptest.NewRecorder()
		checkMode(false, okHandler).ServeHTTP(rec, request(http.MethodPost, headers))
		if rec.Code != http.StatusOK {
			t.Errorf("headers %v: status = %d", headers, rec.Code)
		}
	}
}

// A modern version in the header is rejected by mt, not by the SDK: left to
// the SDK, the answer would carry an SDK-internal hint about a server option
// an mt user cannot set, and a Warn the spec reserves for auth failures.
func TestCheckMode_StatefulRejectsModernVersionHeader(t *testing.T) {
	for _, headers := range []map[string]string{
		{"MCP-Protocol-Version": "2026-07-28", "Mcp-Method": "tools/list"},
		{"MCP-Protocol-Version": "2027-01-01"},
	} {
		rec := httptest.NewRecorder()
		checkMode(false, okHandler).ServeHTTP(rec, request(http.MethodPost, headers))
		body := rec.Body.String()
		if rec.Code != http.StatusBadRequest || strings.Contains(body, "jsonrpc") {
			t.Errorf("headers %v: status = %d, body %q", headers, rec.Code, body)
		}
		if !strings.Contains(body, "stateless: false") || !strings.Contains(body, "set stateless: true to serve protocol 2026-07-28 clients") {
			t.Errorf("headers %v: body %q lacks the plain-text hint", headers, body)
		}
	}
	// The dual-era probe keeps its own answer, whatever version it declares.
	rec := httptest.NewRecorder()
	checkMode(false, okHandler).ServeHTTP(rec, request(http.MethodPost, map[string]string{"MCP-Protocol-Version": "2026-07-28", "Mcp-Method": "server/discover"}))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "stateless: false") {
		t.Errorf("discover with a modern version: status = %d, body %q", rec.Code, rec.Body)
	}
}
