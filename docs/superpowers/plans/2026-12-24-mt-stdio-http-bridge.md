# mt：stdio MCP → HTTP MCP 桥接 实施计划

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** 实现设计文档描述的 `mt`：读取 YAML 配置，把每个本地 stdio MCP server 暴露成带 bearer token 鉴权的 Streamable HTTP 端点。

**Architecture:** 每个配置条目是一个桥。桥对 HTTP 客户端是官方 Go SDK 的服务端（`StreamableHTTPHandler`），对 stdio 进程是 SDK 的客户端（`CommandTransport`），中间用 SDK 服务端上的一个接收中间件转发请求、回传结果。有状态模式每个 HTTP 会话独占一个子进程；无状态模式所有请求共用一个。

**Tech Stack:** Go 1.27.5、`github.com/modelcontextprotocol/go-sdk` v1.9.1、`go.yaml.in/yaml/v3` v3.0.4、cobra。

**Spec:** `docs/superpowers/specs/2026-12-24-mt-stdio-http-bridge-design.md`

## Global Constraints

以下每一条都适用于所有任务。

- 依赖只能是 `github.com/modelcontextprotocol/go-sdk` v1.9.1 和 `go.yaml.in/yaml/v3` v3.0.4，不引入其它 MCP 实现。配置解析不用 viper。
- MCP 端点路径只有 `/mcp`（精确匹配），其它路径 404。
- 鉴权：`Authorization: Bearer <token>`，`Bearer` 大小写不敏感。比较方式是先用 `crypto/sha256` 摘要，再 `subtle.ConstantTimeCompare`。失败返回 401，带 `WWW-Authenticate: Bearer realm="mt"`；请求带了 token 但不对时追加 `, error="invalid_token"`。鉴权在读请求体之前完成。
- 模式检查（在鉴权之后）：
  - 无状态桥：`MCP-Protocol-Version` 缺失或早于 `2026-07-28` → 400，响应体是 JSON-RPC 错误，`error.code` 为 `mcp.CodeUnsupportedProtocolVersion`（-32022），`error.data` 为 `mcp.UnsupportedProtocolVersionData{Supported: []string{"2026-07-28"}, Requested: <请求头，缺失时 "2025-03-26">}`，`id` 为 `null`，消息里说明这座桥是无状态的。
  - 有状态桥：`Mcp-Method` 请求头为 `server/discover`，或 `MCP-Protocol-Version` 请求头不早于 2026-07-28 → 400，纯文本，说明这座桥只服务旧协议版本。（终审修复补：后一个条件是补上的，原先这种请求交给 SDK 回 -32022 并记一条 warn。）
- HTTP 处理链从外到内：`bearerAuth` → `checkMode` → `http.NewCrossOriginProtection().Handler(...)` → `mcp.NewStreamableHTTPHandler(getServer, opts)`。不要设置 `DisableLocalhostProtection`。
- `StreamableHTTPOptions`：`Stateless` 取自配置；有状态模式设 `SessionTimeout`；无状态模式设 `PropagateRequestCancellation: true`（规范要求把客户端断开响应流当作取消，SDK 这一项默认是关的）；其余默认。
- 上游连接：先按默认方式 `Client.Connect`（SDK 会先探测 `server/discover`）；超时则终止子进程，换新子进程用 `&mcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"}` 重试；重试成功后在本桥内记住。连接超时默认 60 秒，有状态会话空闲超时默认 1 小时，都是常量，通过 `Options` 可替换。连接操作绑定桥的 ctx，不绑定 HTTP 请求的 ctx。
- 每个上游客户端都设 `MultiRoundTrip: &mcp.MultiRoundTripOptions{Disabled: true}`。
- 有状态模式的代理 Server 用占位值 `Capabilities: &mcp.ServerCapabilities{}`，真正的值在 `initialize` 结果里改写。
- 进度 token：下游请求里的 token 在 `params._meta.progressToken`，参数类型的 `GetProgressToken()` 读的就是它。代理生成的 token 必须是 Go `string`（SDK 的 `SetProgressToken` 遇到其它类型会 panic）。上游的进度通知不同：token 在 `*mcp.ProgressNotificationParams` 的 `ProgressToken` 字段上（协议把它放在 params 顶层），`_meta` 里可能另有一份；这个类型没有 `GetProgressToken` 和 `SetProgressToken` 方法。还原下游的原始 token 时直接给字段和 `_meta` 赋值。日志通知的 token 只可能出现在 `_meta` 里。
- 转发时从 `_meta` 里删掉 `mcp.MetaKeyProtocolVersion`，其余键原样保留。
- 任何 HTTP 请求的内容都不能影响子进程的命令、参数或环境变量。子进程环境 = `os.Environ()` 加配置的 `env`。
- token、工具参数、请求体永远不写日志，token 不传给上游。上游 stderr 每行加 `[name] ` 前缀后写到 `Options.Stderr`。
- 测试要驱动真实的子进程和真实的 HTTP 请求。只有 `bearerAuth` 和 `checkMode` 用 `httptest`。

## Review Focus

以下是规范隐含、但最容易伤到使用者的五种输入。每一条都配有测试，挂在负责该段代码的任务里。

1. 和真 token 只差一点点的凭证（前缀、多一位、尾部空格、别的 scheme、大小写不同的 scheme）→ 一律 401，且日志里不出现凭证。Task 3 `TestBearerAuth`。
2. 客户端在第一次上游连接还没完成时就放弃 → 进程不能残留，探测结果照样记住。Task 7 `TestStateful_ClientGivingUpDuringFirstConnectLeavesNoProcess`。
3. 第一个 POST 不是 `initialize`，或者请求体根本不是 JSON → 返回 4xx，不留会话和进程。Task 7 `TestStateful_FailedFirstPostLeavesNothingBehind`。
4. 上游进程在有请求进行时退出（无状态模式）→ 该请求失败而不是挂死，下一个请求自动用新进程成功。Task 10 `TestStateless_RestartsUpstreamAfterItExits`。
5. 客户端声明的协议版本比代理认识的任何版本都新 → 得到干净的 400 错误，桥继续正常工作。Task 10 `TestStateless_UnknownFutureVersionGetsACleanError`。

---

## 文件结构

| 文件 | 职责 |
| --- | --- |
| `internal/config/config.go` | 配置类型、严格解码、校验 |
| `internal/testutil/upstream.go` | 测试夹具：模拟各种 stdio 上游 server 的辅助进程 |
| `internal/testutil/client.go` | 测试夹具：连到桥的 HTTP MCP 客户端 |
| `internal/bridge/auth.go` | `bearerAuth` 中间件 |
| `internal/bridge/mode.go` | `checkMode` 中间件 |
| `internal/bridge/upstream.go` | 启动子进程、带代际判断的连接、感知退出 |
| `internal/bridge/relay.go` | 代理 Server 的构造和转发中间件 |
| `internal/bridge/notify.go` | 上游到下游的通知、进度 token 登记表、上游发起的请求 |
| `internal/bridge/bridge.go` | 桥本身：监听、HTTP 处理链、会话跟踪、关闭 |
| `cmd/root.go` | 命令行：参数、配置路径、日志、信号 |

---

### Task 1: 配置加载

**Files:**
- Create: `internal/config/config.go`
- Test: `internal/config/config_test.go`
- Modify: `go.mod`, `go.sum`

**Interfaces:**
- Produces:
  - `type Bridge struct { Name, Listen, Token string; Stateless bool; Cmd string; Args []string; Env []map[string]string }`（yaml 标签同名小写）
  - `type Root struct { MCPs []Bridge }`（yaml 标签 `mcps`）
  - `func Load(path string) (Root, error)`
  - `func (r Root) Validate() error`
  - `func (b Bridge) EnvList() []string`，按配置顺序返回 `KEY=VALUE`

- [ ] **Step 1: 加依赖**

Run: `go get go.yaml.in/yaml/v3@v3.0.4`

- [ ] **Step 2: 写失败的测试**

`internal/config/config_test.go`：

```go
const userSample = `mcps:
- name: abc
  listen: 0.0.0.0:8080
  token: secret
  stateless: false
  cmd: npx
  args:
  - abc
  - --mcp
  env:
  - ABC: abc
  - BCD: bcd
- name: bcd
  listen: 0.0.0.0:8081
  token: secret
  stateless: true
  cmd: npx
  args:
  - bcd
  - --mcp
  env:
  - ABC: abc
  - BCD: bcd
`

func TestLoad_DecodesUserSample(t *testing.T) {
	got, err := Load(writeFile(t, userSample, 0o600))
	if err != nil {
		t.Fatal(err)
	}
	if len(got.MCPs) != 2 {
		t.Fatalf("got %d bridges, want 2", len(got.MCPs))
	}
	abc, bcd := got.MCPs[0], got.MCPs[1]
	if abc.Name != "abc" || abc.Listen != "0.0.0.0:8080" || abc.Token != "secret" || abc.Stateless {
		t.Errorf("first bridge decoded as %+v", abc)
	}
	if !bcd.Stateless || !slices.Equal(bcd.Args, []string{"bcd", "--mcp"}) {
		t.Errorf("second bridge decoded as %+v", bcd)
	}
	want := []map[string]string{{"ABC": "abc"}, {"BCD": "bcd"}}
	if !reflect.DeepEqual(bcd.Env, want) {
		t.Errorf("env = %#v, want %#v (key case must survive)", bcd.Env, want)
	}
}

func TestLoad_UnknownFieldIsError(t *testing.T) {
	_, err := Load(writeFile(t, "mcps:\n- name: a\n  stateles: true\n", 0o600))
	if err == nil || !strings.Contains(err.Error(), "stateles") {
		t.Fatalf("want an error naming the unknown field, got %v", err)
	}
}

const oneValid = "mcps:\n- name: a\n  listen: 127.0.0.1:8080\n  token: t\n  cmd: x\n"

func TestValidate_ReportsTheLocation(t *testing.T) {
	tests := []struct{ name, yaml, want string }{
		{"no entries", "mcps: []\n", "at least one"},
		{"missing name", "mcps:\n- listen: 127.0.0.1:8080\n  token: t\n  cmd: x\n", "mcps[0]: name"},
		{"missing token", oneValid + "- name: b\n  listen: 127.0.0.1:8081\n  cmd: x\n", "mcps[1] (b): token"},
		{"missing cmd", oneValid + "- name: b\n  listen: 127.0.0.1:8081\n  token: t\n", "mcps[1] (b): cmd"},
		{"listen without port", "mcps:\n- name: a\n  listen: 8080\n  token: t\n  cmd: x\n", "mcps[0] (a): listen"},
		{"port out of range", "mcps:\n- name: a\n  listen: 127.0.0.1:70000\n  token: t\n  cmd: x\n", "mcps[0] (a): listen"},
		{"duplicate name", oneValid + "- name: a\n  listen: 127.0.0.1:8081\n  token: t\n  cmd: x\n", `mcps[1] (a): duplicate name "a"`},
		{"duplicate listen", oneValid + "- name: b\n  listen: 127.0.0.1:8080\n  token: t\n  cmd: x\n", `mcps[1] (b): duplicate listen "127.0.0.1:8080"`},
		{"token with space", "mcps:\n- name: a\n  listen: 127.0.0.1:8080\n  token: two words\n  cmd: x\n", "mcps[0] (a): token"},
		{"env entry with two keys", oneValid + "  env:\n  - ABC: abc\n    BCD: bcd\n", "mcps[0] (a): env entry must have exactly one key"},
		{"env entry with empty key", oneValid + "  env:\n  - \"\": v\n", "mcps[0] (a): env key must not be empty"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Load(writeFile(t, tt.yaml, 0o600))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("want error containing %q, got %v", tt.want, err)
			}
		})
	}
}

func TestEnvList(t *testing.T) {
	b := Bridge{Env: []map[string]string{{"ABC": "abc"}, {"BCD": "bcd"}}}
	if got := b.EnvList(); !slices.Equal(got, []string{"ABC=abc", "BCD=bcd"}) {
		t.Fatalf("EnvList() = %q", got)
	}
}
```

`writeFile(t, content string, perm fs.FileMode) string` 把内容写进 `t.TempDir()` 下的 `config.yaml`，设好权限，返回路径。

- [ ] **Step 3: 运行，确认失败**

Run: `go test ./internal/config/`
Expected: FAIL，编译错误 `undefined: Load`

- [ ] **Step 4: 实现 `internal/config/config.go`**

- `Load`：读文件，`yaml.NewDecoder` 且 `KnownFields(true)`，解码到 `Root`，再调用 `Validate()`。
- `Validate` 的规则与错误信息：
  - 没有条目：`mcps must list at least one bridge`。
  - 每条错误写成 `mcps[<下标>]`，名称非空时接 ` (<name>)`，再接 `: ` 和具体信息。
  - `name`、`token`、`cmd` 非空：`name must not be empty` 等。
  - `listen`：`net.SplitHostPort` 成功且端口是 1 到 65535 的整数，否则 `listen must be host:port with a port from 1 to 65535`。
  - `token` 不含空白和控制字符：`token must not contain whitespace or control characters`。
  - 重复：`duplicate name %q`、`duplicate listen %q`。
  - `env` 的每项恰好一个键、键非空：信息见测试。

- [ ] **Step 5: 运行，确认通过**

Run: `go test ./internal/config/`
Expected: PASS

- [ ] **Step 6: 提交**

```bash
git add internal/config go.mod go.sum
git commit -m "feat: load bridge configuration from strict YAML"
```

---

### Task 2: 上游测试夹具

**Files:**
- Create: `internal/testutil/upstream.go`, `internal/testutil/client.go`
- Test: `internal/testutil/upstream_test.go`
- Modify: `go.mod`, `go.sum`

