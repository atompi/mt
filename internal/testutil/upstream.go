// Package testutil provides the stdio upstream fixture and client helpers for
// the bridge tests.
package testutil

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	EnvBehavior = "MT_TEST_UPSTREAM"
	EnvPiddir   = "MT_TEST_UPSTREAM_PIDDIR"

	Dual   = "dual"
	Legacy = "legacy"
	Modern = "modern"
	Silent = "silent"
	Dead   = "dead"
	// Grandchild starts a grandchild that inherits its stdio and then blocks
	// on stdin like Dead; the grandchild records its pid under
	// <piddir>/grandchild, out of LivePIDs's way, and only stays alive.
	Grandchild = "grandchild"
	sleeper    = "sleeper"

	ServerName       = "test-upstream"
	ServerVersion    = "1.2.3"
	Instructions     = "test instructions"
	SilentServerName = "silent-upstream"
	ResourceURI      = "test://doc"
	DocBody          = "doc body"
	// AddedURI is the resource the add_resource tool registers.
	AddedURI = "test://added"

	FailCode int64 = 4242

	stderrLine = "upstream stderr line"
)

var ToolNames = []string{"add_prompt", "add_resource", "add_tool", "crash", "echo", "elicit_forever", "elicit_legacy", "elicit_mrtr", "fail", "log", "progress", "roots", "sample", "shed", "slow", "touch"}

// Command describes the current test binary re-executed as the upstream
// helper, in the same shape as config.Bridge.
func Command(behavior, piddir string) (cmd string, args []string, env []map[string]string) {
	return os.Args[0], nil, []map[string]string{{EnvBehavior: behavior}, {EnvPiddir: piddir}}
}

// Transport builds a stdio transport that runs the upstream helper directly.
// Command.Stderr is left unset so callers can capture it.
func Transport(behavior, piddir string) *mcp.CommandTransport {
	cmd, args, env := Command(behavior, piddir)
	c := exec.Command(cmd, args...)
	c.Env = os.Environ()
	for _, entry := range env {
		for k, v := range entry {
			c.Env = append(c.Env, k+"="+v)
		}
	}
	return &mcp.CommandTransport{Command: c}
}

func IsHelper() bool {
	return os.Getenv(EnvBehavior) != ""
}

func RunHelper() error {
	behavior := os.Getenv(EnvBehavior)
	piddir := os.Getenv(EnvPiddir)
	if piddir == "" {
		return errors.New("no upstream pid dir")
	}
	if err := os.MkdirAll(piddir, 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(piddir, strconv.Itoa(os.Getpid())), nil, 0o666); err != nil {
		return err
	}
	fmt.Fprintln(os.Stderr, stderrLine)
	switch behavior {
	case Dual, Legacy, Modern:
		return newServer(behavior).Run(context.Background(), &mcp.StdioTransport{})
	case Silent:
		return serveSilent()
	case Dead:
		_, err := io.Copy(io.Discard, os.Stdin)
		return err
	case Grandchild:
		return serveWithGrandchild(piddir)
	case sleeper:
		// Neither reading stdin nor writing, so that closing the pipe mt
		// holds does not end it: only the test that started it does.
		time.Sleep(time.Minute)
		return nil
	default:
		return fmt.Errorf("unknown upstream behavior %q", behavior)
	}
}

// serveWithGrandchild starts a grandchild inheriting this process's stdio
// and records it under piddir/grandchild, then blocks on stdin like Dead.
func serveWithGrandchild(piddir string) error {
	grand := exec.Command(os.Args[0])
	grand.Env = append(os.Environ(),
		EnvBehavior+"="+sleeper,
		EnvPiddir+"="+filepath.Join(piddir, "grandchild"),
	)
	grand.Stdin, grand.Stdout, grand.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := grand.Start(); err != nil {
		return err
	}
	_, err := io.Copy(io.Discard, os.Stdin)
	return err
}

// LivePIDs lists the pids recorded in piddir whose processes are still alive.
func LivePIDs(piddir string) []int {
	entries, err := os.ReadDir(piddir)
	if err != nil {
		return nil
	}
	var pids []int
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || syscall.Kill(pid, 0) != nil {
			continue
		}
		pids = append(pids, pid)
	}
	slices.Sort(pids)
	return pids
}

