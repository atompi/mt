# mt：只留无状态的一套 实施计划

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 桥只剩无状态的一套：两代客户端共用一个上游，都由无状态处理器服务；有状态模式、会话链接和 `stateless` 配置项删除。

**Architecture:** 每座桥建一个 SDK 无状态处理器，包在 token 鉴权、跨站保护和一层“带上 HTTP 请求上下文”的小中间件里。桥只有一个链接、一个上游进程。旧客户端的请求由 SDK 合成的临时会话承载，走与新客户端相同的转发路径。做不到的事返回明确的错误：旧协议的订阅，向上游要补充输入的旧协议客户端。

**Tech Stack:** Go 1.27.5、go-sdk v1.9.1、`log/slog`。

**Spec:** docs/superpowers/specs/2026-12-26-mt-stateless-for-both-generations-design.md

## Global Constraints

以下每一条都适用于所有任务。

- 最终的处理器只有一个：`mcp.StreamableHTTPOptions{Stateless: true, PropagateRequestCancellation: true, Logger: <降级后的 logger>}`。处理链从外到内：token 鉴权 → `http.NewCrossOriginProtection().Handler(...)` → `withRequestContext(...)` → SDK 处理器。
- 配置里不再有 `stateless`。写着 `stateless:` 的配置启动失败，错误信息做三件事：点名桥（`mcps[<i>] (<name>)`）、点名这个字段、告诉用户删掉这一行。
- 每座桥只有一个上游进程，所有客户端共用。它退出之后，下一个请求重新启动它。
- 旧客户端的 `initialize` 得到的应答是上游的身份、能力和说明，协议版本按客户端请求的版本协商，不设 `Mcp-Session-Id`。GET 和 DELETE 一律 405，带着 `Mcp-Session-Id` 也一样。
- 明确报错的三件事：旧协议会话发来的 `resources/subscribe` 和 `resources/unsubscribe`；上游要求补充输入，而客户端说的是旧协议；上游过载，也就是返回“需要输入”却没有可问的东西的结果。
- 客户端断开响应流，上游调用就被取消，对新旧请求一样。旧客户端发的 `notifications/cancelled` 不生效，这是接受的限制，不为它写代码。
- 不改变 token 鉴权、上游的连接与代际判断、日志的去向和级别、守护进程。`bridge listening` 这一行去掉 `stateless=` 属性，其余日志行不变。
- 不留下不再被执行的代码，也不留下只为被删掉的代码服务的测试和常量。
- 测试驱动真实的子进程和真实的 HTTP 请求，不得往仓库目录里写文件。
- 这台机器上竞态检测需要 cgo：`CGO_ENABLED=1 go test -race -count=1 ./...`。

## Review Focus

1. 旧客户端断开连接，上游调用却跑到结束。按量计费的上游会白白消耗。任务 2 的 `TestBridge_CancelledLegacyCallCancelsUpstream`。
2. 旧客户端的订阅被接受，却永远收不到更新，上游上的订阅也永不释放。任务 3 的 `TestBridge_LegacySubscriptionIsRefused`。
3. 关闭桥的时候恰好有一个共用上游的连接在进行，留下进程。任务 4 的 `TestBridge_ShutdownDuringTheSharedConnectLeavesNoProcess`。
4. 一个旧客户端和一个新客户端同时使用一座桥，启动了两个上游，或者一个客户端收到了另一个的进度通知。任务 1 的 `TestBridge_LegacyAndModernClientsShareOneUpstream`。
5. 升级后旧配置报错，用户看不懂该怎么办。任务 5 的 `TestLoad_StatelessIsGoneAndSaysSo`。

---

### Task 1: 无状态桥接受旧客户端

**Files:**
- Modify: `internal/bridge/bridge.go`（`New` 里套模式检查的条件）, `internal/bridge/mode.go`（只留有状态桥的那条拒绝）, `internal/bridge/mode_test.go`, `internal/bridge/stateless_test.go`, `internal/bridge/notify_test.go`
- Create: `internal/bridge/legacy_client_test.go`
- Test: 上面列出的测试文件

**Interfaces:**
- Produces: `func checkMode(next http.Handler) http.Handler`，只剩有状态桥的那条拒绝。任务 4 把它整个删掉。
- 测试辅助（后面的任务都用）：`legacy_client_test.go` 里的测试使用现有的 `startBridge(t, behavior, true, nil)`、`connectLegacy`、`connectModern`、`post`、`initializeBody`、`collectProgress`、`recv`。本任务不改 `startBridge` 的签名。

- [ ] **Step 1: 写失败的测试**

新建 `internal/bridge/legacy_client_test.go`。这个文件收的是“旧客户端在这座桥上”的测试，任务 2 和任务 3 也往里加：