**Interfaces:**
- Produces（后续所有桥测试都依赖）:
  - `const EnvBehavior = "MT_TEST_UPSTREAM"`、`const EnvPiddir = "MT_TEST_UPSTREAM_PIDDIR"`
  - 行为常量：`Dual = "dual"`、`Legacy = "legacy"`、`Modern = "modern"`、`Silent = "silent"`、`Dead = "dead"`
  - 固定值：`ServerName = "test-upstream"`、`ServerVersion = "1.2.3"`、`Instructions = "test instructions"`、`SilentServerName = "silent-upstream"`、`ClientName = "test-client"`、`ResourceURI = "test://doc"`、`DocBody = "doc body"`、`FailCode int64 = 4242`
  - `var ToolNames = []string{"add_tool", "crash", "echo", "elicit_legacy", "elicit_mrtr", "fail", "log", "progress", "roots", "sample", "slow", "touch"}`（终审时已是 16 个：任务 9 加了 `elicit_forever`、`shed`，终审修复加了 `add_prompt`、`add_resource`。）
  - `func Command(behavior, piddir string) (cmd string, args []string, env []map[string]string)`：把当前测试二进制当作上游，`env` 是两个单项映射。
  - `func Transport(behavior, piddir string) *mcp.CommandTransport`：直接连上游用的 stdio 传输。
  - `func IsHelper() bool`、`func RunHelper() error`：`RunHelper` 在标准输入关闭前不返回。
  - `func LivePIDs(piddir string) []int`、`func WaitLivePIDs(t testing.TB, piddir string, want int) []int`：每 50 毫秒轮询，最多 10 秒。
  - `func ToolNamesOf(tools []*mcp.Tool) []string`：排序后的工具名。
  - `func Text(t testing.TB, res *mcp.CallToolResult) string`：第一个内容块的文本；`res` 为 `nil` 时 `t.Fatal`。
  - `func Call(t testing.TB, ctx context.Context, cs *mcp.ClientSession, name string, args map[string]any) string`：调用工具，出错时 `t.Fatal`，返回 `Text` 的结果。
  - `func HTTPClient(token string) *http.Client`：每个请求带 `Authorization: Bearer <token>`。
  - `func ConnectLegacy(ctx context.Context, url, token string, copts *mcp.ClientOptions) (*mcp.Client, *mcp.ClientSession, error)`：用 `ClientSessionOptions{ProtocolVersion: "2025-11-25"}` 连接，客户端身份是 `{Name: ClientName, Version: "0.0.1"}`。
  - `func ConnectModern(ctx context.Context, url, token string, copts *mcp.ClientOptions) (*mcp.Client, *mcp.ClientSession, error)`：同上，但 `ClientSessionOptions` 传 `nil`。

- [ ] **Step 1: 加依赖**

Run: `go get github.com/modelcontextprotocol/go-sdk@v1.9.1 && go mod tidy`

- [ ] **Step 2: 写失败的测试**

`internal/testutil/upstream_test.go`：

```go
func TestHelper_SDKBehaviorsServeTheFixture(t *testing.T) {
	for _, b := range []string{Dual, Legacy, Modern} {
		ctx := context.Background()
		cs, err := mcp.NewClient(&mcp.Implementation{Name: "t", Version: "0"}, nil).Connect(ctx, Transport(b, t.TempDir()), nil)
		if err != nil {
			t.Fatalf("%s: %v", b, err)
		}
		res, err := cs.ListTools(ctx, nil)
		if err != nil {
			t.Fatalf("%s: %v", b, err)
		}
		if got := ToolNamesOf(res.Tools); !slices.Equal(got, ToolNames) {
			t.Errorf("%s: tools %v, want %v", b, got, ToolNames)
		}
		if cs.InitializeResult().ServerInfo.Name != ServerName {
			t.Errorf("%s: serverInfo %+v", b, cs.InitializeResult().ServerInfo)
		}
		cs.Close()
	}
}

func TestHelper_SilentIgnoresDiscoverButAnswersInitialize(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	probe := Transport(Silent, dir)
	done := make(chan struct{})
	go func() {
		defer close(done)
		if cs, err := mcp.NewClient(&mcp.Implementation{Name: "t", Version: "0"}, nil).Connect(ctx, probe, nil); err == nil {
			cs.Close()
		}
	}()
	select {
	case <-done:
		t.Fatal("Silent answered the server/discover probe")
	case <-time.After(2 * time.Second):
	}
	// Kill the recorded pid instead of probe.Command.Process: the latter races
	// with cmd.Start() running on the goroutine above.
	syscall.Kill(WaitLivePIDs(t, dir, 1)[0], syscall.SIGKILL)

	cs, err := mcp.NewClient(&mcp.Implementation{Name: "t", Version: "0"}, nil).
		Connect(ctx, Transport(Silent, dir), &mcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	if cs.InitializeResult().ServerInfo.Name != SilentServerName {
		t.Errorf("serverInfo %+v", cs.InitializeResult().ServerInfo)
	}
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "echo"})
	if err != nil || res.Content[0].(*mcp.TextContent).Text != "silent echo" {
		t.Fatalf("echo = %+v, %v", res, err)
	}
}

func TestHelper_DeadNeverAnswers(t *testing.T) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		if cs, err := mcp.NewClient(&mcp.Implementation{Name: "t", Version: "0"}, nil).
			Connect(context.Background(), Transport(Dead, t.TempDir()), &mcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"}); err == nil {
			cs.Close()
		}
	}()
	select {
	case <-done:
		t.Fatal("Dead answered")
	case <-time.After(time.Second):
	}
}

func TestHelper_RecordsItsProcessAndStderr(t *testing.T) {
	dir := t.TempDir()
	var stderr bytes.Buffer
	tr := Transport(Dual, dir)
	tr.Command.Stderr = &stderr
	ctx := context.Background()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "t", Version: "0"}, nil).Connect(ctx, tr, nil)
	if err != nil {
		t.Fatal(err)
	}
	WaitLivePIDs(t, dir, 1)
	cs.Close() // the stderr copy goroutine is only done once cmd.Wait has run
	if !strings.Contains(stderr.String(), "upstream stderr line") {
		t.Errorf("stderr = %q", stderr.String())
	}
	WaitLivePIDs(t, dir, 0)
}
```

- [ ] **Step 3: 运行，确认失败**

Run: `go test ./internal/testutil/`
Expected: FAIL，编译错误 `undefined: Transport`

- [ ] **Step 4: 实现夹具**

`Dual`、`Legacy`、`Modern` 用 SDK 的 Server 加 `StdioTransport`，区别只在 `ServerOptions.SupportedProtocolVersions`：`Dual` 不设，`Legacy` 是 `[]string{"2025-11-25"}`，`Modern` 是 `[]string{"2026-07-28"}`。`ServerOptions.Instructions` 设为 `Instructions`，身份是 `{Name: ServerName, Version: ServerVersion}`，`SubscribeHandler` 和 `UnsubscribeHandler` 设为空函数。

| 工具 | 参数 | 行为 |
| --- | --- | --- |
| `echo` | `name`，可选 `report_client`、`report_env`、`report_meta` | 三个 `report_*` 都没设时返回 `hello <name>`。设了任何一个时，第一个文本块只含那一份报告本身，不带问候语（同时设了多个时按 `report_client`、`report_env`、`report_meta` 的先后取第一个）。后面的任务会把这份文本当 JSON 解析，或拿它与环境变量的值做完全相等比较。`report_client` 的报告是 JSON 文本 `{"clientInfo":…,"clientCapabilities":…}`，取自 `req.GetSession().(*mcp.ServerSession).InitializeParams()`。`report_env` 的报告是该环境变量的值。`report_meta` 的报告是请求 `_meta` 的 JSON。 |
| `fail` | 无 | 返回 `&jsonrpc.Error{Code: FailCode, Message: "upstream failure"}` |
| `progress` | 无 | 发两次 `notifications/progress`（1/2、2/2），带上请求的 `progressToken`（如果有），返回 `done` |
| `log` | 无 | 发 `notifications/message`（级别 `info`，数据 `log line`，带 token），返回 `logged` |
| `slow` | `ms` | 等待 `ms` 毫秒或 `ctx.Done()`；被取消时在 piddir 下写一个名为 `cancelled` 的文件；返回 `slow done` |
| `crash` | 无 | `os.Exit(3)` |
| `add_tool` | 无 | 调 `server.AddTool` 注册 `added_tool`（输入 schema `{"type":"object"}`），返回 `added` |
| `touch` | 无 | 调 `server.ResourceUpdated(ctx, &mcp.ResourceUpdatedNotificationParams{URI: ResourceURI})`，返回 `touched` |
| `elicit_legacy` | `message` | `ss.Elicit`（`mode` 为 `form`，schema 是只有一个字符串属性 `answer` 的对象），返回 `action=<Action> answer=<Content["answer"]>` |
| `elicit_mrtr` | `message` | 参数里没有 `inputResponses` 时返回 `&mcp.CallToolResult{InputRequests: mcp.InputRequestMap{"q": <同样的 ElicitParams>}, RequestState: "s1"}`；有则从 `req.Params.InputResponses["q"].(*mcp.ElicitResult)` 返回同样格式的文本 |
| `roots` | 无 | `ss.ListRoots`，返回根目录 URI 用逗号拼接 |
| `sample` | 无 | `ss.CreateMessage`（一条用户消息 `hi`，`MaxTokens` 为 16），返回结果里的文本 |

发通知时带 token 的写法：`p.SetMeta(map[string]any{"progressToken": orig})`，不要用 `SetProgressToken`。

其它特性：提示词 `greet`（必填参数 `name`，描述 `greeting prompt`，一条用户消息 `Hello <name>`）；资源 `ResourceURI`（`text/plain`，内容 `DocBody`）；资源模板 `test://users/{id}`；`CompletionHandler` 返回 `Values: []string{"alpha", "beta"}`。

`Silent` 是一个手写的 JSON-RPC stdio server：`initialize` 原样回显请求的协议版本，能力 `{"tools":{}}`，身份 `{Name: SilentServerName, Version: "0.0.1"}`；`tools/list` 只有 `echo`；`tools/call` 调 `echo` 返回 `silent echo`；`ping` 返回空结果；对 `server/discover` 不回应；未知方法回 -32601。
`Dead` 只把标准输入读到结束，不写任何东西。

所有行为启动时都把自己的 pid 写成 `<piddir>/<pid>` 空文件，并向 stderr 打印一行 `upstream stderr line`。
`LivePIDs` 列出 piddir 下文件名是数字、且 `syscall.Kill(pid, 0)` 成功的 pid。

`ConnectLegacy` 和 `ConnectModern` 用的传输是 `&mcp.StreamableClientTransport{Endpoint: url, HTTPClient: HTTPClient(token)}`。

- [ ] **Step 5: 运行，确认通过**

Run: `go test ./internal/testutil/`
Expected: PASS

- [ ] **Step 6: 提交**

```bash
git add internal/testutil go.mod go.sum
git commit -m "test: add stdio upstream fixture for bridge tests"
```

---

### Task 3: 鉴权与模式检查中间件

**Files:**
- Create: `internal/bridge/auth.go`, `internal/bridge/mode.go`
- Test: `internal/bridge/auth_test.go`, `internal/bridge/mode_test.go`

**Interfaces:**
- Produces:
  - `const EndpointPath = "/mcp"`
  - `func bearerAuth(token string, logger *slog.Logger, next http.Handler) http.Handler`
  - `func checkMode(stateless bool, next http.Handler) http.Handler`

- [ ] **Step 1: 写失败的测试**

`internal/bridge/auth_test.go`：

```go
func TestBearerAuth(t *testing.T) {
	tests := []struct {
		name, authorization, wantChallenge, mustNotLog string
		wantStatus                                     int
	}{
		{"missing", "", `Bearer realm="mt"`, "", 401},
		{"no scheme", "secret", `Bearer realm="mt"`, "", 401},
		{"other scheme", "Basic secret", `Bearer realm="mt"`, "", 401},
		{"wrong", "Bearer wrong-secret", `Bearer realm="mt", error="invalid_token"`, "wrong-secret", 401},
		{"prefix of token", "Bearer secre", `Bearer realm="mt", error="invalid_token"`, "", 401},
		{"longer than token", "Bearer secretx", `Bearer realm="mt", error="invalid_token"`, "", 401},
		{"trailing space", "Bearer secret ", `Bearer realm="mt", error="invalid_token"`, "", 401},
		{"lowercase scheme", "bearer secret", "", "", 200},
		{"extra spaces", "Bearer   secret", "", "", 200},
		{"correct", "Bearer secret", "", "", 200},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var logs bytes.Buffer
			called := false
			next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { called = true; w.WriteHeader(http.StatusOK) })
			h := bearerAuth("secret", slog.New(slog.NewTextHandler(&logs, nil)), next)
			req := httptest.NewRequest(http.MethodPost, EndpointPath, nil)
			if tt.authorization != "" {
				req.Header.Set("Authorization", tt.authorization)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tt.wantStatus {
				t.Errorf("status = %d, want %d", rec.Code, tt.wantStatus)
			}
			if got := rec.Header().Get("WWW-Authenticate"); got != tt.wantChallenge {
				t.Errorf("WWW-Authenticate = %q, want %q", got, tt.wantChallenge)
			}
			if called != (tt.wantStatus == http.StatusOK) {
				t.Errorf("next handler called = %v", called)
			}
			if tt.mustNotLog != "" && strings.Contains(logs.String(), tt.mustNotLog) {
				t.Errorf("log contains the presented token: %s", logs.String())
			}
			if tt.wantStatus == http.StatusUnauthorized && logs.Len() == 0 {
				t.Error("an auth failure must be logged")
			}
		})
	}
}
```

`internal/bridge/mode_test.go`：

```go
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
				Code    int64                            `json:"code"`
				Message string                           `json:"message"`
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
```

`okHandler` 是返回 200 的 `http.Handler`；`request(method string, headers map[string]string) *http.Request` 构造指向 `EndpointPath` 的请求并设好请求头。

- [ ] **Step 2: 运行，确认失败**