// WaitLivePIDs polls LivePIDs every 50ms until want processes are alive or 10
// seconds have passed.
func WaitLivePIDs(t testing.TB, piddir string, want int) []int {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		pids := LivePIDs(piddir)
		if len(pids) == want {
			return pids
		}
		if time.Now().After(deadline) {
			t.Fatalf("live pids in %s = %v, want %d live", piddir, pids, want)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func newServer(behavior string) *mcp.Server {
	opts := &mcp.ServerOptions{
		Instructions: Instructions,
		// Discard helper-side logs so they never pollute test output; failures
		// still surface as JSON-RPC errors.
		Logger:             slog.New(slog.NewTextHandler(io.Discard, nil)),
		SubscribeHandler:   func(context.Context, *mcp.SubscribeRequest) error { return nil },
		UnsubscribeHandler: func(context.Context, *mcp.UnsubscribeRequest) error { return nil },
		CompletionHandler: func(context.Context, *mcp.CompleteRequest) (*mcp.CompleteResult, error) {
			return &mcp.CompleteResult{Completion: mcp.CompletionResultDetails{Values: []string{"alpha", "beta"}}}, nil
		},
	}
	switch behavior {
	case Legacy:
		opts.SupportedProtocolVersions = []string{"2025-11-25"}
	case Modern:
		opts.SupportedProtocolVersions = []string{"2026-07-28"}
	}
	server := mcp.NewServer(&mcp.Implementation{Name: ServerName, Version: ServerVersion}, opts)

	add := func(name string, h mcp.ToolHandler) {
		server.AddTool(&mcp.Tool{Name: name, InputSchema: json.RawMessage(`{"type":"object"}`)}, h)
	}
	add("echo", toolEcho)
	add("fail", func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return nil, &jsonrpc.Error{Code: FailCode, Message: "upstream failure"}
	})
	add("progress", toolProgress)
	add("log", toolLog)
	add("slow", toolSlow)
	add("crash", func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		os.Exit(3)
		return nil, nil
	})
	add("add_tool", func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		server.AddTool(&mcp.Tool{Name: "added_tool", InputSchema: json.RawMessage(`{"type":"object"}`)},
			func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return textResult("added tool ran"), nil
			})
		return textResult("added"), nil
	})
	add("add_prompt", func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		server.AddPrompt(&mcp.Prompt{Name: "added_prompt"},
			func(ctx context.Context, req *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
				return &mcp.GetPromptResult{Messages: []*mcp.PromptMessage{{Role: "user", Content: &mcp.TextContent{Text: "added prompt"}}}}, nil
			})
		return textResult("added"), nil
	})
	add("add_resource", func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		server.AddResource(&mcp.Resource{URI: AddedURI, Name: "added", MIMEType: "text/plain"},
			func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
				return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: req.Params.URI, MIMEType: "text/plain", Text: "added resource"}}}, nil
			})
		return textResult("added"), nil
	})
	add("touch", func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if err := server.ResourceUpdated(ctx, &mcp.ResourceUpdatedNotificationParams{URI: ResourceURI}); err != nil {
			return nil, err
		}
		return textResult("touched"), nil
	})
	add("elicit_legacy", toolElicitLegacy)
	add("elicit_mrtr", toolElicitMRTR)
	add("elicit_forever", toolElicitForever)
	add("shed", toolShed)
	add("roots", func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		ss := req.GetSession().(*mcp.ServerSession)
		res, err := ss.ListRoots(ctx, &mcp.ListRootsParams{})
		if err != nil {
			return nil, err
		}
		uris := make([]string, len(res.Roots))
		for i, r := range res.Roots {
			uris[i] = r.URI
		}
		return textResult(strings.Join(uris, ",")), nil
	})
	add("sample", func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		ss := req.GetSession().(*mcp.ServerSession)
		res, err := ss.CreateMessage(ctx, &mcp.CreateMessageParams{
			Messages:  []*mcp.SamplingMessage{{Role: "user", Content: &mcp.TextContent{Text: "hi"}}},
			MaxTokens: 16,
		})
		if err != nil {
			return nil, err
		}
		tc, ok := res.Content.(*mcp.TextContent)
		if !ok {
			return nil, fmt.Errorf("sampling content is %T, want *mcp.TextContent", res.Content)
		}
		return textResult(tc.Text), nil
	})

	server.AddPrompt(&mcp.Prompt{
		Name:        "greet",
		Description: "greeting prompt",
		Arguments:   []*mcp.PromptArgument{{Name: "name", Required: true}},
	}, func(ctx context.Context, req *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		return &mcp.GetPromptResult{Messages: []*mcp.PromptMessage{
			{Role: "user", Content: &mcp.TextContent{Text: "Hello " + req.Params.Arguments["name"]}},
		}}, nil
	})
	server.AddResource(&mcp.Resource{URI: ResourceURI, Name: "doc", MIMEType: "text/plain"},
		func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
			return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{
				{URI: req.Params.URI, MIMEType: "text/plain", Text: DocBody},
			}}, nil
		})
	server.AddResourceTemplate(&mcp.ResourceTemplate{URITemplate: "test://users/{id}", Name: "user", MIMEType: "text/plain"},
		func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
			return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{
				{URI: req.Params.URI, MIMEType: "text/plain", Text: "user " + req.Params.URI},
			}}, nil
		})
	return server
}