```go
package bridge

// The tests in this file drive the bridge with clients of the legacy
// generation, which start with initialize and expect a session.

func TestBridge_ServesLegacyClients(t *testing.T) {
	for _, behavior := range []string{testutil.Dual, testutil.Legacy} {
		t.Run(behavior, func(t *testing.T) {
			env := startBridge(t, behavior, true, nil)
			_, cs, err := testutil.ConnectLegacy(context.Background(), env.URL, env.Token, nil)
			if err != nil {
				t.Fatalf("a legacy client must connect: %v", err)
			}
			defer cs.Close()
			if got := cs.InitializeResult().ProtocolVersion; got != "2025-11-25" {
				t.Errorf("negotiated %q, want the version the client asked for", got)
			}
			if info := cs.InitializeResult().ServerInfo; info == nil || info.Name != testutil.ServerName {
				t.Errorf("initialize answered with %+v, want the upstream's identity", info)
			}
			if got := testutil.Call(t, context.Background(), cs, "echo", map[string]any{"name": "legacy"}); got != "hello legacy" {
				t.Errorf("echo = %q", got)
			}
			testutil.WaitLivePIDs(t, env.PidDir, 1)
		})
	}
}

func TestBridge_LegacyHandshakeAssignsNoSession(t *testing.T) {
	env := startBridge(t, testutil.Dual, true, nil)
	resp := post(t, context.Background(), env, initializeBody, nil)
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("initialize: status %d, body %s", resp.StatusCode, raw)
	}
	if sid := resp.Header.Get("Mcp-Session-Id"); sid != "" {
		t.Errorf("initialize assigned session id %q on a bridge that keeps no sessions", sid)
	}
	if !strings.Contains(string(raw), testutil.ServerName) {
		t.Errorf("initialize did not answer with the upstream's identity:\n%s", raw)
	}
	// A later request carries no session id, because there is none, and is served all the same.
	resp = post(t, context.Background(), env, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`, map[string]string{"MCP-Protocol-Version": "2025-11-25"})
	raw, _ = io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"echo"`) {
		t.Errorf("tools/list without a session: status %d, body %s", resp.StatusCode, raw)
	}
	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		req, err := http.NewRequestWithContext(context.Background(), method, env.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+env.Token)
		req.Header.Set("Accept", "text/event-stream")
		req.Header.Set("Mcp-Session-Id", "none-was-assigned")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("%s: status %d, want 405", method, resp.StatusCode)
		}
	}
}

func TestBridge_LegacyAndModernClientsShareOneUpstream(t *testing.T) {
	env := startBridge(t, testutil.Dual, true, nil)
	legacy := connectLegacy(t, env, nil)
	defer legacy.Close()
	modern := connectModern(t, env, nil)
	defer modern.Close()
	ctx := context.Background()
	for _, c := range []struct {
		name string
		cs   *mcp.ClientSession
	}{{"legacy", legacy}, {"modern", modern}} {
		if got := testutil.Call(t, ctx, c.cs, "echo", map[string]any{"name": c.name}); got != "hello "+c.name {
			t.Errorf("%s client: echo = %q", c.name, got)
		}
		testutil.WaitLivePIDs(t, env.PidDir, 1)
	}
}

func TestBridge_LegacyClientGetsProgressDuringTheCall(t *testing.T) {
	env := startBridge(t, testutil.Legacy, true, nil)
	copts, updates := collectProgress()
	_, cs, err := testutil.ConnectLegacy(context.Background(), env.URL, env.Token, copts)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	// The token is quoted back to the client on its own request's stream.
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "progress", Meta: mcp.Meta{"progressToken": "tok-1"}})
	if err != nil || testutil.Text(t, res) != "done" {
		t.Fatalf("a call with a progress token = %+v, %v", res, err)
	}
	for _, want := range []float64{1, 2} {
		got := recv(t, updates, "a progress notification")
		if fmt.Sprint(got.token) != "tok-1" || got.progress != want {
			t.Errorf("notification = %+v, want token tok-1 and progress %v", got, want)
		}
	}
}
```

`internal/bridge/stateless_test.go`：

- 删除 `TestStateless_RejectsLegacyClients`。
- `TestStateless_AuthRunsBeforeTheModeCheck` 改名为 `TestBridge_AuthRunsBeforeTheHandler`，内容不变。
- `TestStateless_FailedSharedConnectIsLoggedOnceWithTheCause` 改名为 `TestBridge_FailedSharedConnectIsLoggedWithItsCause`。两代都能说的客户端探测失败后会退回 `initialize`，它的每个请求都会触发一次连接，所以“只记一次”不再成立；要守的是每条记录都带着原因。断言改成：

```go
	logs := env.Logs.String()
	if !strings.Contains(logs, "upstream connect failed") {
		t.Errorf("the failed connect was not logged:\n%s", logs)
	}
	for _, line := range strings.Split(logs, "\n") {
		if strings.Contains(line, "connect failed") && !strings.Contains(line, "error=") {
			t.Errorf("a failed connect was logged without its cause: %s", line)
		}
	}
	if strings.Contains(logs, "no shared link") {
		t.Errorf("a second line without the cause was logged:\n%s", logs)
	}
```

`internal/bridge/mode_test.go`：删除 `TestCheckMode_StatelessRejectsLegacyClients` 和 `TestCheckMode_StatelessPassesModernRequests`。

`internal/bridge/notify_test.go`：删除 `TestStateful_ForwardsProgressNotifications`，上面的进度测试取代了它。

- [ ] **Step 2: 运行，确认失败**

Run: `CGO_ENABLED=1 go test -race -count=1 -run 'TestBridge_ServesLegacyClients|TestBridge_Legacy' ./internal/bridge/`
Expected: FAIL。旧客户端被 400 拒绝，报 `a legacy client must connect`。

- [ ] **Step 3: 实现**

- `mode.go`：`checkMode` 改成 `checkMode(next http.Handler) http.Handler`，只留有状态桥那条拒绝，逻辑和文案不动。无状态桥那条连同 `defaultProtocolVersion`、`unsupportedVersionError`、`rpcErrorObject` 一起删除。
- `bridge.go` 的 `New`：只在桥是有状态的时候套上它，`if !cfg.Stateless { h = checkMode(h) }`。
- `mode_test.go` 剩下的三个测试改用新签名。

- [ ] **Step 4: 运行，确认通过**

Run: `CGO_ENABLED=1 go test -race -count=1 ./...`
Expected: PASS