Run: `go test ./internal/bridge/ -run 'TestBearerAuth|TestCheckMode'`
Expected: FAIL，编译错误 `undefined: bearerAuth`

- [ ] **Step 3: 实现**

- `bearerAuth`：按 Global Constraints 解析和比较。失败时记一条 warn（桥名 `bridge=<name>`、客户端地址），不含凭证。
- `checkMode`：无状态桥的版本比较是字符串比较（`YYYY-MM-DD` 格式可以直接比）。400 的 JSON 响应用 `mcp.UnsupportedProtocolVersionData` 序列化 `data`。

- [ ] **Step 4: 运行，确认通过**

Run: `go test ./internal/bridge/ -run 'TestBearerAuth|TestCheckMode'`
Expected: PASS

- [ ] **Step 5: 提交**

```bash
git add internal/bridge
git commit -m "feat: add bearer token auth and protocol mode check"
```

---

### Task 4: 带代际判断的上游连接

**Files:**
- Create: `internal/bridge/upstream.go`, `internal/bridge/main_test.go`
- Test: `internal/bridge/upstream_test.go`

**Interfaces:**
- Consumes: Task 1 的 `config.Bridge`，Task 2 的夹具。
- Produces:
  - `var ErrConnectTimeout = errors.New("upstream did not finish connecting in time")`
  - `type upstream struct`（字段不导出，同包测试可以读 `session`），方法 `Legacy() bool`、`Done() <-chan struct{}`、`Err() error`、`Close() error`
  - `type eraMemo struct`，方法 `pinned() bool`
  - `func connectUpstream(ctx context.Context, cfg config.Bridge, impl *mcp.Implementation, clientOpts *mcp.ClientOptions, memo *eraMemo, timeout time.Duration, stderr io.Writer) (*upstream, error)`。`impl` 是上游客户端向 stdio server 自报的身份，`nil` 表示用 mt 自己的身份。（这个参数是 Task 5 开工前补上的：有状态模式要把下游客户端的身份传给上游。Task 4 的测试代码里还没有这个参数，按 `nil` 传入即可。）

- [ ] **Step 1: 写失败的测试**

`internal/bridge/main_test.go`（让本包的测试二进制可以充当上游）：

```go
func TestMain(m *testing.M) {
	if testutil.IsHelper() {
		if err := testutil.RunHelper(); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}
```

`internal/bridge/upstream_test.go`：

```go
// upstreamConfig returns a bridge config that runs the fixture as its upstream.
func upstreamConfig(t *testing.T, behavior string) config.Bridge {
	t.Helper()
	cmd, args, env := testutil.Command(behavior, t.TempDir())
	return config.Bridge{Name: "abc", Listen: "127.0.0.1:0", Token: "secret", Cmd: cmd, Args: args, Env: env}
}

func piddir(t *testing.T, cfg config.Bridge) string {
	t.Helper()
	for _, e := range cfg.Env {
		if v, ok := e[testutil.EnvPiddir]; ok {
			return v
		}
	}
	t.Fatal("config has no piddir")
	return ""
}

func TestConnectUpstream_DetectsTheUpstreamEra(t *testing.T) {
	for _, tt := range []struct {
		behavior string
		legacy   bool
	}{{testutil.Dual, false}, {testutil.Legacy, true}, {testutil.Modern, false}} {
		cfg := upstreamConfig(t, tt.behavior)
		memo := &eraMemo{}
		u, err := connectUpstream(context.Background(), cfg, nil, memo, 10*time.Second, io.Discard)
		if err != nil {
			t.Fatalf("%s: %v", tt.behavior, err)
		}
		if u.Legacy() != tt.legacy || memo.pinned() {
			t.Errorf("%s: Legacy() = %v, pinned = %v", tt.behavior, u.Legacy(), memo.pinned())
		}
		u.Close()
	}
}

func TestConnectUpstream_SilentUpstreamFallsBackAndIsRemembered(t *testing.T) {
	cfg := upstreamConfig(t, testutil.Silent)
	memo := &eraMemo{}
	start := time.Now()
	u, err := connectUpstream(context.Background(), cfg, nil, memo, 300*time.Millisecond, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed < 300*time.Millisecond || !u.Legacy() || !memo.pinned() {
		t.Fatalf("first connect: %v, legacy %v, pinned %v", elapsed, u.Legacy(), memo.pinned())
	}
	u.Close()

	start = time.Now()
	u, err = connectUpstream(context.Background(), cfg, nil, memo, 300*time.Millisecond, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer u.Close()
	if elapsed := time.Since(start); elapsed >= 300*time.Millisecond {
		t.Errorf("second connect took %v: the remembered era was not used", elapsed)
	}
}

func TestConnectUpstream_DeadUpstreamTimesOutAndLeavesNoProcess(t *testing.T) {
	cfg := upstreamConfig(t, testutil.Dead)
	start := time.Now()
	_, err := connectUpstream(context.Background(), cfg, nil, &eraMemo{}, 300*time.Millisecond, io.Discard)
	if !errors.Is(err, ErrConnectTimeout) || time.Since(start) > 5*time.Second {
		t.Fatalf("err = %v after %v", err, time.Since(start))
	}
	testutil.WaitLivePIDs(t, piddir(t, cfg), 0)
}

func TestConnectUpstream_EnvironmentAndStderr(t *testing.T) {
	cfg := upstreamConfig(t, testutil.Dual)
	cfg.Env = append(cfg.Env, map[string]string{"ABC": "abc"})
	var stderr bytes.Buffer
	u, err := connectUpstream(context.Background(), cfg, nil, &eraMemo{}, 10*time.Second, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	defer u.Close()
	ctx := context.Background()
	for name, want := range map[string]string{"ABC": "abc", testutil.EnvBehavior: testutil.Dual, "PATH": os.Getenv("PATH")} {
		res, err := u.session.CallTool(ctx, &mcp.CallToolParams{Name: "echo", Arguments: map[string]any{"report_env": name}})
		if err != nil || res.Content[0].(*mcp.TextContent).Text != want {
			t.Errorf("%s = %+v, %v; want %q", name, res, err, want)
		}
	}
	// Read stderr only after Close: the SDK's close path joins the exec
	// goroutine that copies stderr, making the buffer safe to read.
	u.Close()
	if !strings.Contains(stderr.String(), "[abc] upstream stderr line") {
		t.Errorf("stderr = %q", stderr.String())
	}
}

func TestConnectUpstream_BadCommandIsAnError(t *testing.T) {
	cfg := upstreamConfig(t, testutil.Dual)
	cfg.Cmd = "mt-no-such-binary"
	_, err := connectUpstream(context.Background(), cfg, nil, &eraMemo{}, 10*time.Second, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "mt-no-such-binary") {
		t.Fatalf("err = %v", err)
	}
}

func TestUpstream_CloseStopsTheProcess(t *testing.T) {
	cfg := upstreamConfig(t, testutil.Dual)
	u, err := connectUpstream(context.Background(), cfg, nil, &eraMemo{}, 10*time.Second, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	testutil.WaitLivePIDs(t, piddir(t, cfg), 1)
	u.Close()
	testutil.WaitLivePIDs(t, piddir(t, cfg), 0)
}

func TestUpstream_ReportsProcessExit(t *testing.T) {
	cfg := upstreamConfig(t, testutil.Dual)
	u, err := connectUpstream(context.Background(), cfg, nil, &eraMemo{}, 10*time.Second, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = u.session.CallTool(context.Background(), &mcp.CallToolParams{Name: "crash"})
	select {
	case <-u.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the upstream exit was not observed")
	}
	if u.Err() == nil {
		t.Error("Err() = nil after the process exited")
	}
	testutil.WaitLivePIDs(t, piddir(t, cfg), 0)
}
```

- [ ] **Step 2: 运行，确认失败**

Run: `go test ./internal/bridge/ -run 'TestConnectUpstream|TestUpstream'`
Expected: FAIL，编译错误 `undefined: connectUpstream`

- [ ] **Step 3: 实现 `internal/bridge/upstream.go`**

- `connectUpstream` 的 `ctx` 是拥有者（桥或会话）的生命周期 ctx，不是 HTTP 请求的 ctx。顺序：
  1. `memo.pinned()` 为真 → 直接按旧协议连接（`&mcp.ClientSessionOptions{ProtocolVersion: "2025-11-25"}`）。
  2. 否则按默认方式连接（`ClientSessionOptions` 传 `nil`，SDK 先探测 `server/discover`）。
  3. 第 2 步超时 → 终止这个子进程，换新子进程按旧协议连接；成功后 `memo` 记为固定旧协议。
  4. 两步都失败 → 用 `errors.Join` 合并两个错误返回。
- 每次尝试：新建 `exec.Cmd`，`Env` 为 `os.Environ()` 加 `cfg.EnvList()`，`Stderr` 是按行加 `[<name>] ` 前缀的 writer（写到 `stderr` 参数）。`client.Connect` 放在 goroutine 里，用 `time.After(timeout)` 和它的结果做 `select`。超时就 `cmd.Process.Kill()`，再等 `Connect` 返回，按 `ErrConnectTimeout` 处理。`clientOpts` 为 `nil` 时用只有身份的默认值。（终审修复改：计时器用完即 `Stop`；`cmd.WaitDelay` 设为 5 秒；`Connect` 跑在从 `ctx` 派生的可取消 ctx 下，超时路径在 `Kill` 之后取消它，让 `Connect` 走完 SDK 的关闭序列才返回，连接结束后由 `await` 释放；桥的 ctx 已结束时报告连接本身的错误而不是 `ErrConnectTimeout`。）
- `Legacy()`：`session.InitializeResult().ProtocolVersion < "2026-07-28"`。
- 一个 goroutine 调 `session.Wait()`，结束时记录返回值并关闭 `Done()`。
- `Close()`：`session.Close()`，它负责关 stdin、SIGTERM、SIGKILL 的整个序列。

- [ ] **Step 4: 运行，确认通过**

Run: `go test ./internal/bridge/ -run 'TestConnectUpstream|TestUpstream'`
Expected: PASS

- [ ] **Step 5: 提交**

```bash
git add internal/bridge
git commit -m "feat: connect to stdio upstreams with protocol era detection"
```

---

### Task 5: 桥的骨架与有状态模式的基本中继

**Files:**
- Create: `internal/bridge/bridge.go`, `internal/bridge/relay.go`
- Test: `internal/bridge/bridge_test.go`, `internal/bridge/relay_test.go`

**Interfaces:**
- Consumes: Task 1、2、3、4。
- Produces:
  - `type Options struct { Logger *slog.Logger; Stderr io.Writer; ConnectTimeout time.Duration; SessionTimeout time.Duration }`（零值取默认：`slog.Default()`、`os.Stderr`、60 秒、1 小时）
  - `func New(cfg config.Bridge, opts *Options) (*Bridge, error)`
  - `func (b *Bridge) Listen() error`、`func (b *Bridge) Addr() string`、`func (b *Bridge) Serve(ctx context.Context) error`（ctx 结束后回收全部上游并返回 `nil`）
  - `type link struct`：一个代理 Server 加它对应的上游和下游。`newLink(b *Bridge, identity *mcp.InitializeResult) *link`（`identity` 为 `nil` 时用占位值），方法 `setUpstream(*upstream)`、`upstream() *upstream`、`middleware(next mcp.MethodHandler) mcp.MethodHandler`（终审修复改：`setUpstream` 返回 `bool`，链接已结束时返回 `false`，并在绑定的同一把锁下记录启动日志。）
  - 测试辅助（定义在 `bridge_test.go`）：`startBridge(t, behavior string, stateless bool, tune func(*Options)) *testEnv`；`testEnv` 有导出字段 `URL`、`Token`、`PidDir`、`Logs *bytes.Buffer`，方法 `livePIDs() []int`、`stop() error`；`hasTool(t, ctx, cs, name string) bool`；`connectLegacy(t, env, copts) *mcp.ClientSession`；`post(t, ctx, env, body string, headers map[string]string) *http.Response`；`mustRequest(t, ctx, env, body, headers) *http.Request`；常量 `initializeBody`
  - 控制者在本任务开工前补充的三点（裁定见台账）：
    1. `connectUpstream` 增加一个 `impl *mcp.Implementation` 参数（放在 `cfg` 之后），作为上游客户端自报的身份；`nil` 表示用 mt 自己的身份。本任务实现这一点，并把 Task 4 测试里的调用改成传 `nil`。有状态模式下这里传下游 `initialize` 请求里的 `ClientInfo`。
    2. `upstream` 增加方法 `PID() int`（进程已退出时返回 0）。桥在 Info 级别记录上游进程的启动（桥名、pid）和退出（桥名、pid、结束原因）。
    3. 链接（`link`）在下游会话结束时就要忘掉，不管 `initialize` 到来过没有：`getServer` 为每个新会话建一个 `link`，SDK 会在请求结束后关闭没初始化的会话，所以 `link` 在它见到的第一个请求上就起一个等待下游会话结束的 goroutine。否则一个没初始化就被关闭的会话会让它的 `link` 永远留在桥的登记表里。

- [ ] **Step 1: 写失败的测试**

`internal/bridge/bridge_test.go`：

