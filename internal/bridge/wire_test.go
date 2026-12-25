package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/atompi/mt/internal/testutil"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// modernPost sends one modern-protocol request by hand, the way a client
// that does not use the Go SDK would, and returns its result. name is the
// name or URI the method addresses, empty for the list methods.
func modernPost(t *testing.T, env *testEnv, method, name, params string) map[string]any {
	t.Helper()
	headers := map[string]string{"MCP-Protocol-Version": "2026-07-28", "Mcp-Method": method}
	if name != "" {
		headers["Mcp-Name"] = name
	}
	const meta = `"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientInfo":{"name":"test","version":"0"},"io.modelcontextprotocol/clientCapabilities":{}`
	if params != "" {
		params += ","
	}
	body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":%q,"params":{%s"_meta":{%s}}}`, method, params, meta)
	resp := post(t, context.Background(), env, body, headers)
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("%s: status %d, body %s", method, resp.StatusCode, raw)
	}
	message := string(raw)
	if lines := strings.Split(message, "\n"); len(lines) > 1 {
		message = ""
		for _, line := range lines {
			if data, ok := strings.CutPrefix(line, "data:"); ok {
				message = strings.TrimSpace(data)
			}
		}
	}
	var reply struct {
		Result map[string]any `json:"result"`
		Error  *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(message), &reply); err != nil {
		t.Fatalf("%s: reply is not JSON: %s", method, message)
	}
	if reply.Error != nil {
		t.Fatalf("%s: error %d: %s", method, reply.Error.Code, reply.Error.Message)
	}
	return reply.Result
}

// TestStateless_ForwardedResultsCarryAWireValidCacheScope pins what a
// strict modern-protocol client checks on the wire: every forwarded result
// that carries the protocol's cache fields names a valid cache scope, which
// is "public" whenever the upstream left it out. The Silent upstream is
// written by hand, so like a server built on another SDK it sends none of
// the cache fields; it does not answer the modern probe, which is why the
// connect timeout is shortened for the legacy fallback.
func TestStateless_ForwardedResultsCarryAWireValidCacheScope(t *testing.T) {
	env := startBridge(t, testutil.Silent, true, func(o *Options) { o.ConnectTimeout = 300 * time.Millisecond })
	for _, tc := range []struct{ method, name, params string }{
		{"tools/list", "", ""},
		{"prompts/list", "", ""},
		{"resources/list", "", ""},
		{"resources/templates/list", "", ""},
		{"resources/read", "silent://doc", `"uri":"silent://doc"`},
	} {
		res := modernPost(t, env, tc.method, tc.name, tc.params)
		if got := res["cacheScope"]; got != "public" {
			t.Errorf("%s: cacheScope = %q, want \"public\"", tc.method, got)
		}
		if got, ok := res["ttlMs"]; !ok || got != float64(0) {
			t.Errorf("%s: ttlMs = %v, want 0 on the wire", tc.method, got)
		}
	}
}

// TestOwnRelayedResult pins the half of the rule no upstream of the
// fixture can show yet: a cache scope the upstream set is kept, TTL
// included, and so is the result it came on; a result without cache fields,
// or none at all, comes back as it went in. A result whose scope was left
// out must not be edited where it stands: on a modern upstream leg the SDK
// client hands one cached list result to every request.
func TestOwnRelayedResult(t *testing.T) {
	set := &mcp.ListToolsResult{}
	set.TTLMs, set.CacheScope = 5000, "private"
	for _, tc := range []struct {
		name string
		res  mcp.Result
		want string
	}{
		{"discover left out", &mcp.DiscoverResult{}, "public"},
		{"tools left out", &mcp.ListToolsResult{}, "public"},
		{"prompts left out", &mcp.ListPromptsResult{}, "public"},
		{"resources left out", &mcp.ListResourcesResult{}, "public"},
		{"templates left out", &mcp.ListResourceTemplatesResult{}, "public"},
		{"read left out", &mcp.ReadResourceResult{}, "public"},
		{"set by upstream", set, "private"},
		{"no cache fields", &mcp.CallToolResult{}, ""},
		{"absent", nil, ""},
		{"typed nil", (*mcp.ListToolsResult)(nil), ""},
	} {
		got := ownRelayedResult(tc.res)
		in, cacheable := tc.res.(mcp.CacheableResult)
		if !cacheable || reflect.ValueOf(tc.res).IsNil() {
			if got != tc.res {
				t.Errorf("%s: came back as %v, want the result as it went in", tc.name, got)
			}
			continue
		}
		if scope := got.(mcp.CacheableResult).GetCacheScope(); scope != tc.want {
			t.Errorf("%s: cacheScope = %q, want %q", tc.name, scope, tc.want)
		}
		if tc.want == "public" && in.GetCacheScope() != "" {
			t.Errorf("%s: the upstream's result was edited, cacheScope = %q", tc.name, in.GetCacheScope())
		}
		if tc.want == "private" && in.GetCacheScope() != "private" {
			t.Errorf("%s: the upstream's scope was changed to %q", tc.name, in.GetCacheScope())
		}
	}
	if set.TTLMs != 5000 {
		t.Errorf("ttlMs = %d, want the upstream's 5000 kept", set.TTLMs)
	}
}

// TestOwnRelayedResultGivesEachRequestItsOwnResult: the SDK still
// writes to a result after the middleware returns it, and on a modern
// upstream leg the upstream's result is one cached object shared by every
// request. So the result handed downstream must be this request's own even
// when its cache scope needed nothing. The count makes it fail on any run;
// the race detector is what sees the sharing itself.
func TestOwnRelayedResultGivesEachRequestItsOwnResult(t *testing.T) {
	shared := &mcp.ListToolsResult{}
	shared.CacheScope = "private"
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			got := ownRelayedResult(shared).(*mcp.ListToolsResult)
			got.TTLMs++ // stands in for the SDK's own write after the middleware
		})
	}
	wg.Wait()
	if shared.TTLMs != 0 {
		t.Errorf("the upstream's result was written through: ttlMs = %d, want 0", shared.TTLMs)
	}
}