- [ ] **Step 5: 提交**

```bash
git add internal/bridge
git commit -m "feat: let legacy clients use a stateless bridge"
```

---

### Task 2: 旧客户端断开时取消上游调用

**Files:**
- Modify: `internal/bridge/bridge.go`（`New`，新的中间件）, `internal/bridge/relay.go`（`forward`）
- Test: `internal/bridge/legacy_client_test.go`

**Interfaces:**
- Produces:
  - `type requestContextKey struct{}`
  - `func withRequestContext(next http.Handler) http.Handler`：把这次 HTTP 请求自己的上下文放进请求的上下文里，再往下传。
  - `func requestContext(ctx context.Context) context.Context`：取出那个上下文；取不到就原样返回 `ctx`。

- [ ] **Step 1: 写失败的测试**

`internal/bridge/legacy_client_test.go` 追加：

```go
// The SDK ties a handler's context to the HTTP request only for requests of
// the new protocol, and a cancellation notification from a legacy client
// lands on a different temporary session. Without mt's own plumbing the
// upstream call would run to its end.
func TestBridge_CancelledLegacyCallCancelsUpstream(t *testing.T) {
	env := startBridge(t, testutil.Dual, true, nil)
	_, cs, err := testutil.ConnectLegacy(context.Background(), env.URL, env.Token, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "slow", Arguments: map[string]any{"ms": 5000}}); err == nil {
		t.Error("a cancelled call must fail")
	}
	marker := filepath.Join(env.PidDir, "cancelled")
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the upstream never observed the cancellation")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Errorf("the cancellation reached the upstream after %v", elapsed)
	}
}
```

- [ ] **Step 2: 运行，确认失败**

Run: `CGO_ENABLED=1 go test -race -count=1 -run 'TestBridge_CancelledLegacyCallCancelsUpstream' ./internal/bridge/`
Expected: FAIL，报 `the upstream never observed the cancellation`。探路时确认过，加上这段代码之前它就是这样失败的；加上之后 221 毫秒就到了上游。

- [ ] **Step 3: 实现**

`internal/bridge/bridge.go`：

```go
// requestContextKey is where withRequestContext keeps the HTTP request's
// own context.
type requestContextKey struct{}

// withRequestContext puts the HTTP request's own context where forward can
// find it. The SDK cancels a handler when its client disconnects only for
// requests of the new protocol; for the older ones the handler's context is
// kept apart from the request's, so the bridge carries the request's context
// along itself and forward runs the upstream call under that.
func withRequestContext(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := context.WithValue(r.Context(), requestContextKey{}, r.Context())
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// requestContext returns the HTTP request's context behind ctx, or ctx
// itself when there is none.
func requestContext(ctx context.Context) context.Context {
	if req, ok := ctx.Value(requestContextKey{}).(context.Context); ok {
		return req
	}
	return ctx
}
```

- `New` 里，紧贴着 SDK 处理器包上它。有状态模式还在，而这层包装在它上面行不通：有状态会话的上下文派生自建立会话的那个请求，之后的调用会找到那个早已结束的请求。所以暂时只包无状态的桥：

```go
	var h http.Handler = mcp.NewStreamableHTTPHandler(b.getServer, sdkOpts)
	if cfg.Stateless {
		h = withRequestContext(h)
	}
```

`internal/bridge/relay.go` 的 `forward`：上游调用的上下文改从 HTTP 请求的上下文派生，`callCtx, done := l.callContext(requestContext(ctx))`。

- [ ] **Step 4: 运行，确认通过**

Run: `CGO_ENABLED=1 go test -race -count=1 ./...`
Expected: PASS。有状态模式的测试一个都不能变红，那是“只包无状态的桥”这条限制的证明。

- [ ] **Step 5: 提交**

```bash
git add internal/bridge
git commit -m "fix: cancel the upstream call when a legacy client disconnects"
```

---

### Task 3: 两处明确报错

**Files:**
- Modify: `internal/bridge/notify.go`（`subscribe`、`unsubscribe`）, `internal/bridge/relay.go`（`relayMRTR`）
- Test: `internal/bridge/legacy_client_test.go`, `internal/bridge/reverse_test.go`

**Interfaces:**
- Consumes: 任务 1 的 `legacy_client_test.go` 和其中的客户端辅助函数。
- Produces:
  - `var errLegacySubscribe error`
  - `var errLegacyInput error`
  - `func requestIsModern(req interface{ GetSession() mcp.Session }) bool`
  - `func (l *link) relayMRTR(ctx context.Context, ss *mcp.ServerSession, call func() (mcp.Result, error)) (mcp.Result, error)`，调一次上游，不再循环。
- `fulfilInputRequests`、`fulfilInputRequest`、`maxInputRounds` 删除。

- [ ] **Step 1: 写失败的测试**

`internal/bridge/legacy_client_test.go` 追加四个测试。前两个是新行为，后两个从 `reverse_test.go` 搬过来，改成在无状态桥上用旧客户端跑：