```go
type testEnv struct {
	URL    string
	Token  string
	PidDir string
	Logs   *bytes.Buffer
	b      *Bridge // 让 Task 7 的测试能观察桥内部的登记表
	stopFn func() error
}

func (e *testEnv) livePIDs() []int { return testutil.LivePIDs(e.PidDir) }
func (e *testEnv) stop() error     { return e.stopFn() }

// lockedWriter serializes writes to w: the bridge logger and the upstream's
// prefixed stderr share one buffer in tests, and bytes.Buffer is not safe
// for concurrent use.
type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// startBridge runs one bridge whose upstream is the fixture with the given behavior.
func startBridge(t *testing.T, behavior string, stateless bool, tune func(*Options)) *testEnv {
	t.Helper()
	pidDir := t.TempDir()
	cmd, args, env := testutil.Command(behavior, pidDir)
	logs := &bytes.Buffer{}
	out := &lockedWriter{w: logs}
	opts := &Options{
		Logger:         slog.New(slog.NewTextHandler(out, &slog.HandlerOptions{Level: slog.LevelDebug})),
		Stderr:         out,
		ConnectTimeout: 10 * time.Second,
	}
	if tune != nil {
		tune(opts)
	}
	b, err := New(config.Bridge{Name: "abc", Listen: "127.0.0.1:0", Token: "secret", Stateless: stateless, Cmd: cmd, Args: args, Env: env}, opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Listen(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{}) // closed rather than buffered: stop() and the cleanup both wait on it
	var serveErr error
	go func() {
		serveErr = b.Serve(ctx)
		close(done)
	}()
	stop := func() error { cancel(); <-done; return serveErr }
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("the bridge did not stop")
		}
	})
	return &testEnv{URL: "http://" + b.Addr() + EndpointPath, Token: "secret", PidDir: pidDir, Logs: logs, b: b, stopFn: stop}
}

func hasTool(t *testing.T, ctx context.Context, cs *mcp.ClientSession, name string) bool {
	t.Helper()
	res, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	return slices.Contains(testutil.ToolNamesOf(res.Tools), name)
}

const initializeBody = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"x","version":"1"}}}`

func connectLegacy(t *testing.T, env *testEnv, copts *mcp.ClientOptions) *mcp.ClientSession {
	t.Helper()
	_, cs, err := testutil.ConnectLegacy(context.Background(), env.URL, env.Token, copts)
	if err != nil {
		t.Fatal(err)
	}
	return cs
}

// mustRequest builds an authenticated JSON POST carrying the headers MCP clients send.
func mustRequest(t *testing.T, ctx context.Context, env *testEnv, body string, headers map[string]string) *http.Request {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, env.URL, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+env.Token)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	return req
}

func post(t *testing.T, ctx context.Context, env *testEnv, body string, headers map[string]string) *http.Response {
	t.Helper()
	resp, err := http.DefaultClient.Do(mustRequest(t, ctx, env, body, headers))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func TestBridge_RejectsUnauthenticatedRequestsBeforeTouchingUpstream(t *testing.T) {
	env := startBridge(t, testutil.Legacy, false, nil)
	body := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"x","version":"1"}}}`
	for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodDelete} {
		req, _ := http.NewRequest(method, env.URL, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s without a token: status %d", method, resp.StatusCode)
		}
	}
	if pids := env.livePIDs(); len(pids) != 0 {
		t.Errorf("upstream processes started by rejected requests: %v", pids)
	}
}

func TestBridge_ServesOnlyTheMCPPath(t *testing.T) {
	env := startBridge(t, testutil.Legacy, false, nil)
	root := strings.TrimSuffix(env.URL, EndpointPath)
	resp, err := http.Get(root) // no token, so a wrong path must not even reach auth
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("GET %s: status %d, want 404", root, resp.StatusCode)
	}
}

func TestBridge_RejectsCrossSiteBrowserRequests(t *testing.T) {
	env := startBridge(t, testutil.Legacy, false, nil)
	resp := post(t, context.Background(), env, initializeBody, map[string]string{
		"Sec-Fetch-Site": "cross-site",
		"Sec-Fetch-Mode": "cors",
		"Origin":        "http://evil.example",
	})
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("cross-site browser POST: status %d, want 403", resp.StatusCode)
	}
	testutil.WaitLivePIDs(t, env.PidDir, 0)
}
```

`internal/bridge/relay_test.go`：

```go
func TestStateful_InitializeMirrorsUpstream(t *testing.T) {
	env := startBridge(t, testutil.Legacy, false, nil)
	_, cs, err := testutil.ConnectLegacy(context.Background(), env.URL, env.Token, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	got := cs.InitializeResult()
	if got.ServerInfo.Name != testutil.ServerName || got.ServerInfo.Version != testutil.ServerVersion {
		t.Errorf("serverInfo = %+v", got.ServerInfo)
	}
	if got.Instructions != testutil.Instructions || got.Capabilities.Tools == nil || got.ProtocolVersion != "2025-11-25" {
		t.Errorf("initialize result = %+v", got)
	}
}

func TestStateful_ForwardsToolRequests(t *testing.T) {
	env := startBridge(t, testutil.Legacy, false, nil)
	ctx := context.Background()
	_, cs, err := testutil.ConnectLegacy(ctx, env.URL, env.Token, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	res, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := testutil.ToolNamesOf(res.Tools); !slices.Equal(got, testutil.ToolNames) {
		t.Errorf("tools = %v", got)
	}
	if got := testutil.Call(t, ctx, cs, "echo", map[string]any{"name": "mt"}); got != "hello mt" {
		t.Errorf("echo = %q", got)
	}
	_, err = cs.CallTool(ctx, &mcp.CallToolParams{Name: "fail"})
	var werr *jsonrpc.Error
	if !errors.As(err, &werr) || werr.Code != testutil.FailCode {
		t.Errorf("error from upstream = %v, want code %d", err, testutil.FailCode)
	}
}
```

- [ ] **Step 2: 运行，确认失败**

Run: `go test ./internal/bridge/ -run 'TestBridge_'`
Expected: FAIL，编译错误 `undefined: New`

- [ ] **Step 3: 实现 `internal/bridge/bridge.go` 和 `internal/bridge/relay.go`**

`bridge.go`：

- `New` 填好 `Options` 的默认值。`Listen` 用 `net.Listen("tcp", cfg.Listen)`。`Addr` 返回已绑定地址。
- 处理链：`http.NewServeMux` 上只注册 `EndpointPath`，处理链按 Global Constraints 的顺序。`http.Server` 设 `ReadHeaderTimeout` 为 10 秒。
- `StreamableHTTPOptions{Stateless: cfg.Stateless, SessionTimeout: opts.SessionTimeout, Logger: logger}`，其中 `SessionTimeout` 只在有状态模式下设置。
- `getServer`：有状态模式每次调用 `newLink(b, nil)`，把返回的 `link` 记进 `b.links`；无状态模式本任务先返回 `nil`（Task 10 实现）。
- `Serve`：在 goroutine 里跑 `http.Server.Serve`；`ctx` 结束时关闭所有 link 的下游会话（进而回收上游），再 `http.Server.Close()`，返回 `nil`。

`relay.go`（本任务只做 `initialize`、`tools/list`、`tools/call`，其余方法交给 `next`）：

- `newLink` 用 `mcp.NewServer` 创建代理 Server：身份先用 `{Name: "mt", Version: "dev"}` 或 `identity` 给的值；`Capabilities` 用 `&mcp.ServerCapabilities{}` 或 `identity.Capabilities`；`Instructions` 同理。然后 `srv.AddReceivingMiddleware(l.middleware)`。
- `middleware` 对 `initialize` 的处理（有状态模式）：
  1. `ss := req.GetSession().(*mcp.ServerSession)`，记到 `l.down`。
  2. 取 `req.GetParams().(*mcp.InitializeParams)`，据此构造上游客户端的 `ClientOptions`（见下），调用 `connectUpstream`，`ctx` 传桥的生命周期 ctx，`stderr` 传 `b.opts.Stderr`。失败则返回错误。
  3. 如果此时 HTTP 请求的 `ctx` 已经结束，关闭上游并返回 `ctx.Err()`。
  4. 调用 `next`；出错则关闭上游并返回错误。
  5. 把 `res.(*mcp.InitializeResult)` 的 `Capabilities`、`ServerInfo`、`Instructions` 换成上游的值（上游的 `ServerInfo` 为 `nil` 时保留原值），`ProtocolVersion` 不动。
  6. 启动一个 goroutine 等待任一方向结束：下游会话结束就 `Close` 上游，上游退出就 `Close` 下游会话。
- 这一步构造 `ClientOptions` 的规则：`MultiRoundTrip` 按 Global Constraints；`Implementation` 用下游的 `ClientInfo`（为 `nil` 时用 mt 自己的身份）；`Capabilities` 由下游的 `Capabilities` 映射，只带 `Experimental`、`Extensions`、`Sampling`、`Elicitation`、`RootsV2` 五个字段；下游声明了 `Elicitation` 才设 `ElicitationHandler`，声明了 `Sampling` 才设 `CreateMessageHandler`（本任务先设成返回错误的空实现，Task 9 接上真正的转发）。
- 转发 `tools/list`、`tools/call`：上游未连接时返回错误；把 `_meta` 里的 `mcp.MetaKeyProtocolVersion` 删掉；用处理函数的 `ctx` 调 `ClientSession` 的同名方法，结果和错误原样返回。`tools/call` 的参数类型是 `*mcp.CallToolParamsRaw`，要转成 `*mcp.CallToolParams`，带上 `InputResponses` 和 `RequestState`；`Arguments` 为空或是字面量 `null` 时留成 Go 的 `nil`，SDK 会自动发空对象。
- Debug 级别记一条请求日志：方法和工具名（或提示词名、资源 URI）。方法记在属性 `method` 下，名称记在属性 `name` 下，Task 11 的测试按 `method=tools/call` 和 `name=echo` 断言。不记参数。

- [ ] **Step 4: 运行，确认通过**

Run: `go test ./internal/bridge/`
Expected: PASS

- [ ] **Step 5: 提交**

```bash
git add internal/bridge
git commit -m "feat: relay stateful sessions to a per-session stdio upstream"
```

---

### Task 6: 其余转发、请求元数据与取消

**Files:**
- Modify: `internal/bridge/relay.go`
- Test: `internal/bridge/relay_test.go`（追加）

**Interfaces:**
- Produces: `link.middleware` 现在处理下面这张表里的全部方法；`func stripProtocolVersion(p mcp.Params)`；`func (l *link) registerToken(ss *mcp.ServerSession, ctx context.Context, orig any) (token string, release func())`；`func (l *link) restoreToken(p mcp.Params) (*mcp.ServerSession, context.Context, bool)`（Task 8 的通知一侧会用到）。

- [ ] **Step 1: 写失败的测试**

追加到 `internal/bridge/relay_test.go`：

```go
func TestStateful_ForwardsPromptsResourcesAndCompletion(t *testing.T) {
	env := startBridge(t, testutil.Legacy, false, nil)
	ctx := context.Background()
	_, cs, err := testutil.ConnectLegacy(ctx, env.URL, env.Token, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()

	prompts, err := cs.ListPrompts(ctx, nil)
	// The description lives on the prompt itself; the SDK's getPrompt result
	// carries only what the upstream handler returned.
	if err != nil || len(prompts.Prompts) != 1 || prompts.Prompts[0].Name != "greet" || prompts.Prompts[0].Description != "greeting prompt" {
		t.Fatalf("prompts = %+v, %v", prompts, err)
	}
	p, err := cs.GetPrompt(ctx, &mcp.GetPromptParams{Name: "greet", Arguments: map[string]string{"name": "mt"}})
	if err != nil || p.Messages[0].Content.(*mcp.TextContent).Text != "Hello mt" {
		t.Errorf("prompt = %+v, %v", p, err)
	}
	resources, err := cs.ListResources(ctx, nil)
	if err != nil || len(resources.Resources) != 1 || resources.Resources[0].URI != testutil.ResourceURI {
		t.Errorf("resources = %+v, %v", resources, err)
	}
	templates, err := cs.ListResourceTemplates(ctx, nil)
	if err != nil || len(templates.ResourceTemplates) != 1 || templates.ResourceTemplates[0].URITemplate != "test://users/{id}" {
		t.Errorf("templates = %+v, %v", templates, err)
	}
	doc, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: testutil.ResourceURI})
	if err != nil || doc.Contents[0].Text != testutil.DocBody {
		t.Errorf("resource = %+v, %v", doc, err)
	}
	completion, err := cs.Complete(ctx, &mcp.CompleteParams{
		Ref:      &mcp.CompleteReference{Type: "ref/prompt", Name: "greet"},
		Argument: mcp.CompleteParamsArgument{Name: "name", Value: "m"},
	})
	if err != nil || !slices.Equal(completion.Completion.Values, []string{"alpha", "beta"}) {
		t.Errorf("completion = %+v, %v", completion, err)
	}
	if err := cs.Ping(ctx, nil); err != nil {
		t.Errorf("ping: %v", err)
	}
	if err := cs.SetLoggingLevel(ctx, &mcp.SetLoggingLevelParams{Level: "debug"}); err != nil {
		t.Errorf("logging/setLevel: %v", err)
	}
}

func TestStateful_PassesRequestMetadataThrough(t *testing.T) {
	env := startBridge(t, testutil.Legacy, false, nil)
	ctx := context.Background()
	_, cs, err := testutil.ConnectLegacy(ctx, env.URL, env.Token, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	out, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "echo",
		Arguments: map[string]any{"report_meta": true},
		Meta:      mcp.Meta{"com.example/trace": "t1", "progressToken": "pt"},
	})
	if err != nil {
		t.Fatal(err)
	}
	var meta map[string]any
	if err := json.Unmarshal([]byte(testutil.Text(t, out)), &meta); err != nil {
		t.Fatal(err)
	}
	if meta["com.example/trace"] != "t1" {
		t.Errorf("custom _meta key did not reach the upstream: %v", meta)
	}
	token, _ := meta["progressToken"].(string)
	if token == "" || token == "pt" {
		t.Errorf("progressToken = %v, want a token minted by the proxy", meta["progressToken"])
	}
}

func TestStateful_ClientCapabilitiesReachUpstream(t *testing.T) {
	env := startBridge(t, testutil.Legacy, false, nil)
	report := func(copts *mcp.ClientOptions) string {
		_, cs, err := testutil.ConnectLegacy(context.Background(), env.URL, env.Token, copts)
		if err != nil {
			t.Fatal(err)
		}
		defer cs.Close()
		return testutil.Call(t, context.Background(), cs, "echo", map[string]any{"report_client": true})
	}
	withElicitation := report(&mcp.ClientOptions{ElicitationHandler: func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
		return &mcp.ElicitResult{Action: "decline"}, nil
	}})
	without := report(nil)
	for name, got := range map[string]string{"with elicitation": withElicitation, "without": without} {
		if !strings.Contains(got, `"name":"`+testutil.ClientName+`"`) {
			t.Errorf("%s: clientInfo did not reach the upstream: %s", name, got)
		}
	}
	if !strings.Contains(withElicitation, `"elicitation"`) || strings.Contains(without, `"elicitation"`) {
		t.Errorf("capabilities mismatch: with = %s, without = %s", withElicitation, without)
	}
}

func TestStateful_CancelledCallCancelsUpstream(t *testing.T) {
	env := startBridge(t, testutil.Legacy, false, nil)
	ctx := context.Background()
	_, cs, err := testutil.ConnectLegacy(ctx, env.URL, env.Token, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	callCtx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := cs.CallTool(callCtx, &mcp.CallToolParams{Name: "slow", Arguments: map[string]any{"ms": 5000}}); err == nil {
		t.Error("a cancelled call must fail")
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Errorf("the cancelled call took %v", elapsed)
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
}
```