func textResult(text string) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}
}

func decodeArgs(req *mcp.CallToolRequest, v any) error {
	if len(req.Params.Arguments) == 0 {
		return nil
	}
	return json.Unmarshal(req.Params.Arguments, v)
}

type echoArgs struct {
	Name         string `json:"name"`
	ReportClient bool   `json:"report_client"`
	ReportEnv    string `json:"report_env"`
	ReportMeta   bool   `json:"report_meta"`
}

func toolEcho(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	var args echoArgs
	if err := decodeArgs(req, &args); err != nil {
		return nil, err
	}
	if args.ReportClient || args.ReportEnv != "" || args.ReportMeta {
		text, err := echoReport(req, &args)
		if err != nil {
			return nil, err
		}
		return textResult(text), nil
	}
	return textResult("hello " + args.Name), nil
}

// echoReport returns exactly one report: the first requested of report_client,
// report_env, report_meta. Later tests compare these texts by exact equality or
// by JSON round-trip, so nothing else may be included.
func echoReport(req *mcp.CallToolRequest, args *echoArgs) (string, error) {
	switch {
	case args.ReportClient:
		var clientInfo, clientCapabilities any
		if ss, ok := req.GetSession().(*mcp.ServerSession); ok {
			if ip := ss.InitializeParams(); ip != nil {
				clientInfo = ip.ClientInfo
				clientCapabilities = ip.Capabilities
			}
		}
		b, err := json.Marshal(map[string]any{"clientInfo": clientInfo, "clientCapabilities": clientCapabilities})
		if err != nil {
			return "", err
		}
		return string(b), nil
	case args.ReportEnv != "":
		return os.Getenv(args.ReportEnv), nil
	default:
		b, err := json.Marshal(req.Params.GetMeta())
		if err != nil {
			return "", err
		}
		return string(b), nil
	}
}

func toolProgress(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	ss := req.GetSession().(*mcp.ServerSession)
	orig := req.Params.GetProgressToken()
	for i := 1; i <= 2; i++ {
		p := &mcp.ProgressNotificationParams{ProgressToken: orig, Progress: float64(i), Total: 2}
		if orig != nil {
			p.SetMeta(map[string]any{"progressToken": orig})
		}
		if err := ss.NotifyProgress(ctx, p); err != nil {
			return nil, err
		}
	}
	return textResult("done"), nil
}

func toolLog(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	ss := req.GetSession().(*mcp.ServerSession)
	p := &mcp.LoggingMessageParams{Level: "info", Data: "log line"}
	if orig := req.Params.GetProgressToken(); orig != nil {
		p.SetMeta(map[string]any{"progressToken": orig})
	}
	if err := ss.Log(ctx, p); err != nil {
		return nil, err
	}
	return textResult("logged"), nil
}

func toolSlow(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	var args struct {
		Ms int64 `json:"ms"`
	}
	if err := decodeArgs(req, &args); err != nil {
		return nil, err
	}
	// slow-started tells a test the call is in flight on the upstream side.
	if piddir := os.Getenv(EnvPiddir); piddir != "" {
		if err := os.WriteFile(filepath.Join(piddir, "slow-started"), nil, 0o666); err != nil {
			return nil, err
		}
	}
	select {
	case <-time.After(time.Duration(args.Ms) * time.Millisecond):
	case <-ctx.Done():
		if piddir := os.Getenv(EnvPiddir); piddir != "" {
			if err := os.WriteFile(filepath.Join(piddir, "cancelled"), nil, 0o666); err != nil {
				return nil, err
			}
		}
		return nil, ctx.Err()
	}
	return textResult("slow done"), nil
}

func elicitParams(message string) *mcp.ElicitParams {
	return &mcp.ElicitParams{
		Mode:    "form",
		Message: message,
		RequestedSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"answer": map[string]any{"type": "string"},
			},
		},
	}
}