```go
func TestBridge_LegacySubscriptionIsRefused(t *testing.T) {
	env := startBridge(t, testutil.Dual, true, nil)
	cs := connectLegacy(t, env, nil)
	defer cs.Close()
	err := cs.Subscribe(context.Background(), &mcp.SubscribeParams{URI: testutil.ResourceURI})
	if err == nil || !strings.Contains(err.Error(), "subscriptions cannot reach") {
		t.Fatalf("subscribe = %v, want an error saying subscriptions cannot reach a legacy client", err)
	}
	// Nothing may have reached the upstream either: its subscription would never be released.
	env.b.mu.Lock()
	l := env.b.shared
	env.b.mu.Unlock()
	l.subMu.Lock()
	defer l.subMu.Unlock()
	if len(l.subs) != 0 {
		t.Errorf("the upstream was subscribed to %v", slices.Collect(maps.Keys(l.subs)))
	}
}

func TestBridge_LegacyClientIsToldWhenTheUpstreamNeedsInput(t *testing.T) {
	env := startBridge(t, testutil.Dual, true, nil)
	cs := connectLegacy(t, env, nil)
	defer cs.Close()
	_, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "elicit_mrtr", Arguments: map[string]any{"message": "q"}})
	if err == nil || !strings.Contains(err.Error(), "needs input") {
		t.Fatalf("elicit_mrtr = %v, want an error saying the upstream needs input", err)
	}
}

// A result that reports input required while asking for nothing is the server
// shedding load; a client can only be told by an error.
func TestBridge_LoadSheddingIsAnError(t *testing.T) {
	env := startBridge(t, testutil.Dual, true, nil)
	cs := connectLegacy(t, env, nil)
	defer cs.Close()
	_, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "shed"})
	if err == nil || !strings.Contains(err.Error(), "the server is busy, retry later") {
		t.Errorf("err = %v, want the load-shedding error", err)
	}
}

// A tools/call that already carries inputResponses and requestState, which is
// what a client's own retry arrives with, must reach the upstream with them.
func TestBridge_ForwardsInputResponsesAlreadyOnTheRequest(t *testing.T) {
	env := startBridge(t, testutil.Dual, true, nil)
	cs := connectLegacy(t, env, nil)
	defer cs.Close()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{
		Name:           "elicit_mrtr",
		Arguments:      map[string]any{"message": "q"},
		InputResponses: mcp.InputResponseMap{"q": &mcp.ElicitResult{Action: "accept", Content: map[string]any{"answer": "42"}}},
		RequestState:   "s1",
	})
	if err != nil {
		t.Fatalf("a call carrying its own inputResponses: %v", err)
	}
	if got := testutil.Text(t, res); got != "action=accept answer=42" {
		t.Errorf("elicit_mrtr = %q, want the answer the request already carried", got)
	}
}
```

`internal/bridge/reverse_test.go`：删除 `TestStateful_InputRequiredWithNothingToAskIsAnError` 和 `TestStateful_ForwardsInputResponsesAlreadyOnTheRequest`，它们搬到了上面。文件里其余的测试和 `acceptElicitation` 本任务不动。

- [ ] **Step 2: 运行，确认失败**

Run: `CGO_ENABLED=1 go test -race -count=1 -run 'TestBridge_LegacySubscriptionIsRefused|TestBridge_LegacyClientIsToldWhenTheUpstreamNeedsInput' ./internal/bridge/`
Expected: FAIL。订阅返回成功，并且计了数；`elicit_mrtr` 的错误是 `no downstream session to relay the upstream's request to`，不是新的那条。

- [ ] **Step 3: 实现**

`internal/bridge/notify.go`：

```go
// errLegacySubscribe answers resources/subscribe and resources/unsubscribe
// from a session of the legacy generation: forwarded, the upstream would
// subscribe to a resource nobody listens to and never release it.
var errLegacySubscribe = errors.New("subscriptions cannot reach a client of protocol versions before 2026-07-28: this bridge keeps no sessions")

// requestIsModern reports whether req came from a session that speaks the new
// protocol. A legacy resources/subscribe arrives on a temporary session that
// says an old version; a modern listen arrives on one that says 2026-07-28.
func requestIsModern(req interface{ GetSession() mcp.Session }) bool {
	ss, _ := req.GetSession().(*mcp.ServerSession)
	return ss != nil && downstreamIsModern(ss)
}
```

`subscribe` 和 `unsubscribe` 的第一条语句都是 `if !requestIsModern(req) { return errLegacySubscribe }`。

`internal/bridge/relay.go`：

```go
// errLegacyInput answers a legacy client whose upstream needs input.
var errLegacyInput = errors.New("the upstream needs input, which a client of protocol versions before 2026-07-28 can only be asked for over a session; this bridge keeps none")

// relayMRTR forwards one of the calls that may come back asking for input. A
// downstream that speaks the new protocol fulfils the input requests and
// retries itself, so it gets every result as it came. A legacy one could be
// asked only over a session, which this bridge keeps none of, so it is told
// by an error; so is any client when the upstream sheds load, a result that
// reports input required while asking for nothing. ss is the session the
// request came from.
func (l *link) relayMRTR(ctx context.Context, ss *mcp.ServerSession, call func() (mcp.Result, error)) (mcp.Result, error) {
	res, err := call()
	if err != nil {
		return nil, err
	}
	ask, ok := inputRequired(res)
	if !ok || (ss != nil && downstreamIsModern(ss)) {
		return res, nil
	}
	if len(ask.requests) == 0 && ask.state == "" {
		return nil, errBusy
	}
	return nil, errLegacyInput
}
```

`forward` 里三处调用改成一次调用、不带输入答复的形状，例如 `tools/call`：

```go
		return l.relayMRTR(callCtx, ss, func() (mcp.Result, error) { return u.session.CallTool(callCtx, q) })
```

`q` 由 `callToolParams(p)` 得来，请求自带的 `inputResponses` 和 `requestState` 已经在里面。循环、`fulfilInputRequests`、`fulfilInputRequest`、`maxInputRounds`、`downstreamFor` 一并删除。

- [ ] **Step 4: 运行，确认通过**