- [ ] **Step 2: 运行，确认失败**

Run: `go test ./internal/bridge/ -run 'TestStateful_ForwardsPrompts|TestStateful_PassesRequestMetadata|TestStateful_ClientCapabilities|TestStateful_CancelledCall'`
Expected: FAIL（未转发的方法返回 method not found 一类的错误）

- [ ] **Step 3: 实现**

- 按下面的表扩展 `middleware`。参数类型就是 SDK 给中间件的类型（用 `mcp.HasParams(req)` 判断有没有参数，没有就new一个空值），删掉 `_meta` 里的 `mcp.MetaKeyProtocolVersion` 后原样传给 `ClientSession` 的同名方法：

| 方法 | `ClientSession` 调用 | 备注 |
| --- | --- | --- |
| `server/discover` | `Discover` | 只在上游腿是新协议时转发，否则返回 `next` 的结果 |
| `prompts/list`、`prompts/get` | `ListPrompts`、`GetPrompt` | |
| `resources/list`、`resources/templates/list`、`resources/read` | `ListResources`、`ListResourceTemplates`、`ReadResource` | |
| `completion/complete` | `Complete` | |
| `ping` | `Ping` | 上游腿是旧协议才转发；成功后返回 `next` 的结果 |
| `logging/setLevel` | `SetLoggingLevel` | 上游腿是旧协议才转发；然后返回 `next` 的结果 |

- 进度 token：转发 `tools/call`、`prompts/get`、`resources/read` 之前，如果参数的 `GetProgressToken()` 非 `nil`，用 `registerToken` 登记（它生成代理自己的 `string` token，记下“代理 token → 原始 token、下游会话、处理函数的 `ctx`”），再用 `SetProgressToken` 换成代理 token；调用返回后执行 `registerToken` 返回的 `release`。`restoreToken` 本任务只定义，Task 8 使用：对 `*mcp.ProgressNotificationParams` 读写字段 `ProgressToken`（字段为空时退回 `_meta["progressToken"]`），对其它参数类型读写 `_meta["progressToken"]`；查到登记项后把这两处的值都还原成原始 token。

- [ ] **Step 4: 运行，确认通过**

Run: `go test ./internal/bridge/`
Expected: PASS

- [ ] **Step 5: 提交**

```bash
git add internal/bridge
git commit -m "feat: forward prompts, resources, completion and request metadata"
```

---

### Task 7: 会话与进程的生命周期

**Files:**
- Modify: `internal/bridge/bridge.go`, `internal/bridge/relay.go`
- Test: `internal/bridge/lifecycle_test.go`

- [ ] **Step 1: 写失败的测试**

`internal/bridge/lifecycle_test.go`（`connectLegacy`、`post`、`mustRequest`、`initializeBody` 沿用 Task 5 的 `bridge_test.go`）。先补一个辅助函数：

```go
// waitForLinks polls until the bridge holds want registered links.
func waitForLinks(t *testing.T, env *testEnv, want int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		env.b.mu.Lock()
		got := len(env.b.links)
		env.b.mu.Unlock()
		if got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("registered links = %d, want %d", got, want)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
```

```go
func TestStateful_OneProcessPerSession(t *testing.T) {
	env := startBridge(t, testutil.Legacy, false, nil)
	testutil.WaitLivePIDs(t, env.PidDir, 0) // nothing runs before a session
	cs1 := connectLegacy(t, env, nil)
	testutil.WaitLivePIDs(t, env.PidDir, 1)
	cs2 := connectLegacy(t, env, nil)
	testutil.WaitLivePIDs(t, env.PidDir, 2)
	cs1.Close()
	testutil.WaitLivePIDs(t, env.PidDir, 1)
	cs2.Close()
	testutil.WaitLivePIDs(t, env.PidDir, 0)
}

func TestStateful_UpstreamExitEndsTheSession(t *testing.T) {
	env := startBridge(t, testutil.Legacy, false, nil)
	ctx := context.Background()
	cs := connectLegacy(t, env, nil)
	_, _ = cs.CallTool(ctx, &mcp.CallToolParams{Name: "crash"})
	testutil.WaitLivePIDs(t, env.PidDir, 0)
	if _, err := cs.ListTools(ctx, nil); err == nil {
		t.Error("a session whose upstream exited must fail")
	}
	cs2 := connectLegacy(t, env, nil) // a new session gets a fresh process
	testutil.WaitLivePIDs(t, env.PidDir, 1)
	cs2.Close()
}

func TestStateful_IdleSessionsAreReclaimed(t *testing.T) {
	env := startBridge(t, testutil.Legacy, false, func(o *Options) { o.SessionTimeout = 300 * time.Millisecond })
	connectLegacy(t, env, nil)
	testutil.WaitLivePIDs(t, env.PidDir, 1)
	testutil.WaitLivePIDs(t, env.PidDir, 0)
}

func TestStateful_ShutdownStopsEveryUpstream(t *testing.T) {
	env := startBridge(t, testutil.Legacy, false, nil)
	connectLegacy(t, env, nil)
	connectLegacy(t, env, nil)
	testutil.WaitLivePIDs(t, env.PidDir, 2)
	if err := env.stop(); err != nil {
		t.Fatalf("Serve returned %v", err)
	}
	testutil.WaitLivePIDs(t, env.PidDir, 0)
}

func TestStateful_FailedFirstPostLeavesNothingBehind(t *testing.T) {
	env := startBridge(t, testutil.Legacy, false, nil)
	ctx := context.Background()
	// The SDK rejects a call that arrives before initialize before the proxy's middleware
	// runs: the answer is an SSE response carrying a JSON-RPC error, and the session is
	// closed afterwards because it never initialized.
	resp := post(t, ctx, env, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, nil)
	raw, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(raw), `"error"`) {
		t.Errorf("tools/list without a session must fail; response: %s", raw)
	}
	resp = post(t, ctx, env, `not json`, nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("malformed body: status %d", resp.StatusCode)
	}
	waitForLinks(t, env, 0) // the SDK rejects both before the proxy's middleware; their links must not linger
	testutil.WaitLivePIDs(t, env.PidDir, 0)
}

func TestStateful_ShutdownDuringFirstConnectLeavesNoProcess(t *testing.T) {
	env := startBridge(t, testutil.Silent, false, func(o *Options) { o.ConnectTimeout = 5 * time.Second })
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
		t.Errorf("shutdown took %v while a first connect was in flight", elapsed)
	}
	testutil.WaitLivePIDs(t, env.PidDir, 0)
}

func TestStateful_ClientGivingUpDuringFirstConnectLeavesNoProcess(t *testing.T) {
	env := startBridge(t, testutil.Silent, false, func(o *Options) { o.ConnectTimeout = 500 * time.Millisecond })
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := http.DefaultClient.Do(mustRequest(t, ctx, env, initializeBody, nil)); err == nil {
		t.Fatal("the request should have been abandoned")
	}
	// The connect runs to completion on the bridge: the probe process is killed at the
	// timeout and a fresh legacy process takes over, milliseconds apart. Waiting only for
	// zero processes can land in that gap, so first wait for the abandoned session to be
	// reclaimed, which also proves the era was remembered.
	waitForLinks(t, env, 0)
	testutil.WaitLivePIDs(t, env.PidDir, 0)
	start := time.Now()
	cs := connectLegacy(t, env, nil)
	if elapsed := time.Since(start); elapsed >= 500*time.Millisecond {
		t.Errorf("the second connect took %v: the era was not remembered", elapsed)
	}
	cs.Close()
}
```

- [ ] **Step 2: 运行，确认失败**

Run: `go test ./internal/bridge/ -run 'TestStateful_OneProcessPerSession|TestStateful_UpstreamExit|TestStateful_Idle|TestStateful_Shutdown|TestStateful_FailedFirstPost|TestStateful_ClientGivingUp'`
Expected: 至少 `TestStateful_ClientGivingUpDuringFirstConnectLeavesNoProcess` FAIL（500 毫秒超时下第二次连接仍要等探测超时），其余可能已经通过

- [ ] **Step 3: 实现**

对照测试补齐：

- `b.links` 记录有状态模式下所有存活的 `link`，`Serve` 关闭时逐个关闭下游会话并等上游退出。
- `initialize` 的第 3 步（请求 `ctx` 已结束就关闭上游）是“客户端放弃后不留进程”的关键，确认它在位。
- 代际记忆属于桥（`b.memo`），有状态模式的每个会话共用。

- [ ] **Step 4: 运行，确认通过**

Run: `go test -race ./internal/bridge/`
Expected: PASS，且没有 data race 报告

- [ ] **Step 5: 提交**

```bash
git add internal/bridge
git commit -m "feat: reclaim upstream processes with their sessions"
```

---

### Task 8: 上游到下游的通知（有状态模式）

**Files:**
- Create: `internal/bridge/notify.go`
- Modify: `internal/bridge/relay.go`, `internal/bridge/upstream.go`
- Test: `internal/bridge/notify_test.go`

**Interfaces:**
- Consumes: Task 6 的 `(l *link) registerToken` 和 `(l *link) restoreToken`。
- Produces: `func (l *link) notifyListChanged(ctx context.Context, kind string) error`，`kind` 取 `"tools"`、`"prompts"`、`"resources"`。

- [ ] **Step 1: 写失败的测试**

`internal/bridge/notify_test.go`：

```go
type progressUpdate struct {
	token    any
	progress float64
}

// collectProgress returns client options that send progress updates to a channel.
func collectProgress() (*mcp.ClientOptions, <-chan progressUpdate) {
	ch := make(chan progressUpdate, 16)
	return &mcp.ClientOptions{ProgressNotificationHandler: func(_ context.Context, req *mcp.ProgressNotificationClientRequest) {
		ch <- progressUpdate{req.Params.ProgressToken, req.Params.Progress}
	}}, ch
}

func recv[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		var zero T
		return zero
	}
}

func TestStateful_ForwardsProgressNotifications(t *testing.T) {
	env := startBridge(t, testutil.Legacy, false, nil)
	copts, updates := collectProgress()
	_, cs, err := testutil.ConnectLegacy(context.Background(), env.URL, env.Token, copts)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	ctx := context.Background()
	for _, tt := range []struct {
		token any
		want  string
	}{{"tok-1", "tok-1"}, {7, "7"}} {
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "progress", Meta: mcp.Meta{"progressToken": tt.token}})
		if err != nil || testutil.Text(t, res) != "done" {
			t.Fatalf("progress with token %v = %+v, %v", tt.token, res, err)
		}
		for _, want := range []float64{1, 2} {
			got := recv(t, updates, "a progress notification")
			if fmt.Sprint(got.token) != tt.want || got.progress != want {
				t.Errorf("notification = %+v, want token %s progress %v", got, tt.want, want)
			}
		}
	}
}

func TestStateful_ForwardsLogMessages(t *testing.T) {
	env := startBridge(t, testutil.Legacy, false, nil)
	logged := make(chan string, 4)
	copts := &mcp.ClientOptions{LoggingMessageHandler: func(_ context.Context, req *mcp.LoggingMessageRequest) {
		logged <- fmt.Sprint(req.Params.Data)
	}}
	_, cs, err := testutil.ConnectLegacy(context.Background(), env.URL, env.Token, copts)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	// A Go SDK server sends no log message until the client sets a level, so
	// the test client must ask for them the way any client would.
	if err := cs.SetLoggingLevel(context.Background(), &mcp.SetLoggingLevelParams{Level: "info"}); err != nil {
		t.Fatal(err)
	}
	if got := testutil.Call(t, context.Background(), cs, "log", nil); got != "logged" {
		t.Fatalf("log = %q", got)
	}
	if got := recv(t, logged, "a log message"); got != "log line" {
		t.Errorf("log message = %q", got)
	}
}

func TestStateful_ForwardsListChanged(t *testing.T) {
	env := startBridge(t, testutil.Legacy, false, nil)
	changed := make(chan struct{}, 4)
	copts := &mcp.ClientOptions{ToolListChangedHandler: func(context.Context, *mcp.ToolListChangedRequest) { changed <- struct{}{} }}
	_, cs, err := testutil.ConnectLegacy(context.Background(), env.URL, env.Token, copts)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	ctx := context.Background()
	if hasTool(t, ctx, cs, "added_tool") {
		t.Fatal("added_tool is visible before it was added")
	}
	if got := testutil.Call(t, ctx, cs, "add_tool", nil); got != "added" {
		t.Fatalf("add_tool = %q", got)
	}
	recv(t, changed, "a tools/list_changed notification")
	if !hasTool(t, ctx, cs, "added_tool") {
		t.Error("added_tool is not visible after the change notification")
	}
}

func TestStateful_ForwardsResourceUpdates(t *testing.T) {
	env := startBridge(t, testutil.Legacy, false, nil)
	updated := make(chan string, 4)
	copts := &mcp.ClientOptions{ResourceUpdatedHandler: func(_ context.Context, req *mcp.ResourceUpdatedNotificationRequest) {
		updated <- req.Params.URI
	}}
	_, cs, err := testutil.ConnectLegacy(context.Background(), env.URL, env.Token, copts)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	ctx := context.Background()
	if err := cs.Subscribe(ctx, &mcp.SubscribeParams{URI: testutil.ResourceURI}); err != nil {
		t.Fatal(err)
	}
	testutil.Call(t, ctx, cs, "touch", nil)
	if got := recv(t, updated, "a resources/updated notification"); got != testutil.ResourceURI {
		t.Errorf("updated URI = %q", got)
	}
}

func TestStateful_UntokenedNotificationsStillReachTheClient(t *testing.T) {
	env := startBridge(t, testutil.Legacy, false, nil)
	copts, updates := collectProgress()
	_, cs, err := testutil.ConnectLegacy(context.Background(), env.URL, env.Token, copts)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	if got := testutil.Call(t, context.Background(), cs, "progress", nil); got != "done" {
		t.Fatalf("progress = %q", got)
	}
	for range 2 {
		recv(t, updates, "an untokened progress notification")
	}
}
```