func elicitText(action string, content map[string]any) string {
	return fmt.Sprintf("action=%s answer=%v", action, content["answer"])
}

func toolElicitLegacy(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	var args struct {
		Message string `json:"message"`
	}
	if err := decodeArgs(req, &args); err != nil {
		return nil, err
	}
	ss := req.GetSession().(*mcp.ServerSession)
	res, err := ss.Elicit(ctx, elicitParams(args.Message))
	if err != nil {
		return nil, err
	}
	return textResult(elicitText(res.Action, res.Content)), nil
}

func toolElicitMRTR(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	var args struct {
		Message string `json:"message"`
	}
	if err := decodeArgs(req, &args); err != nil {
		return nil, err
	}
	response, ok := req.Params.InputResponses["q"]
	if !ok {
		return &mcp.CallToolResult{
			InputRequests: mcp.InputRequestMap{"q": elicitParams(args.Message)},
			RequestState:  "s1",
		}, nil
	}
	res, ok := response.(*mcp.ElicitResult)
	if !ok {
		return nil, fmt.Errorf("input response q is %T, want *mcp.ElicitResult", response)
	}
	return textResult(elicitText(res.Action, res.Content)), nil
}

// toolElicitForever asks for input on every round, whatever came back, so a
// client's retry loop can only end at its round limit.
func toolElicitForever(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	return &mcp.CallToolResult{
		InputRequests: mcp.InputRequestMap{"q": elicitParams("again")},
		RequestState:  "s1",
	}, nil
}

// toolShed is a server shedding load in the SEP-2322 way: a result that
// reports input required but asks for nothing. The SDK labels it so because
// the request map is present, empty as it is.
func toolShed(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	return &mcp.CallToolResult{InputRequests: mcp.InputRequestMap{}}, nil
}

func serveSilent() error {
	dec := json.NewDecoder(os.Stdin)
	dec.UseNumber()
	enc := json.NewEncoder(os.Stdout)
	for {
		var msg map[string]any
		if err := dec.Decode(&msg); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		id, hasID := msg["id"]
		if !hasID {
			continue
		}
		method, _ := msg["method"].(string)
		resp := silentResponse(method, msg["params"], id)
		if resp == nil {
			continue
		}
		if err := enc.Encode(resp); err != nil {
			return err
		}
	}
}

// silentList answers a list method the way a server written against another
// SDK does: one item under key, and none of the cache fields.
func silentList(id any, key string, item map[string]any) map[string]any {
	return map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"result":  map[string]any{key: []map[string]any{item}},
	}
}

func silentResponse(method string, params, id any) map[string]any {
	switch method {
	case "initialize":
		version := ""
		if m, ok := params.(map[string]any); ok {
			version, _ = m["protocolVersion"].(string)
		}
		return map[string]any{
			"jsonrpc": "2.0",
			"id":      id,
			"result": map[string]any{
				"protocolVersion": version,
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]any{"name": SilentServerName, "version": "0.0.1"},
			},
		}
	case "tools/list":
		return map[string]any{
			"jsonrpc": "2.0",
			"id":      id,
			"result": map[string]any{
				"tools": []map[string]any{
					{"name": "echo", "inputSchema": map[string]any{"type": "object"}},
				},
			},
		}
	case "tools/call":
		return map[string]any{
			"jsonrpc": "2.0",
			"id":      id,
			"result": map[string]any{
				"content": []map[string]any{{"type": "text", "text": "silent echo"}},
			},
		}
	case "prompts/list":
		return silentList(id, "prompts", map[string]any{"name": "greet"})
	case "resources/list":
		return silentList(id, "resources", map[string]any{"uri": "silent://doc", "name": "doc", "mimeType": "text/plain"})
	case "resources/templates/list":
		return silentList(id, "resourceTemplates", map[string]any{"uriTemplate": "silent://users/{id}", "name": "user", "mimeType": "text/plain"})
	case "resources/read":
		uri, _ := params.(map[string]any)["uri"].(string)
		return map[string]any{
			"jsonrpc": "2.0",
			"id":      id,
			"result": map[string]any{
				"contents": []map[string]any{{"uri": uri, "mimeType": "text/plain", "text": "silent doc"}},
			},
		}
	case "ping":
		return map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{}}
	case "server/discover":
		return nil
	default:
		return map[string]any{
			"jsonrpc": "2.0",
			"id":      id,
			"error":   map[string]any{"code": -32601, "message": "method not found"},
		}
	}
}