Run: `CGO_ENABLED=1 go test -race -count=1 ./...`
Expected: PASS。`TestStateless_ModernClientHandlesInputRequests` 和 `TestStateless_ForwardsListChangedAndResourceUpdates` 必须照旧通过：新客户端仍拿到结果本身，`subscriptions/listen` 仍被订阅。

- [ ] **Step 5: 提交**

```bash
git add internal/bridge
git commit -m "feat: refuse what a legacy client cannot be served on a stateless bridge"
```

---

### Task 4: 删除有状态模式

**Files:**
- Modify: `internal/config/config.go`, `internal/bridge/bridge.go`, `internal/bridge/relay.go`, `internal/bridge/notify.go`, `internal/bridge/upstream.go`，以及 `internal/bridge/` 下每一个测试文件
- Delete: `internal/bridge/mode.go`, `internal/bridge/mode_test.go`, `internal/bridge/reverse_test.go`
- Test: `internal/bridge/` 下的测试文件，`internal/config/config_test.go` 不动

**Interfaces:**
- Consumes: 任务 1 到 3 的行为和 `legacy_client_test.go`。
- Produces:
  - `config.Bridge` 没有 `Stateless`。
  - `bridge.Options` 是 `struct { Logger *slog.Logger; ConnectTimeout time.Duration; Ready func() }`。
  - `Bridge` 只有一个链接：字段 `shared *link`，取法 `sharedLink()`，名字都不变。
  - `link` 没有 `shared`、`down`、`sid`、`initMu`、`finished` 这几个字段。
  - `func (l *link) upstreamClientOptions() *mcp.ClientOptions`，就是原来的 `sharedClientOptions`。
  - `func connectUpstream(ctx context.Context, cfg config.Bridge, clientOpts *mcp.ClientOptions, memo *eraMemo, timeout time.Duration, stderrLines func(line []byte)) (*upstream, error)`
  - `func dialUpstream(ctx context.Context, cfg config.Bridge, clientOpts *mcp.ClientOptions, sessionOpts *mcp.ClientSessionOptions, timeout time.Duration, stderrLines func(line []byte)) (*upstream, error)`
  - 测试辅助 `startBridge(t *testing.T, behavior string, tune func(*Options)) *testEnv`。
  - `minProtocolVersion` 挪到 `relay.go`。
  - `withRequestContext` 无条件套在 SDK 处理器外面。

- [ ] **Step 1: 先改测试**

这一步只动测试。改完之后包还能编译，但用新客户端的测试都会失败，因为生产代码还在按有状态模式建桥。

**`bridge_test.go`**

- `startBridge` 去掉 `stateless` 参数和配置里的 `Stateless` 字段，注释里不再提模式。全包的调用点跟着改：`legacy_client_test.go` 里原来传 `true` 的，直接去掉那个参数。
- `TestBridge_ServeReturnsWhenTheListenerFails`：配置字面量去掉 `Stateless: false`。
- `TestStateful_UpstreamStderrBecomesAWarnRecord` 和 `TestStateless_UpstreamStderrBecomesAWarnRecord` 合成一个 `TestBridge_UpstreamStderrBecomesAWarnRecord`，用旧客户端。
- `TestBridge_SDKSessionLinesAreLoggedAtDebug`：`run` 只跑一座桥，两代客户端各来一遍，五个会话日志行都要出现。去掉两处 `for _, stateless := range []bool{true, false}` 和那个 `continue`。

```go
	// run drives one bridge through requests that make the SDK log every
	// session line there is, from a client of each generation, and returns
	// what the bridge's logger wrote once Serve has returned.
	run := func(t *testing.T, level slog.Level) string {
		t.Helper()
		var buf bytes.Buffer
		out := &lockedWriter{w: &buf}
		env := startBridge(t, testutil.Dual, func(o *Options) {
			o.Logger = slog.New(slog.NewTextHandler(out, &slog.HandlerOptions{Level: level}))
		})
		modern := connectModern(t, env, nil)
		testutil.Call(t, context.Background(), modern, "echo", map[string]any{"name": "x"})
		modern.Close()
		legacy := connectLegacy(t, env, nil)
		if err := legacy.SetLoggingLevel(context.Background(), &mcp.SetLoggingLevelParams{Level: "info"}); err != nil {
			t.Fatal(err)
		}
		legacy.Close()
		if err := env.stop(); err != nil {
			t.Fatal(err)
		}
		out.mu.Lock()
		defer out.mu.Unlock()
		return buf.String()
	}
```

- `TestBridge_IdleConnectionsTimeOutButStreamsDoNot`：没有独立的事件流了，结尾那一段换成“一次进行中的调用跨越几个超时周期，照样跑完”。

```go
	// A request stream in progress across several timeouts still runs to its
	// end: it is an active connection, not an idle one.
	cs := connectLegacy(t, env, nil)
	defer cs.Close()
	ms := 3*idleTimeout.Milliseconds() + 200
	if got := testutil.Call(t, context.Background(), cs, "slow", map[string]any{"ms": ms}); got != "slow done" {
		t.Errorf("a call in progress across the idle timeouts = %q", got)
	}
```

- 追加：

```go
func TestBridge_LoggingDoesNotMentionAMode(t *testing.T) {
	env := startBridge(t, testutil.Legacy, nil)
	if logs := env.logs(); !strings.Contains(logs, `msg="bridge listening"`) {
		t.Errorf("the bridge's start is not logged:\n%s", logs)
	} else if strings.Contains(logs, "stateless=") {
		t.Errorf("the log still names a mode:\n%s", logs)
	}
}
```

**`lifecycle_test.go`**