- [ ] **Step 2: 运行，确认失败**

Run: `go test ./internal/bridge/ -run 'TestStateful_ForwardsProgress|TestStateful_ForwardsLog|TestStateful_ForwardsListChanged|TestStateful_ForwardsResource|TestStateful_Untokened'`
Expected: FAIL，通知没有到达（5 秒后超时），或 `subscribe` 报错

- [ ] **Step 3: 实现 `internal/bridge/notify.go`**

- 上游客户端的 `ClientOptions` 里接上通知处理器（Task 5 留的 `statefulClientOptions`）：
  - `ProgressNotificationHandler`：`restoreToken(p)` 查到就用登记的 `ctx` 调 `down.NotifyProgress`；查不到则直接用处理器收到的 `ctx` 调 `down.NotifyProgress`（有状态模式下一一对应）。
  - `LoggingMessageHandler`：同样处理，调 `down.Log`。
  - `ToolListChangedHandler`、`PromptListChangedHandler`、`ResourceListChangedHandler`：调 `l.notifyListChanged(ctx, kind)`。
  - `ResourceUpdatedHandler`：调 `l.srv.ResourceUpdated(ctx, req.Params)`。
- `notifyListChanged`（旧协议会话）：在 `l.srv` 上加一个哨兵特性再立刻移除。哨兵是一个 `mcp.Prompt`（名字 `mt-sentinel`）、一个 `mcp.Tool`（输入 schema 必须是 `json.RawMessage(`{"type":"object"}`)`）、或一个 `mcp.Resource`（URI `mt://sentinel`）。SDK 对“加”和“删”各安排一次通知，10 毫秒防抖后发给旧会话。
- 订阅：`ServerOptions.SubscribeHandler` 转发到 `ClientSession.Subscribe`，`UnsubscribeHandler` 转发到 `Unsubscribe`，传上游会话的生命周期 `ctx`。两个处理器必须同时设置。
- 控制者在本任务实施中补充的三点（裁定见台账）：
  1. **响应之前的通知要先派发完**。SDK 的读循环把响应就地交付给等待中的调用，而把之前到达的通知排队交给另一个 goroutine。所以调用返回时，上游在响应之前发出的通知往往还没派发，登记项却要被释放了。做法：上游连接上统计“已读取”和“已处理”的请求数与通知数，前者在连接的 `Read` 上计，后者在客户端的接收中间件里计。释放登记项之前先等两者持平，上限 1 秒（`settleTimeout`）。释放的登记项不马上删除，而是去掉其中的 `ctx` 再保留一段（每个链接最多 256 条，先进先出），让迟到的通知仍能把 token 还原成下游的值，并走会话的独立流。无状态模式没有独立流，更依赖这一步。
  2. **计数必须容忍错位**。SDK 会在中间件之前丢掉一些消息（未知方法的通知、参数无法解析的消息），它们计入“已读取”却永远不会计入“已处理”。所以 `settle` 等待超时后要把“已处理”对齐到“已读取”，让一条被丢弃的消息最多只让一次调用多等，而不是之后每次都等满上限。
  3. **代理生成的 token 不可猜测**。每个链接带一个用 `crypto/rand` 生成的随机前缀，token 形如 `mt-<随机前缀>-<序号>`。无状态模式下所有客户端共用一张登记表，下游客户端自己选的 token 不能撞上代理生成的。

- [ ] **Step 4: 运行，确认通过**

Run: `go test -race ./internal/bridge/`
Expected: PASS

- [ ] **Step 5: 提交**

```bash
git add internal/bridge
git commit -m "feat: forward upstream notifications to stateful sessions"
```

---

### Task 9: 上游发起的请求与跨代的多轮请求

**Files:**
- Modify: `internal/bridge/relay.go`, `internal/bridge/notify.go`
- Test: `internal/bridge/reverse_test.go`

**Interfaces:**
- Produces: `func (l *link) relayMRTR(ctx context.Context, responses mcp.InputResponseMap, state string, call func(responses mcp.InputResponseMap, state string) (mcp.Result, error)) (mcp.Result, error)`；`func (l *link) fulfilInputRequests(ctx context.Context, requests mcp.InputRequestMap) (mcp.InputResponseMap, error)`。`tools/call`、`prompts/get`、`resources/read` 的转发改经 `relayMRTR`。`connectUpstream` 和 `dialUpstream` 多一个参数 `receive mcp.Middleware`，是挂在上游客户端上的接收中间件，可以为 `nil`。

- [ ] **Step 1: 写失败的测试**

`internal/bridge/reverse_test.go`：

```go
func acceptElicitation(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
	return &mcp.ElicitResult{Action: "accept", Content: map[string]any{"answer": "42"}}, nil
}

func TestStateful_ForwardsElicitation(t *testing.T) {
	env := startBridge(t, testutil.Legacy, false, nil)
	asked := ""
	copts := &mcp.ClientOptions{ElicitationHandler: func(_ context.Context, req *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
		asked = req.Params.Message
		return acceptElicitation(nil, nil)
	}}
	cs := connectLegacy(t, env, copts)
	defer cs.Close()
	got := testutil.Call(t, context.Background(), cs, "elicit_legacy", map[string]any{"message": "q"})
	if got != "action=accept answer=42" || asked != "q" {
		t.Errorf("result = %q, asked = %q", got, asked)
	}
}

func TestStateful_ForwardsSampling(t *testing.T) {
	env := startBridge(t, testutil.Legacy, false, nil)
	copts := &mcp.ClientOptions{CreateMessageHandler: func(context.Context, *mcp.CreateMessageRequest) (*mcp.CreateMessageResult, error) {
		return &mcp.CreateMessageResult{Content: &mcp.TextContent{Text: "sampled"}, Model: "m", Role: "assistant"}, nil
	}}
	cs := connectLegacy(t, env, copts)
	defer cs.Close()
	if got := testutil.Call(t, context.Background(), cs, "sample", nil); got != "sampled" {
		t.Errorf("sample = %q", got)
	}
}

func TestStateful_ForwardsRootsList(t *testing.T) {
	env := startBridge(t, testutil.Legacy, false, nil)
	client, cs, err := testutil.ConnectLegacy(context.Background(), env.URL, env.Token, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	client.AddRoots(&mcp.Root{URI: "file:///work", Name: "work"})
	if got := testutil.Call(t, context.Background(), cs, "roots", nil); got != "file:///work" {
		t.Errorf("roots = %q", got)
	}
}

func TestStateful_DoesNotAdvertiseCapabilitiesTheClientLacks(t *testing.T) {
	env := startBridge(t, testutil.Legacy, false, nil)
	cs := connectLegacy(t, env, nil) // no elicitation handler
	defer cs.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "elicit_legacy", Arguments: map[string]any{"message": "q"}}); err == nil {
		t.Error("elicitation on behalf of a client without the capability must fail")
	}
}

func TestStateful_SessionsSeeOnlyTheirOwnClient(t *testing.T) {
	env := startBridge(t, testutil.Legacy, false, nil)
	report := func(copts *mcp.ClientOptions) string {
		return testutil.Call(t, context.Background(), connectLegacy(t, env, copts), "echo", map[string]any{"report_client": true})
	}
	withElicitation := report(&mcp.ClientOptions{ElicitationHandler: acceptElicitation})
	without := report(nil)
	if !strings.Contains(withElicitation, `"elicitation"`) || strings.Contains(without, `"elicitation"`) {
		t.Errorf("sessions leaked capabilities into each other: with = %s, without = %s", withElicitation, without)
	}
}

func TestStateful_LegacyClientGetsInputRequestsFromAModernUpstream(t *testing.T) {
	env := startBridge(t, testutil.Dual, false, nil)
	cs := connectLegacy(t, env, &mcp.ClientOptions{ElicitationHandler: acceptElicitation})
	defer cs.Close()
	ctx := context.Background()
	// The bridge must be on the upstream's modern leg, where server-initiated requests are forbidden.
	if _, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "elicit_legacy", Arguments: map[string]any{"message": "q"}}); err == nil {
		t.Error("elicit_legacy should not work over the modern leg")
	}
	want := "action=accept answer=42"
	if got := testutil.Call(t, ctx, cs, "elicit_mrtr", map[string]any{"message": "q"}); got != want {
		t.Errorf("elicit_mrtr = %q, want %q", got, want)
	}
}
```

- [ ] **Step 2: 运行，确认失败**

Run: `go test ./internal/bridge/ -run 'TestStateful_ForwardsElicitation|TestStateful_ForwardsSampling|TestStateful_ForwardsRoots|TestStateful_DoesNotAdvertise|TestStateful_SessionsSeeOnly|TestStateful_LegacyClientGetsInput'`
Expected: FAIL

- [ ] **Step 3: 实现**

- 上游发起的请求（只有有状态模式且上游腿是旧协议时才会出现）：
  - `ElicitationHandler` 调 `l.down.Elicit(ctx, req.Params)`。
  - `CreateMessageHandler` 调 `l.down.CreateMessage(ctx, req.Params)`。
  - `roots/list`：给上游客户端加一个接收中间件，方法为 `roots/list` 且下游声明了根目录能力时返回 `l.down.ListRoots(ctx, params)`，否则交给 `next`。
- `relayMRTR`（代理自己的多轮请求循环，做法参照 SDK 的 `serverMultiRoundTripMiddleware`）：
  1. 第一轮调 `call(responses, state)`，两个值取自请求自带的 `inputResponses` 和 `requestState`（旧协议会话两者皆空）。出错或结果不“需要输入”就返回。
  2. 下游会话是新协议时直接返回结果，由客户端自己重试。
  3. 按 `inputRequests` 逐个向下游要答复：`*mcp.ElicitParams` 调 `Elicit`，`*mcp.CreateMessageParams` 调 `CreateMessage`，`*mcp.CreateMessageWithToolsParams` 调 `CreateMessageWithTools`，`*mcp.ListRootsParams` 调 `ListRoots`。
  4. 带着答复和 `requestState` 重新调 `call`。最多 10 次。
  - 读结果里的 `InputRequests` 和 `RequestState` 要按具体类型（`*mcp.CallToolResult`、`*mcp.GetPromptResult`、`*mcp.ReadResourceResult`）做类型switch。
- 控制者在本任务实施中补充的几点（裁定见台账）：
  1. **第一轮必须是下游自己的请求。** 新协议客户端自己重试时带着 `inputResponses` 和 `requestState`；第一轮把它们丢掉，上游就会反复重新提问，直到客户端自己的上限。评审把这一点报为严重问题，修复在提交 a3949da。
  2. **“需要输入”的判定。** 结果带 `inputRequests` 或 `requestState`，或者 `NeedsInput()` 为真，都算。只报 `NeedsInput()` 而两者皆空是上游过载，返回错误；到 10 轮上限也返回错误。向下游逐个要答复。
  3. **`roots/list` 的截取是上游客户端的接收中间件。** `dialUpstream` 用同一次调用挂上：`client.AddReceivingMiddleware(in.middleware, receive)`。后挂的中间件在外层，所以计数中间件必须排在前面，没走 `next` 就答复的 `roots/list` 才会被计数。
  4. **有状态桥上没有新协议下游会话。** SDK 的有状态 HTTP 处理器对带 `_meta.protocolVersion` 或新版本请求头的请求一律回 400（-32022），`server/discover` 除外，任何中间件都看不到它们；Go SDK 客户端连有状态桥时回退到 `initialize`，协商出 2025-11-25。所以“下游是新协议”的分支只在无状态模式（任务 10）生效。
  5. **测试。** 本节 Step 1 的 `TestStateful_LegacyClientGetsInputRequestsFromAModernUpstream` 在实现之前就能通过，因为 Go SDK 客户端在旧协议会话上也会自己处理多轮请求。钉住代理循环的是 `reverse_test.go` 里禁用客户端多轮处理的几条测试；夹具为此多了 `elicit_forever`（每轮都提问）和 `shed`（只报过载）两个工具。
  6. **已知限制。** 旧协议上游发起的提问、采样、根目录请求走下游会话的独立 SSE 流（处理器拿到的是上游连接的 ctx）。不打开这条流的客户端会在这样的调用上得到错误；多轮请求那条路径不受影响。

- [ ] **Step 4: 运行，确认通过**

Run: `go test -race ./internal/bridge/`
Expected: PASS

- [ ] **Step 5: 提交**

```bash
git add internal/bridge
git commit -m "feat: relay upstream-initiated requests and multi round-trip input"
```

---

### Task 10: 无状态模式

**Files:**
- Modify: `internal/bridge/bridge.go`, `internal/bridge/relay.go`, `internal/bridge/notify.go`
- Test: `internal/bridge/stateless_test.go`