- 删除这十二个测试和 `waitForLinks`：`TestStateful_OneProcessPerSession`、`TestStateful_UpstreamExitEndsTheSession`、`TestStateful_IdleSessionsAreReclaimed`、`TestStateful_ShutdownStopsEveryUpstream`、`TestStateful_FailedFirstPostLeavesNothingBehind`、`TestStateful_ShutdownDuringFirstConnectLeavesNoProcess`、`TestStateful_ClientGivingUpDuringFirstConnectLeavesNoProcess`、`TestStateful_ShutdownEndsACallInFlight`、`TestStateful_ShutdownEndsAnElicitationInFlight`、`TestStateful_DeleteEndsACallInFlight`、`TestStateful_InitializeWhoseUpstreamCannotStartLeavesNothingBehind`、`TestLink_SetUpstreamRefusesAFinishedLink`。
- 留下 `TestStateless_ShutdownEndsACallInFlight` 和辅助函数 `shortenShutdown`、`waitForFile`、`slowCallInFlight`、`checkTeardown`、`waitForLog`。
- 追加：

```go
// The shared connect holds the bridge's mutex, and Serve ends the lifetime
// context before it looks at the link, so a connect in flight is either
// stored and reclaimed, or fails and is never stored.
func TestBridge_ShutdownDuringTheSharedConnectLeavesNoProcess(t *testing.T) {
	env := startBridge(t, testutil.Silent, func(o *Options) { o.ConnectTimeout = 5 * time.Second })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req := mustRequest(t, ctx, env, initializeBody, nil)
	go func() {
		if resp, err := http.DefaultClient.Do(req); err == nil {
			resp.Body.Close()
		}
	}()
	testutil.WaitLivePIDs(t, env.PidDir, 1) // the probing process is up and the client is waiting on it
	start := time.Now()
	if err := env.stop(); err != nil {
		t.Fatalf("Serve returned %v", err)
	}
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Errorf("shutdown took %v while a shared connect was in flight", elapsed)
	}
	testutil.WaitLivePIDs(t, env.PidDir, 0)
}
```

**`notify_test.go`**：删除 `TestStateful_ForwardsLogMessages`、`TestStateful_ForwardsListChanged`、`TestStateful_ForwardsResourceUpdates`、`TestStateful_UntokenedNotificationsStillReachTheClient`、`TestStateful_ForwardsPromptAndResourceListChanged`、`TestNotifyListChangedBuildsASentinelForEveryKind`。关于进度令牌和消息先后的那八个单元测试、`collectProgress`、`recv`、`settleWaitsForHandling` 都留下。

**`relay_test.go`**：删除 `TestStateful_InitializeMirrorsUpstream`、`TestStateful_ClientCapabilitiesReachUpstream`、`TestStateful_CancelledCallCancelsUpstream`（任务 2 的测试取代了它）。其余留下。

**`reverse_test.go`**：删除整个文件。`acceptElicitation` 挪到 `stateless_test.go`，`TestStateless_ModernClientHandlesInputRequests` 用它。

**`stateless_test.go`**：删除 `TestStateful_DualEraClientFallsBackToInitialize` 和 `TestStateful_ModernVersionHeaderIsRejectedByTheBridge`。`TestSharedLink_DropsNotificationsBeforeTheProxyIsMounted` 里去掉 `shared: true`。追加：

```go
// A dual-era client probes with server/discover. The probe is answered now,
// so the client no longer falls back to initialize.
func TestBridge_DualEraClientIsServedModern(t *testing.T) {
	env := startBridge(t, testutil.Dual, nil)
	_, cs, err := testutil.ConnectModern(context.Background(), env.URL, env.Token, nil)
	if err != nil {
		t.Fatalf("a dual-era client must connect: %v", err)
	}
	defer cs.Close()
	if got := cs.InitializeResult().ProtocolVersion; got != minProtocolVersion {
		t.Errorf("negotiated %q, want the new protocol", got)
	}
	testutil.WaitLivePIDs(t, env.PidDir, 1)
}
```

**`mode_test.go`**：删除整个文件。

**改名**：保留下来的测试，名字里的 `TestStateless_` 统一换成 `TestBridge_`，全包都是。`TestSharedLink_` 不动。

`upstream_test.go` 和 `sharedClientOptions()` 的调用点这一步不动：它们依赖的签名要等下一步的生产代码改了才存在。

- [ ] **Step 2: 运行，确认失败**

Run: `CGO_ENABLED=1 go vet ./internal/bridge/ && CGO_ENABLED=1 go test -race -count=1 -run 'TestBridge_|TestStateless_' ./internal/bridge/`
Expected: 编译通过，测试 FAIL。新客户端被 400 拒绝，`TestBridge_LoggingDoesNotMentionAMode` 报日志里还有 `stateless=`。

- [ ] **Step 3: 实现**

按下面的顺序改。每改完一个文件就跑一次 `go build ./...`，全改完再跑测试。

1. `internal/config/config.go`：删除 `Stateless` 字段。严格解析会让带 `stateless:` 的配置在这里就以 yaml 自己的措辞失败，任务 5 换成明确的提示。
2. 删除 `internal/bridge/mode.go`，把 `minProtocolVersion` 挪到 `relay.go`。
3. `bridge.go`：
   - `Options` 去掉 `SessionTimeout`，`New` 里它的默认值和 `defaultSessionTimeout` 一起删除。
   - `New` 只建一个处理器：

     ```go
     	sdkOpts := &mcp.StreamableHTTPOptions{
     		Stateless:                    true,
     		PropagateRequestCancellation: true,
     		Logger:                       b.sdkLogger(),
     	}
     	var h http.Handler = withRequestContext(mcp.NewStreamableHTTPHandler(b.getServer, sdkOpts))
     	h = http.NewCrossOriginProtection().Handler(h)
     	h = bearerAuth(cfg.Name, cfg.Token, o.Logger, h)
     ```

   - `Listen` 的日志行去掉 `stateless` 属性。
   - `Bridge` 去掉 `links` 这个表，`shared` 字段和它的注释留下。
   - `shutdown` 只回收共用链接：锁里取出 `b.shared`，不为 nil 就 `wg.Go(shared.release)`，后面的等待、超时告警、关闭 HTTP 服务器都不变。`Serve` 的注释改成“关闭共用的上游”。
   - `getServer` 只留返回共用链接的那一段。
   - 删除 `remember`、`forget`、`linkForSession`、`endCallsOnDelete`、`sessionIDHeader`。
4. `relay.go`：
   - `link` 去掉 Interfaces 里列的五个字段。`newLink` 删除，`sharedLink` 自己构造链接。
   - `setUpstream` 不再判断 `finished`，直接绑定并记日志。
   - 删除 `sessionID`、`adopt`、`abandon`、`awaitDownstream`、`reclaim`、`initialize`、`clientIdentity`、`upstreamClientOptionsFor`、`mirrorInitialize`、`errSessionEnded`。
   - `finish` 不再关下游会话：结束调用，关上游并记退出，关掉代理服务器上所有的会话，`close(l.done)`。不再有 `b.forget(l)`。
   - `middleware` 不再 `adopt`，`methodInitialize` 直接 `return next(ctx, methodInitialize, req)`。
   - `sharedClientOptions` 改名 `upstreamClientOptions`，注释里不再与另一套选项比较。`TestSharedLink_DropsNotificationsBeforeTheProxyIsMounted` 里的调用跟着改名。
   - `errNoUpstream` 的文案改成 `no upstream is connected for this bridge; send %s again`，旧文案提到的 `initialize` 已经不存在。
5. `notify.go`：
   - `route` 只走进度令牌那一条，找不到要送达的请求就丢弃。
   - 删除 `downstream`、`errNoDownstream`、`notifyListChanged`、三个 `refuseSentinel` 函数、`sentinelName`、`sentinelURI`、`errSentinel`、`elicit`、`createMessage`、`relayRootsList`、`declaredRoots`。
   - `listChanged` 直接调 `announceListChanged`。
   - `subscribe` 和 `unsubscribe` 去掉 `!l.shared` 的分支。
6. `upstream.go`：`connectUpstream` 和 `dialUpstream` 按 Interfaces 改签名。身份一律是 mt 自己的；上游客户端的接收中间件只剩计数的那一个。`sharedLink` 的调用跟着改。`upstream_test.go` 里九处调用去掉 `impl` 和 `receive` 这两个实参，例如 `connectUpstream(context.Background(), cfg, nil, memo, 10*time.Second, nil)`。

- [ ] **Step 4: 运行，确认通过**

Run: `CGO_ENABLED=1 go test -race -count=1 ./... && go vet ./... && gofmt -l .`
Expected: 测试 PASS，`vet` 和 `gofmt` 没有输出。

Run: `GOOS=windows go build -o /dev/null . && GOOS=darwin GOARCH=arm64 go build ./...`
Expected: 没有输出。

- [ ] **Step 5: 提交**

```bash
git add internal
git commit -m "feat: serve every client without sessions and drop the stateless switch"
```

---

### Task 5: 旧配置的明确提示

**Files:**
- Modify: `internal/config/config.go`
- Test: `internal/config/config_test.go`

**Interfaces:**
- Consumes: 任务 4 删掉了 `config.Bridge` 的 `Stateless`。
- Produces: 写着 `stateless:` 的配置在 `Load` 时返回的错误，形如 `mcps[0] (abc): "stateless" is no longer a setting, every bridge serves both protocol generations without sessions; delete this line`。桥没有名字时位置是 `mcps[0]`，与现有的位置写法一致。

- [ ] **Step 1: 写失败的测试**

`internal/config/config_test.go` 追加：

```go
func TestLoad_StatelessIsGoneAndSaysSo(t *testing.T) {
	for _, tt := range []struct{ name, yaml, want string }{
		{"named bridge", oneValid + "  stateless: true\n", `mcps[0] (a): "stateless" is no longer a setting`},
		{"second bridge", oneValid + "- name: b\n  listen: 127.0.0.1:8081\n  token: t\n  stateless: false\n  cmd: x\n", `mcps[1] (b): "stateless" is no longer a setting`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Load(writeFile(t, tt.yaml, 0o600))
			if err == nil || !strings.Contains(err.Error(), tt.want) || !strings.Contains(err.Error(), "delete this line") {
				t.Fatalf("err = %v, want it to name the bridge and the field and say to delete the line", err)
			}
		})
	}
}
```

- [ ] **Step 2: 运行，确认失败**

Run: `go test ./internal/config/ -run TestLoad_StatelessIsGoneAndSaysSo`
Expected: FAIL。错误是 yaml 自己的措辞，`field stateless not found in type config.Bridge`，没有说该怎么办。

- [ ] **Step 3: 实现**

- `Load` 在严格解码之前，先把同一份文档宽松地解码一次，只看每座桥有没有 `stateless` 这个键：解码进 `struct { MCPs []map[string]any `yaml:"mcps"` }`，出错不影响后面。发现第一个带这个键的桥，就按 Interfaces 里的文案返回错误。
- 严格解码和校验照旧。