**Interfaces:**
- Produces: `func (b *Bridge) sharedLink() *link`：首次调用时连接共享上游并创建共享的代理 Server，连接失败返回 `nil`；上游退出后下一次调用重建。连接绑定桥的生命周期 ctx，所以没有 ctx 参数。`relayMRTR` 多一个参数：`relayMRTR(ctx, ss *mcp.ServerSession, responses, state, call)`，`ss` 是请求自己的会话。

- [ ] **Step 1: 写失败的测试**

`internal/bridge/stateless_test.go`：

```go
func connectModern(t *testing.T, env *testEnv, copts *mcp.ClientOptions) *mcp.ClientSession {
	t.Helper()
	_, cs, err := testutil.ConnectModern(context.Background(), env.URL, env.Token, copts)
	if err != nil {
		t.Fatal(err)
	}
	return cs
}

func TestStateless_ServesModernClients(t *testing.T) {
	env := startBridge(t, testutil.Dual, true, nil)
	cs := connectModern(t, env, nil)
	defer cs.Close()
	ctx := context.Background()
	got := cs.InitializeResult()
	if got.ServerInfo.Name != testutil.ServerName || got.Instructions != testutil.Instructions {
		t.Errorf("identity = %+v", got)
	}
	res, err := cs.ListTools(ctx, nil)
	if err != nil || !slices.Equal(testutil.ToolNamesOf(res.Tools), testutil.ToolNames) {
		t.Fatalf("tools = %+v, %v", res, err)
	}
	if out := testutil.Call(t, ctx, cs, "echo", map[string]any{"name": "mt"}); out != "hello mt" {
		t.Errorf("echo = %q", out)
	}
	_, err = cs.CallTool(ctx, &mcp.CallToolParams{Name: "fail"})
	var werr *jsonrpc.Error
	if !errors.As(err, &werr) || werr.Code != testutil.FailCode {
		t.Errorf("error from upstream = %v, want code %d", err, testutil.FailCode)
	}
}

func TestStateless_SharesOneUpstreamProcess(t *testing.T) {
	env := startBridge(t, testutil.Dual, true, nil)
	var wg sync.WaitGroup
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, cs, err := testutil.ConnectModern(context.Background(), env.URL, env.Token, nil)
			if err != nil {
				t.Error(err)
				return
			}
			defer cs.Close()
			for range 5 {
				if _, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "echo", Arguments: map[string]any{"name": "x"}}); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	wg.Wait()
	if pids := testutil.LivePIDs(env.PidDir); len(pids) != 1 {
		t.Errorf("upstream processes = %v, want exactly one", pids)
	}
}

func TestStateless_RejectsLegacyClients(t *testing.T) {
	env := startBridge(t, testutil.Dual, true, nil)
	resp := post(t, context.Background(), env, initializeBody, nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), `-32022`) || !strings.Contains(string(body), "stateless") {
		t.Errorf("body = %s", body)
	}
	if _, _, err := testutil.ConnectLegacy(context.Background(), env.URL, env.Token, nil); err == nil {
		t.Error("a legacy client must not connect to a stateless bridge")
	}
	if pids := testutil.LivePIDs(env.PidDir); len(pids) != 0 {
		t.Errorf("rejected requests started upstream processes: %v", pids)
	}
}

func TestStateless_RequestCapabilitiesReachUpstream(t *testing.T) {
	env := startBridge(t, testutil.Dual, true, nil)
	report := func(copts *mcp.ClientOptions) string {
		return testutil.Call(t, context.Background(), connectModern(t, env, copts), "echo", map[string]any{"report_client": true})
	}
	withElicitation := report(&mcp.ClientOptions{ElicitationHandler: func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
		return &mcp.ElicitResult{Action: "decline"}, nil
	}})
	without := report(nil)
	if !strings.Contains(withElicitation, `"name":"`+testutil.ClientName+`"`) {
		t.Errorf("clientInfo did not reach the upstream: %s", withElicitation)
	}
	if !strings.Contains(withElicitation, `"elicitation"`) || strings.Contains(without, `"elicitation"`) {
		t.Errorf("capabilities mismatch: with = %s, without = %s", withElicitation, without)
	}
}

func TestStateless_RestartsUpstreamAfterItExits(t *testing.T) {
	env := startBridge(t, testutil.Dual, true, nil)
	cs := connectModern(t, env, nil)
	defer cs.Close()
	ctx := context.Background()
	before := testutil.WaitLivePIDs(t, env.PidDir, 1)
	_, _ = cs.CallTool(ctx, &mcp.CallToolParams{Name: "crash"})
	var err error
	for range 50 {
		if _, err = cs.CallTool(ctx, &mcp.CallToolParams{Name: "echo", Arguments: map[string]any{"name": "again"}}); err == nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("the bridge did not recover: %v", err)
	}
	after := testutil.WaitLivePIDs(t, env.PidDir, 1)
	if after[0] == before[0] {
		t.Error("the upstream was not restarted")
	}
}

func TestStateless_ForwardsListChangedAndResourceUpdates(t *testing.T) {
	env := startBridge(t, testutil.Dual, true, nil)
	watch := func() (*mcp.ClientOptions, <-chan struct{}, <-chan string) {
		changed, updated := make(chan struct{}, 8), make(chan string, 8)
		return &mcp.ClientOptions{
			ToolListChangedHandler:  func(context.Context, *mcp.ToolListChangedRequest) { changed <- struct{}{} },
			ResourceUpdatedHandler: func(_ context.Context, req *mcp.ResourceUpdatedNotificationRequest) { updated <- req.Params.URI },
		}, changed, updated
	}
	copts1, _, _ := watch()
	copts2, changed2, updated2 := watch()
	ctx := context.Background()
	cs1 := connectModern(t, env, copts1)
	cs2 := connectModern(t, env, copts2)
	defer cs2.Close()
	for _, cs := range []*mcp.ClientSession{cs1, cs2} {
		if err := cs.Subscribe(ctx, &mcp.SubscribeParams{URI: testutil.ResourceURI}); err != nil {
			t.Fatal(err)
		}
	}
	cs1.Close() // one of two subscribers leaves
	testutil.Call(t, ctx, cs2, "add_tool", nil)
	recv(t, changed2, "a tools/list_changed notification")
	testutil.Call(t, ctx, cs2, "touch", nil)
	if got := recv(t, updated2, "a resources/updated notification"); got != testutil.ResourceURI {
		t.Errorf("updated URI = %q", got)
	}
}

func TestStateless_UnknownFutureVersionGetsACleanError(t *testing.T) {
	env := startBridge(t, testutil.Dual, true, nil)
	body := `{"jsonrpc":"2.0","id":1,"method":"server/discover","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2027-01-01","io.modelcontextprotocol/clientCapabilities":{}}}}`
	resp := post(t, context.Background(), env, body, map[string]string{
		"MCP-Protocol-Version": "2027-01-01",
		"Mcp-Method":           "server/discover",
	})
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(raw), `-32022`) {
		t.Errorf("status = %d, body = %s", resp.StatusCode, raw)
	}
	if out := testutil.Call(t, context.Background(), connectModern(t, env, nil), "echo", map[string]any{"name": "still"}); out != "hello still" {
		t.Errorf("the bridge stopped working after the bad version: %q", out)
	}
}

func TestStateless_LegacyUpstreamServesModernClients(t *testing.T) {
	env := startBridge(t, testutil.Legacy, true, nil)
	cs := connectModern(t, env, nil)
	defer cs.Close()
	ctx := context.Background()
	if res, err := cs.ListTools(ctx, nil); err != nil || !slices.Equal(testutil.ToolNamesOf(res.Tools), testutil.ToolNames) {
		t.Fatalf("tools = %+v, %v", res, err)
	}
	if out := testutil.Call(t, ctx, cs, "echo", map[string]any{"name": "mt"}); out != "hello mt" {
		t.Errorf("echo = %q", out)
	}
	callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if _, err := cs.CallTool(callCtx, &mcp.CallToolParams{Name: "elicit_legacy", Arguments: map[string]any{"message": "q"}}); err == nil {
		t.Error("an upstream request cannot reach a stateless client; it must fail instead of hanging")
	}
}

func TestStateless_AuthRunsBeforeTheModeCheck(t *testing.T) {
	env := startBridge(t, testutil.Dual, true, nil)
	req, _ := http.NewRequest(http.MethodPost, env.URL, strings.NewReader(initializeBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("a legacy request without a token: status %d, want 401", resp.StatusCode)
	}
}

func TestStateless_ForwardsProgressNotifications(t *testing.T) {
	env := startBridge(t, testutil.Dual, true, nil)
	copts, updates := collectProgress()
	cs := connectModern(t, env, copts)
	defer cs.Close()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "progress", Meta: mcp.Meta{"progressToken": "tok-9"}})
	if err != nil || testutil.Text(t, res) != "done" {
		t.Fatalf("progress = %+v, %v", res, err)
	}
	for _, want := range []float64{1, 2} {
		got := recv(t, updates, "a progress notification")
		if got.token != "tok-9" || got.progress != want {
			t.Errorf("notification = %+v, want progress %v with the original token", got, want)
		}
	}
}

func TestStateless_CancelledCallCancelsUpstream(t *testing.T) {
	env := startBridge(t, testutil.Dual, true, nil)
	cs := connectModern(t, env, nil)
	defer cs.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "slow", Arguments: map[string]any{"ms": 5000}}); err == nil {
		t.Error("a cancelled call must fail")
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Errorf("the cancelled call took %v", elapsed)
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
}

func TestStateless_ModernClientHandlesInputRequests(t *testing.T) {
	env := startBridge(t, testutil.Dual, true, nil)
	cs := connectModern(t, env, &mcp.ClientOptions{ElicitationHandler: acceptElicitation})
	defer cs.Close()
	want := "action=accept answer=42"
	if got := testutil.Call(t, context.Background(), cs, "elicit_mrtr", map[string]any{"message": "q"}); got != want {
		t.Errorf("elicit_mrtr = %q, want %q", got, want)
	}
}

func TestStateful_DualEraClientFallsBackToInitialize(t *testing.T) {
	env := startBridge(t, testutil.Dual, false, nil)
	_, cs, err := testutil.ConnectModern(context.Background(), env.URL, env.Token, nil)
	if err != nil {
		t.Fatalf("a dual-era client must fall back to initialize: %v", err)
	}
	defer cs.Close()
	if cs.InitializeResult().ProtocolVersion != "2025-11-25" {
		t.Errorf("negotiated %q, want the legacy handshake", cs.InitializeResult().ProtocolVersion)
	}
}
```

- [ ] **Step 2: 运行，确认失败**

Run: `go test ./internal/bridge/ -run 'TestStateless_'`
Expected: FAIL（无状态模式下 `getServer` 仍返回 `nil`，客户端连不上）

- [ ] **Step 3: 实现**

- `StreamableHTTPOptions` 加上 `PropagateRequestCancellation: true`，客户端断开响应流时取消才会传到上游（`TestStateless_CancelledCallCancelsUpstream`）。
- `sharedLink`：用桥上的互斥锁保证同一时刻只有一个 goroutine 在连接。锁内检查已有的共享 `link`：它的上游已退出（`up.Done()` 已关闭）或还不存在，就重建：先建不带代理 Server 的 `link`，用 `connectUpstream`（`ctx` 传桥的生命周期 ctx，`ClientOptions` 见下）连接，再 `l.mountProxy(up.session.InitializeResult())`。`getServer` 在无状态模式下返回 `sharedLink().proxy()`，失败时记一条 error 并返回 `nil`。
- 无状态模式的上游 `ClientOptions`：`MultiRoundTrip` 按 Global Constraints；身份是 mt 自己的；`Capabilities` 是 `&mcp.ClientCapabilities{}`；不设 `ElicitationHandler`、`CreateMessageHandler`；通知处理器同 Task 8，区别有两处：
  - 列表变更：遍历 `l.srv.Sessions()`，对每个会话调 `NotifyToolListChanged`、`NotifyPromptListChanged`、`NotifyResourceListChanged`。
  - 查不到进度 token 的通知丢弃，并记一条 debug 日志。
- 订阅引用计数：`SubscribeHandler` 里某 URI 的计数从 0 变 1 时调 `ClientSession.Subscribe`；`UnsubscribeHandler` 里从 1 变 0 时调 `Unsubscribe`。两个处理器都传上游会话的生命周期 `ctx`。
- `initialize` 在无状态模式下的处理：上游已连接，跳过连接步骤，其余与有状态模式相同。
- 控制者在本任务实施中补充的几点（裁定见台账）：
  1. **共享链接不绑定请求的会话。** 无状态下每个请求是一个临时会话，请求处理完就被 SDK 关闭。会话链接的生命周期（`adopt`、`awaitDownstream`、`finish`）会在第一个请求结束时关掉共享上游，所以共享链接不走这条路，由桥负责：上游退出后下一次请求重建；关闭桥时经 `release` 关掉上游并等它退出（`reclaim` 对没有会话的链接直接返回）。
  2. **“下游是新协议”按请求自己的会话判断。** 共享链接没有 `l.down`，`relayMRTR` 从请求的会话读取协议版本；新协议客户端照旧拿到“需要输入”的结果并自己重试。
  3. **链接先于代理 Server 存在。** 上游客户端的通知处理器是链接的方法，连接前就得有链接；代理 Server 的身份要等上游连上才知道。所以 `newLink` 拆出 `mountProxy`，`l.server` 经 `proxy()` 加锁读取。上游连上之后、Server 挂载之前，处理器已经可能运行：需要 Server 的两个处理器（资源更新、列表变更）此时判空并丢弃通知，记一条 debug 日志。评审把未判空的版本报为重要问题，修复在提交 60b95dc。
  4. **上游退出后关闭共享链接上的全部会话。** 它们挂在再也不会有消息的监听流上；关掉之后流结束，客户端才会重新订阅。
  5. **列表变更按会话并行通知。** 每个会话一个 goroutine，10 秒上限，不等待，免得一个卡住的下游监听流堵住上游客户端处理后续通知。
  6. **订阅引用计数按资源 URI 计数**，放在链接自己的 `subMu` 下，并且跨上游的 `Subscribe`/`Unsubscribe` 调用持有，保证一进一出成对。
  7. **已知限制：监听流不跨上游重启。** 重建后的链接是一个新的代理 Server，旧的监听在上游退出时结束。SDK 客户端会在下次 `Subscribe` 时重新打开资源监听，但不会重开连接时建立的列表变更监听，客户端要重连才能再次收到列表变更通知。
  8. **测试。** Step 1 的 `RejectsLegacyClients`、`AuthRunsBeforeTheModeCheck`、`TestStateful_DualEraClientFallsBackToInitialize` 在实现之前就能通过。本任务另加了三条：关闭桥后不留上游进程；上游退出后旧的监听流被结束；Server 挂载之前到达的通知被丢弃。