- [ ] **Step 4: 运行，确认通过**

Run: `go test ./internal/config/`
Expected: PASS

- [ ] **Step 5: 提交**

```bash
git add internal/config
git commit -m "feat: say what to do when a configuration still sets stateless"
```

---

### Task 6: 文档与真实客户端联调

**Files:**
- Modify: `README.md`, `README.en.md`, `config.example.yaml`, `docs/superpowers/specs/2026-12-24-mt-stdio-http-bridge-design.md`（主设计）, `docs/superpowers/specs/2026-12-26-mt-stateless-for-both-generations-design.md`（新设计）

**Interfaces:**
- Consumes: 任务 1 到 5 的行为。本任务只改文档和示例配置；联调发现缺陷时才改代码，改了要补测试并在报告里说明。

- [ ] **Step 1: 示例配置**

`config.example.yaml`：删掉两座桥的 `stateless` 行和解释两种模式的注释。两座桥的其它内容不动。

- [ ] **Step 2: README**

两份 README 逐节对应，按下面的清单改。中文版的节名如下，英文版改对应的节。

1. “特性”：
   - 讲两代协议的那一条改成：两代 MCP 协议都支持，同一座桥同时服务以 `initialize` 开头的客户端和声明 2026-07-28 的客户端，不用配置。
   - 讲透明性的那一条去掉“上游发起的请求”和笼统的“多轮请求”，改为：工具、提示、资源、进度通知和取消都原样转发。
   - 讲上游进程的那一条改成：每座桥一个上游进程，所有客户端共用，退出后自动重启。
2. “配置”：示例 YAML 和字段表去掉 `stateless`。加一句：旧的配置里如果还写着 `stateless`，mt 会报错并提示删掉这一行。
3. “选择模式”整节删掉，换成“工作方式”，写清这几件事：
   - 桥不保留会话。所有客户端共用一个上游进程，上游里的状态也是共用的。
   - 以 `initialize` 开头的客户端照常握手，拿不到会话 id。工具、提示、资源、补全可用，进度通知在一次调用的响应流里送达。
   - 声明 2026-07-28 的客户端走新的一代。两代都能说的客户端会走新的一代。
   - 旧客户端拿不到的：各自的上游、独立的事件流（GET 返回 405）、`DELETE`（405）、`notifications/cancelled`（要取消就断开那次请求）、请求之外的列表变更通知、上游的提问和采样。
   - 旧客户端发 `resources/subscribe` 会得到一个说明情况的错误。
   - 上游主动发起的采样、提问、读根目录，对任何客户端都不可用。
   - 要让客户端彼此隔离，就给它们各配一座桥，用不同的端口和 token 指向同一个上游命令。
4. “连接客户端”：curl 的例子去掉会话 id 和 `DELETE` 那一步。Inspector 的说明改成三种 `--protocol-era` 设置都能连同一座桥。
5. “安全”：加一条，一座桥上的所有客户端共用一个 token 和一个上游，上游里的登录信息、对话记录对它们都可见。
6. “已知限制”：按新设计第 7 节重写。删掉只对有状态桥成立的那几条。
7. “开发”：测试的耗时如实更新。

- [ ] **Step 3: 主设计**

`docs/superpowers/specs/2026-12-24-mt-stdio-http-bridge-design.md` 文首的关联处加一段：从 2026-12-26 起桥不再有模式和会话，以新设计为准；并列出被取代的小节：5.1 的 `stateless`、5.3 的模式检查、5.5 里为旧客户端翻译输入请求的那一段、5.6、5.7 里关于下游会话的部分、5.8、第 7 节里与会话有关的限制。

- [ ] **Step 4: 用真实二进制联调**

全部在仓库外的一个临时目录里进行，用完删掉。只按进程号停自己启动的进程，守护进程用 `--stop` 停。

1. `go build -o <临时目录>/mt .`，不往仓库的 `bin/` 里写。
2. 配置里一座桥，上游是 `npx -y @modelcontextprotocol/server-everything`，token 用占位值，日志文件指到临时目录。
3. `mt -d`：立刻返回，退出码 0。`mt --status`：`running (pid N)`。
4. Inspector 以 `--protocol-era legacy` 连接：`tools/list` 列出工具，`tools/call echo` 成功。再以 `auto` 和 `modern` 各连一次，`tools/list` 成功。
5. curl 走旧协议的握手：`initialize` 得到 200，应答头里没有 `Mcp-Session-Id`，应答里有上游的名字；不带会话 id 的 `tools/list` 成功；带 `Mcp-Session-Id` 的 GET 和 DELETE 得到 405。
6. 日志文件里 `upstream process started` 只有一行：以上所有客户端共用了一个上游进程。日志里搜不到 token。
7. `mt --stop`：`stopped (pid N)`。之后 `mt --status` 是 `not running`，pid 文件不在了，日志里记的那个上游进程也不在了。
8. 一份带着 `stateless: true` 的旧配置：`mt --status --config <它>` 以退出码 1 结束，stderr 是任务 5 的那条提示。

- [ ] **Step 5: 收尾检查、记录并提交**

Run: `gofmt -l . && go vet ./... && CGO_ENABLED=1 go test -race -count=1 ./...`
Expected: `gofmt` 和 `go vet` 没有输出，测试 PASS

新设计文档末尾加一节「11. 联调记录」，写明日期、步骤、结果，以及联调中发现并修掉的问题，没有就写没有。然后提交：

```bash
git add README.md README.en.md config.example.yaml docs/superpowers/specs
git commit -m "docs: describe the sessionless bridge, and record the end-to-end run"
```