- [ ] **Step 4: 运行，确认通过**

Run: `CGO_ENABLED=1 go test -race -count=1 ./...`
Expected: PASS

- [ ] **Step 5: 提交**

```bash
git add internal/bridge
git commit -m "feat: add stateless mode sharing one upstream across requests"
```

---

### Task 11: 多桥编排与命令行

**Files:**
- Modify: `internal/bridge/bridge.go`（追加 `Serve` 的多桥版本）, `internal/testutil/client.go`（追加 `FreePort`）, `cmd/root.go`
- Create: `cmd/root_test.go`
- Test: `internal/bridge/serve_test.go`

**Interfaces:**
- Consumes: Task 1 到 Task 10 的全部。
- Produces:
  - `func Serve(ctx context.Context, cfgs []config.Bridge, opts *Options) error`：先为所有桥绑定端口，再一起服务；`ctx` 结束后全部关闭并返回 `nil`。任何一步出错就关闭已启动的桥并返回该错误。
  - `func FreePort(t testing.TB) string`（包 `testutil`）：在 `127.0.0.1` 上取一个空闲端口并立刻释放，返回 `host:port`。
  - `func run(ctx context.Context, cfgPath string, debug bool, stderr io.Writer) error`（包 `cmd`）

- [ ] **Step 1: 写失败的测试**

`internal/bridge/serve_test.go`（`upstreamConfig` 见 Task 4，`testutil.FreePort` 见本任务的 Interfaces）：

```go
func fixtureBridge(t *testing.T, name, listen, behavior string) config.Bridge {
	t.Helper()
	cfg := upstreamConfig(t, behavior)
	cfg.Name, cfg.Listen = name, listen
	return cfg
}

func TestServe_BindsEveryBridgeBeforeServing(t *testing.T) {
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	free := testutil.FreePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	err = Serve(ctx, []config.Bridge{
		fixtureBridge(t, "a", free, testutil.Dual),
		fixtureBridge(t, "b", taken.Addr().String(), testutil.Dual),
	}, nil)
	if err == nil || !strings.Contains(err.Error(), "b") {
		t.Fatalf("err = %v, want a bind error naming bridge b", err)
	}
	if conn, err := net.Dial("tcp", free); err == nil {
		conn.Close()
		t.Error("bridge a is still listening after Serve failed")
	}
}

func TestServe_OneBridgeFailingDoesNotAffectOthers(t *testing.T) {
	ok := fixtureBridge(t, "ok", testutil.FreePort(t), testutil.Dual)
	broken := fixtureBridge(t, "broken", testutil.FreePort(t), testutil.Dual)
	broken.Cmd = "mt-no-such-binary"
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, []config.Bridge{ok, broken}, nil) }()
	env := &testEnv{URL: "http://" + ok.Listen + EndpointPath, Token: ok.Token}
	_, cs, err := testutil.ConnectLegacy(context.Background(), env.URL, env.Token, nil)
	if err != nil {
		t.Fatalf("the healthy bridge does not serve: %v", err)
	}
	cs.Close()
	cancel()
	if err := <-done; err != nil {
		t.Errorf("Serve returned %v", err)
	}
}
```

`cmd/root_test.go`（包 `cmd`；同样需要 `TestMain` 转发到 `testutil.IsHelper` / `testutil.RunHelper`）：

```go
func writeConfig(t *testing.T, behavior string, perm fs.FileMode) (path string, addr string) {
	t.Helper()
	cmd, args, env := testutil.Command(behavior, t.TempDir())
	_, port, _ := net.SplitHostPort(testutil.FreePort(t))
	addr = "127.0.0.1:" + port
	doc := fmt.Sprintf("mcps:\n- name: abc\n  listen: %s\n  token: secret\n  cmd: %s\n  args:\n", addr, cmd)
	for _, a := range args {
		doc += "  - " + a + "\n"
	}
	doc += "  env:\n"
	for _, e := range env {
		for k, v := range e {
			doc += fmt.Sprintf("  - %s: %s\n", k, v)
		}
	}
	path = filepath.Join(t.TempDir(), "mt.yaml")
	if err := os.WriteFile(path, []byte(doc), perm); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, perm); err != nil {
		t.Fatal(err)
	}
	return path, addr
}

// waitUntilConnected polls until a legacy client can connect to the bridge.
func waitUntilConnected(t *testing.T, url string) *mcp.ClientSession {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		_, cs, err := testutil.ConnectLegacy(context.Background(), url, "secret", nil)
		if err == nil {
			return cs
		}
		if time.Now().After(deadline) {
			t.Fatalf("bridge never came up: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestRun_MissingConfigFileIsAnError(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing.yaml")
	err := run(context.Background(), missing, false, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "missing.yaml") {
		t.Fatalf("err = %v", err)
	}
}

func TestRun_ServesBridgesAndStopsWithContext(t *testing.T) {
	path, addr := writeConfig(t, testutil.Legacy, 0o600)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, path, false, io.Discard) }()
	cs := waitUntilConnected(t, "http://"+addr+bridge.EndpointPath)
	if got := testutil.Call(t, context.Background(), cs, "echo", map[string]any{"name": "cli"}); got != "hello cli" {
		t.Errorf("echo = %q", got)
	}
	cancel()
	if err := <-done; err != nil {
		t.Errorf("run returned %v", err)
	}
}

func TestRun_WarnsWhenOthersCanReadTheConfig(t *testing.T) {
	path, _ := writeConfig(t, testutil.Legacy, 0o644)
	var out bytes.Buffer
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, path, false, &out) }()
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(out.String(), "level=WARN") {
		if time.Now().After(deadline) {
			t.Fatalf("no warning was logged: %s", out.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	<-done
}

func TestRun_DebugFlagLogsRequests(t *testing.T) {
	path, addr := writeConfig(t, testutil.Legacy, 0o600)
	var out bytes.Buffer
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, path, true, &out) }()
	cs := waitUntilConnected(t, "http://"+addr+bridge.EndpointPath)
	testutil.Call(t, context.Background(), cs, "echo", map[string]any{"name": "sensitive-argument"})
	cancel()
	<-done
	logged := out.String()
	if !strings.Contains(logged, "method=tools/call") || !strings.Contains(logged, "name=echo") {
		t.Errorf("the request was not logged:\n%s", logged)
	}
	if strings.Contains(logged, "sensitive-argument") {
		t.Errorf("tool arguments must never be logged:\n%s", logged)
	}
}
```

- [ ] **Step 2: 运行，确认失败**

Run: `go test ./internal/bridge/ -run 'TestServe_' && go test ./cmd/`
Expected: FAIL，编译错误 `undefined: Serve` / `undefined: run`

- [ ] **Step 3: 实现**

- `bridge.Serve`：对每个配置 `New` 并 `Listen`；任何一个失败就关闭之前已绑定的监听并返回错误（错误信息里带桥名）。全部绑定后为每个桥起 goroutine 跑 `Serve`。`ctx` 结束或任一桥返回错误时，取消内部 ctx、等所有桥返回；因 `ctx` 结束而停时返回 `nil`，否则返回第一个错误。
- `cmd/root.go`：
  - 根命令 `Use` 为 `mt`，`Short` 为 `Expose local stdio MCP servers over Streamable HTTP`，实现放进 `RunE`。
  - 持久参数 `--config`（配置文件路径，默认 `$HOME/.mt.yaml`）和 `--debug`。去掉 viper 的初始化和全部引用。
  - `run`：解析路径 → 文件不存在时返回 `config file not found: <path>` → 权限对其它用户可读（`perm&0o077 != 0`）时记 warn → `config.Load` → 按级别建 `slog` 文本 logger 写到 `stderr`（`debug` 为真用 `LevelDebug`，否则 `LevelInfo`）→ `bridge.Serve(ctx, cfg.MCPs, &bridge.Options{Logger: logger, Stderr: stderr})`。
  - `Execute` 里用 `signal.NotifyContext` 把 SIGINT 和 SIGTERM 转成 ctx 取消。
- 控制者在本任务实施中补充的几点（裁定见台账）：
  1. 关闭“已绑定但还没服务”的监听，用的是包内未导出的 `(*Bridge).releaseListener`，没有走“用已取消的 ctx 调 `Serve`”的绕路。
  2. `cmd` 包的测试自带 `TestMain`，转给 `testutil.IsHelper` / `testutil.RunHelper`，和 `internal/bridge/main_test.go` 一样，因为夹具就在测试二进制里。
  3. 轮询日志缓冲区的测试要配一把锁：logger、上游 stderr 和测试 goroutine 共用同一个缓冲区。
  4. 留给最终评审的小问题：`TestServe_OneBridgeFailingDoesNotAffectOthers` 在 `Serve` 起 goroutine 后立刻连接，抢在绑定之前会偶发失败；两条 `TestServe_` 传 `nil` 选项，`-v` 下日志会到 stderr。（终审修复已改：测试重试到连上为止，并传入丢弃日志的选项。）

- [ ] **Step 4: 运行，确认通过**

Run: `go mod tidy && go vet ./... && gofmt -l . && go test -race ./...`
Expected: 全部通过，`gofmt -l` 没有输出，`go.mod` 里不再有 viper

- [ ] **Step 5: 提交**

```bash
git add cmd internal go.mod go.sum
git commit -m "feat: wire configuration, bridges and the command line"
```

---

### Task 12: 端到端联调

**Files:** 无新文件。发现缺陷就修复并补测试。

- [ ] **Step 1: 构建并准备一个真实的 stdio server**

Run: `go build -o /tmp/mt .`

选一个真实的 stdio MCP server。优先 `npx -y @modelcontextprotocol/server-everything`（2026-12-24 查到版本 2.5.0），装不上再换 `uvx mcp-server-git`（PyPI 版本 2026.12.18）。写一份临时配置，两个条目指向同一个 server，一个 `stateless: false`，一个 `stateless: true`，各用不同的端口和 token。

- [ ] **Step 2: 用一个真实的 HTTP MCP 客户端联调两种模式**

客户端用 MCP Inspector 的命令行（`@modelcontextprotocol/inspector`，2026-12-24 查到版本 2.20.0）。它不依赖 Go SDK，能验证规范的合规性。对两个端口各跑一遍：

```bash
npx @modelcontextprotocol/inspector --cli http://127.0.0.1:<端口>/mcp --transport http \
  --header "Authorization: Bearer <token>" --method tools/list

npx @modelcontextprotocol/inspector --cli --transport http --server-url http://127.0.0.1:<端口>/mcp \
  --header "Authorization: Bearer <token>" --method tools/call --tool-name <一个只读工具> --tool-args-json '{}'
```

Expected: 两个端口都列出工具并成功调用；mt 的 stderr 里能看到上游进程启动的日志。

联调后补记（2026-12-25）：Inspector CLI 2.20.0 的 `--protocol-era` 默认是 `legacy`，上面的命令打无状态端口会按设计得到 400 -32022；无状态端口要加 `--protocol-era modern`（`auto` 则两种端口都能连）。详见设计第 11 节。

- [ ] **Step 3: 确认鉴权和模式检查对真实客户端生效**

去掉 `--header` 再连一次。Expected: 连接失败，mt 日志里有一条鉴权失败的 warn。

再用 curl 不带 `MCP-Protocol-Version` 头向无状态端口 POST 一个 `initialize` 请求。Expected: 400，响应体里有 `-32022` 和 `stateless`。

- [ ] **Step 4: 确认进程回收**

Inspector 跑完后看 mt 的日志。如果会话没有结束，用 curl 带上日志里的 `Mcp-Session-Id` 发一个带 token 的 DELETE 结束它。Expected: `pgrep -f <server 进程特征>` 找不到残留。给 mt 发 SIGTERM。Expected: mt 退出，且没有残留的子进程。

- [ ] **Step 5: 把联调中发现的与设计不一致之处写回设计文档，提交**

```bash
git add docs/superpowers
git commit -m "docs: record end-to-end verification results"
```

---

## 终审修复补记（2026-12-25）

整分支评审后的唯一一轮修复。只记与上文规则或签名有关的变化，细节见设计文档对应小节。

- **链接的拆除先取消在途调用**（设计 5.7）：`link` 登记它两个方向上的在途调用，`finish`、`reclaim`、`release` 和客户端的 DELETE 都先取消它们再关闭任何东西；`Serve` 等到上游进程退出才返回。`shutdownTimeout` 改为变量供测试缩短。
- **有状态桥的模式检查多拦一种请求**：带现代 `MCP-Protocol-Version` 请求头的请求由 mt 以纯文本 400 拒绝（上文 Global Constraints 和任务 3 的规则已改）。
- **SDK 的记录降为 Debug**（设计 5.9）：`Bridge.sdkLogger()` 把交给 SDK 的 logger 的 Warn 以下记录降为 Debug。
- **`http.Server` 设 `IdleTimeout`**（2 分钟）；`adopt`、`abandon` 先取桥的锁再取链接的锁，与 `sharedLink` 同序。
- **`connectUpstream` 的超时路径**见任务 4 的补注；`upstream` 多了一个职责：连接结束后释放为它派生的 ctx（`await` 里）。
