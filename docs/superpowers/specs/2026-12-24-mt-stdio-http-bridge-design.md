# mt：stdio MCP → HTTP MCP 桥接服务（设计）

日期：2026-12-24

关联：[文件日志与守护进程（设计）](2026-12-25-mt-logging-and-daemon-design.md)。日志与守护进程以该文为准。

**2026-12-26 起桥不再有模式和会话。** 配置里没有 `stateless`，每座桥只有一个上游进程，两代协议的客户端都按无状态方式服务。这些以[无状态桥设计](2026-12-26-mt-stateless-for-both-generations-design.md)为准，与本文冲突的地方以它为准。它取代的小节：5.1 的 `stateless`、5.3 的模式检查、5.5 里为旧客户端翻译输入请求的那一段、5.6、5.7 里关于下游会话的部分、5.8，以及第 7 节里与会话有关的限制。本文正文保持写作当时的原样。

## 1. 意图

`mt` 是一个常驻进程。它读取一份 YAML 配置，为其中每个条目开一个 HTTP 监听地址，把一个只能通过 stdio 启动的本地 MCP server 暴露成 Streamable HTTP 端点，并要求 bearer token 鉴权。

**为什么**：用户原话是“开发一个 mcp 转换服务，把本地 stdio 协议的 mcp 转换成 http 协议的 mcp”。监听地址是 `0.0.0.0` 且要求 token 鉴权，所以服务对象是不在本进程树里的 HTTP MCP 客户端（其它机器或容器）。用户没有说明具体使用场景，这一点是推断。

**谁定的**：

- 用户定下的：配置驱动；配置字段与示例（见 5.1）；新旧两代协议都要支持，用 `stateless` 开关选择；需要 token 鉴权；桥接方式选“方案 A：双角色中继”。
- 其余做法是设计者的提议，列在第 10 节，供复核。

## 2. 目标、非目标、反目标

### 目标

1. 每个配置条目是一个独立运行的桥：独立监听地址、独立上游进程、独立日志前缀（2026-12-25 起改为日志里的 `bridge=` 属性）。
2. 新旧两代协议都支持。新指 2026-07-28（无状态，每个请求自带 `_meta`，只有 POST）；旧指 2025-11-25 及更早（`initialize` 握手加会话）。
3. 所有请求必须带正确的 bearer token。
4. 对客户端尽量透明：能力、指令、工具、提示、资源、错误码、`_meta`、通知、取消、多轮请求（MRTR）都原样到达。
5. 上游子进程的生命周期被正确管理：会话结束或上游退出时不留残留。

### 非目标

- 无状态桥（`stateless: true`）不服务旧协议客户端。这类请求会被明确拒绝（见 5.3）。要服务旧协议客户端就用 `stateless: false`。
- 不实现 OAuth 2.1 授权框架（受保护资源元数据、动态注册等）。只支持静态 bearer token。
- 不支持已废弃的 HTTP+SSE（2024-11-05）传输。
- 不做“新协议客户端 + 旧协议上游”时上游发起的采样、提问、根目录请求的转换（原因见 5.8）。
- 不透传自定义（非标准）方法；不支持 tasks 扩展。
- 不做配置热加载、监控指标、管理 API、健康检查端点。
- 不支持浏览器跨站调用（不处理 CORS 预检）。

### 反目标

以下任何一条发生，即使功能“能用”也算失败：

- 不带 token 或带错误 token 的请求能调用上游工具，包括通过比较耗时侧信道判断 token。
- token 出现在日志里，或被传给上游进程。
- 会话结束后子进程残留；上游崩溃后有状态会话变成不报错的僵尸。
- 为了“兼容”而静默改写协议语义，例如吞掉上游的错误、伪造能力、把失败包装成成功。

## 3. 约束

- Go 1.27.5。仓库当前是 cobra 脚手架（`main.go`、`cmd/root.go`），`go.mod` 里还带着 viper。
- 依赖官方 `github.com/modelcontextprotocol/go-sdk` v1.9.1（MIT）。HTTP 侧和 stdio 侧都用它，不再引入其它 MCP 实现。
- 配置文件格式以用户给出的示例为准。
- 传输行为以 MCP 规范 2026-07-28（新版）和 2025-11-25（旧版）为准。
- 目标平台是 Linux。子进程的终止序列由 SDK 负责，不为其它平台做特殊处理。

## 4. 考虑过的方案

### 方案 A：双角色中继（选用）

代理对 HTTP 客户端是 SDK 的服务端，对 stdio 进程是 SDK 的客户端，中间用一个接收中间件把每种请求转发给上游并把结果原样返回。

- 优点：会话、SSE、协议版本和请求头校验、MRTR、订阅流都由官方 SDK 负责，升级 SDK 即可跟上规范。核心逻辑预计几百行。
- 代价：只有 SDK 建模的方法和字段能通过，未知字段被丢弃，自定义方法不转发。SDK 有两处没留公开接口，需要变通（见 5.6）。

### 方案 B：原始 JSON-RPC 管道

自己实现 HTTP 传输，把 stdio 的每一行消息原样搬运；多个请求共用进程时再做 JSON-RPC id 重映射。

- 优点：线上字节级完全透明。
- 代价：新旧两套 HTTP 传输都要自己写并跟着规范演进（官方 SDK 里 Streamable HTTP 部分约三千行）。通知归属、取消、流生命周期这些边界情况全靠自己测。

### 方案 C：镜像上游特性

把上游的 tools、prompts、resources 同步注册进代理的 SDK Server，由 SDK 原生应答列表请求。

- 优点：`list_changed` 由 SDK 原生发出，不需要变通。
- 代价：多一份需要同步和核对的状态，上游注册了 SDK 拒收的特性时会出问题，列表分页和缓存字段不再反映上游的真实行为。放弃。

**用户选了 A。** 理由是这个服务的价值在于把两种传输接起来，传输合规交给参考实现最稳妥；只有需要透传自定义方法或 SDK 尚未支持的字段时才值得选 B。

## 5. 设计

### 5.1 配置

```yaml
mcps:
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
```

| 字段 | 必填 | 含义与校验 |
| --- | --- | --- |
| `name` | 是 | 桥的名称，用于日志。配置内唯一。 |
| `listen` | 是 | `host:port`。必须是可绑定的地址，配置内唯一。 |
| `token` | 是 | bearer token，非空。缺失即配置错误（鉴权不能被静默关闭）。 |
| `stateless` | 否 | 默认 `false`。`true` 用无状态模式，`false` 用有状态模式。 |
| `cmd` | 是 | 可执行文件。不经 shell，按 `exec.Command(cmd, args...)` 启动。 |
| `args` | 否 | 参数列表，原样传递。 |
| `env` | 否 | “单项映射列表”，每项恰好一个键，键非空。 |

解析规则：

- 用 `go.yaml.in/yaml/v3` 解码，开启 `KnownFields(true)`，写错的字段名直接报错。
- 不用 viper 解析。实测 viper v1.21.0 会把键名转成小写，`ABC` 变成 `abc`，而环境变量名区分大小写。`cmd/root.go` 里现有的 viper 初始化要替换掉。
- 校验错误的信息要带条目序号或名称和字段名。
- `mcps` 缺失或为空视为配置错误：没有桥可跑，直接报错退出。
- 子进程的环境变量 = mt 自己的环境变量，再叠加 `env` 里给出的键值（同名以配置为准）。
- `args` 的每一项按 YAML 规则解析：以保留字符 `@`（或反引号）开头的值必须加引号，例如 `npx` 的包名要写成 `"@modelcontextprotocol/server-everything@2.5.0"`，否则解码报 `found character that cannot start any token`（联调时踩到，见第 11 节）。
- 命令行沿用脚手架的 `--config` 参数。未指定时找 `$HOME/.mt.yaml`。找不到文件时报错退出，并在信息里列出找过的路径。

### 5.2 整体结构

每个配置条目对应一个桥（bridge）。桥拥有：

- 一个 `http.Server`，监听 `listen`。
- 一个上游管理器：负责启动子进程、建立 SDK 客户端会话、感知退出、按需重启。
- 中继逻辑：构造代理用的 SDK `Server`，并在上面挂转发中间件。

启动时先为所有桥绑定端口。任何一个绑定失败就整体退出并报错，不留下只启动了一半的状态。运行期一个桥出错（例如上游起不来）不影响其它桥。

### 5.3 HTTP 外壳

- 只有 `/mcp` 这个精确路径提供 MCP 服务，其它路径返回 404。
- 处理链从外到内：token 鉴权 → 模式检查 → `http.NewCrossOriginProtection().Handler(...)` → `mcp.NewStreamableHTTPHandler(getServer, opts)`。
- `StreamableHTTPOptions`：
  - `Stateless` 取自配置的 `stateless`。
  - 有状态模式设 `SessionTimeout` 为 1 小时（见 5.7）。
  - 无状态模式设 `PropagateRequestCancellation` 为 `true`。规范要求服务端把客户端断开响应流当作取消该请求，而 SDK 这一项默认是关的。
  - 其余保持默认：响应默认 SSE、SSE 保活默认、请求体上限默认 4 MiB、SDK 自带的 localhost Host 头校验保留。
- `http.Server` 设置合理的 `ReadHeaderTimeout`（10 秒）和 `IdleTimeout`（2 分钟）。`IdleTimeout` 只作用于请求之间空闲的 keep-alive 连接：`net/http` 只在连接进入空闲状态后才设读超时，请求流进行中的连接是活跃连接，不受影响。没有它，未鉴权的客户端可以无限期持有空闲连接。

**模式检查**：拒绝不属于本模式的请求。SDK 自己的处理器在这一点上不够干净，所以 mt 在它外面加一层判断。两种检查都发生在 token 鉴权之后，都不读请求体。

- **无状态桥**：`MCP-Protocol-Version` 请求头缺失，或早于 2026-07-28 → 返回 400。响应体是一个 JSON-RPC 错误：
  - 错误码 -32022（`UnsupportedProtocolVersion`）。
  - `data.supported` 列出上游支持的现代版本。上游腿是旧协议时就是 `["2026-07-28"]`。
  - `data.requested` 是请求声明的版本。没带请求头时按 2025-03-26。
  - `id` 为 `null`。
  - 消息里说明这座桥是无状态的，要服务旧协议客户端需要把 `stateless` 设为 `false`。
- **有状态桥**：`Mcp-Method` 请求头是 `server/discover`（双代客户端的探测），或 `MCP-Protocol-Version` 请求头不早于 2026-07-28（跳过探测的现代客户端）→ 返回 400，响应体是纯文本，说明这座桥只服务旧协议版本，要服务 2026-07-28 客户端需要把 `stateless` 设为 `true`。

两种拒绝都不记日志（日志清单见 5.9，只有鉴权失败记 warn），被拒绝的请求也不会启动上游进程，有状态桥也不会为它建立链接。排查“客户端连不上”时，先看客户端收到的 400 响应体。

mt 自己拦下现代版本请求头的原因：交给 SDK 的话，它会回一个 -32022 的 JSON-RPC 错误，消息里提示设置 `StreamableHTTPOptions.Stateless`，那是 mt 的用户设不了的选项；它还会为此记一条 warn，并且先为这个请求建一个会话和链接。**残留情形**：请求头里没有现代版本、只在请求体 `_meta` 里声明了 `protocolVersion` 的请求，mt 不读请求体，看不到它，仍由 SDK 拒绝：400 -32022 加一条 warn（SDK 还会先要求 `MCP-Protocol-Version` 头与之一致）。有状态桥的合法客户端是旧协议的，不会这样发。

为什么不让 SDK 自己处理这两件事：

- 无状态处理器其实会容忍旧协议客户端，但每个请求都是用完即关的临时会话。旧协议客户端的 `resources/subscribe` 会得到成功应答，却永远收不到更新，因为既没有会话也没有 GET 流。会话关闭时 SDK 只清自己的登记表，不调 `UnsubscribeHandler`，上游订阅永远不释放。无状态连接上服务端也不能向客户端发请求，上游的提问、采样、根目录请求都到不了客户端。明确的错误好过让客户端在半可用的状态里碰壁。
- 有状态处理器对 `server/discover` 网开一面，交给默认处理器应答。而此时还没有会话和上游，应答里的能力只能是占位值，等于伪造能力。规范对“旧服务端”的规定就是返回一个不带现代 JSON-RPC 错误体的 4xx，双代客户端据此回退到 `initialize`，纯文本 400 正是这个形状。
- 没带 `Mcp-Method` 头的 `server/discover` 到不了代理的中间件：不带现代 `_meta` 时，SDK 在自己的方法门里就以 -32601 拒绝它（这道门在中间件之前）；带现代 `_meta` 就要求带 `MCP-Protocol-Version` 头，而那样的请求头已被上面的检查拦下。所以有状态桥上代理从不转发 `server/discover`，这条转发只在无状态桥上发生（见 5.5）。

**token 鉴权**：

- 从 `Authorization` 头取值，形式必须是 `Bearer <token>`，`Bearer` 大小写不敏感。
- 用 `subtle.ConstantTimeCompare` 比较 token 的 SHA-256 摘要（摘要比较可以避免长度不同时提前返回）。
- 失败时返回 401，带 `WWW-Authenticate: Bearer realm="mt"`；如果请求带了 token 但不对，再追加 `error="invalid_token"`。响应体是一行简短说明。
- GET、POST、DELETE 一律要求鉴权。鉴权在读请求体之前完成，未鉴权的请求不触碰任何上游资源。
- 鉴权失败记一条 warn 日志，含桥名和客户端地址，不含 token。

### 5.4 上游连接

**启动子进程**：

- `exec.Command(cmd, args...)`，设置 `Env`（见 5.1）。
- 上游的 stderr 每个非空行记成一条带桥名的 WARN 日志，见新设计 5.5。
- stdin 和 stdout 不自己设置，交给 SDK 的 `mcp.CommandTransport` 接管。

**建立会话**：`mcp.NewClient(impl, opts)`，再 `client.Connect(ctx, &mcp.CommandTransport{Command: cmd}, sessionOpts)`。

**判断上游是哪一代**（两种模式用同一套顺序，也就是规范推荐给双代客户端的顺序）：

1. 先按默认方式连接。SDK 的 `Connect` 会先发 `server/discover`：上游返回结果说明它是新协议或双代，走新协议腿；上游回一个错误，SDK 自动回退到 `initialize`，走旧协议腿。
2. 如果第 1 步在超时内没有完成（有些旧 server 对未知方法根本不回应），终止这个子进程，换一个新子进程，用 `ClientSessionOptions{ProtocolVersion: "2025-11-25"}` 直接 `initialize`。
3. 第 2 步成功后，在这个桥内记住“该上游需要直接走旧协议”，之后的连接跳过第 1 步。规范也建议把代际判断结果缓存到进程生命周期结束。
4. 两步都失败则报错，错误信息包含两步各自的原因。

**超时**：每次连接尝试（进程启动加握手或探测）最多 60 秒。超时后 mt SIGKILL 该子进程，并取消这次连接自己的 ctx（从桥的 ctx 派生，连接存续期间一直有效），SDK 的 `Connect` 于是放弃握手、走完它自己的关闭序列才返回；若超时是因为桥本身在关闭，则照旧报告连接本身的错误，不再换进程重试旧协议。mt 给 `exec.Cmd` 设 `WaitDelay`（5 秒）：子进程退出后若有孙进程继承了 stdio 管道并继续存活，`cmd.Wait` 最多等这么久就关闭 mt 这一端的管道，SDK 的关闭序列随之返回，而不是在三次等待后以 unresponsive subprocess 收场；stderr 的拷贝 goroutine 也随之结束，不会与退出时补写残行的 `flushPartial` 并发。

**连接绑定在桥的 ctx 上**，不绑定触发它的那个 HTTP 请求：

- 连接操作（包括第 2 步的重试和第 3 步的缓存）由桥的生命周期 ctx 控制，会一直跑到成功或失败为止。发起请求的一方只是等待它的结果，并用自己的 ctx 决定还要不要等。
- 原因：对“不回应未知方法”的旧上游，第 1 步要等满 60 秒才换进程重来，而常见的 HTTP MCP 客户端等 `initialize` 只等 30 到 60 秒。如果连接跟着请求走，客户端一断开第 1 步就被取消，缓存写不进去，每次重试都从头开始，这座桥对这类上游就永远不可用。绑定在桥上，最坏情况是第一个请求在客户端一侧超时，缓存照样写入，后续连接直接走第 2 步。
- 有状态模式下，等待连接的请求如果先结束了（客户端放弃），会话随之结束；连接一完成就关闭这个上游，不留进程。
- 考虑过在桥启动时先探测一次（起进程、探测、关闭、缓存），把这段延迟挪到启动期。没有采用：它多出一条启动期任务和就绪判断；有状态模式每个会话仍要重新起进程，延迟省不掉多少；而“不回应未知方法”的上游很少见，代价只在每个桥的第一次连接付一次。

**`ClientOptions`**：

- `MultiRoundTrip: &mcp.MultiRoundTripOptions{Disabled: true}`。这样上游“还需要客户端输入”的结果会原样回到代理，由代理交给 SDK 服务端那一侧处理。
- 通知处理器全部设置，用于转发：`ToolListChangedHandler`、`PromptListChangedHandler`、`ResourceListChangedHandler`、`ResourceUpdatedHandler`、`LoggingMessageHandler`、`ProgressNotificationHandler`。
- 有状态模式（上游与下游会话一一对应）：
  - `Implementation` 用下游 `initialize` 请求里的 `clientInfo`。
  - `Capabilities` 按下游声明的 `capabilities` 映射（注意 SDK 里 `Roots` 字段被忽略，要用 `RootsV2`）。
  - 只有下游声明了对应能力时，才设置 `ElicitationHandler`、`CreateMessageHandler`，根目录能力同理。原因：SDK 的规则是“设了处理器就自动向上游宣告该能力”，而代理不应该替下游多报。
- 无状态模式（所有请求共用上游）：
  - `Implementation` 用 mt 自己的身份，`Capabilities` 是空的 `ClientCapabilities`，不设采样、提问、根目录处理器。
  - 下游每个请求 `_meta` 里的 `clientInfo` 和 `clientCapabilities` 透传给上游，所以上游看到的仍然是真实客户端的能力。

**感知上游退出**：`ClientSession.Wait()` 返回，或调用返回包装了 `mcp.ErrConnectionClosed` 的错误。

### 5.5 中继：转发中间件

`getServer` 返回一个配置好的 `*mcp.Server`，上面挂一个接收中间件。SDK 的接收中间件签名为 `func(ctx, method string, req mcp.Request) (mcp.Result, error)`，对标准方法都会调用，并且可以替换结果或返回错误。

**代理 Server 的配置**：

- 无状态模式：上游连上之后才创建共享的 Server，所以 `Implementation`、`Instructions`、`Capabilities` 直接取上游的值。
- 有状态模式：Server 先于上游创建（见 5.7）。`Implementation` 先用 mt 自己的身份，`Capabilities` 先用不宣告任何能力的空值（`&mcp.ServerCapabilities{}`），真正的值在 `initialize` 结果里改写。占位值取空而不是“全部特性都开”，是为了不宣称上游未必有的能力。
- 两种模式都不设 `CompletionHandler`：`completion/complete` 由中间件转发，不需要它。`SubscribeHandler` 和 `UnsubscribeHandler` 两种模式都设（SDK 要求成对出现）。

**`initialize`**（有状态模式在这里才启动上游）：

1. 取 `req.GetSession()` 得到下游会话，记在本会话的状态里。
2. 用下游的 `clientInfo` 和 `capabilities` 连接上游。失败则返回错误，会话随之关闭。
3. 调用 `next`，让 SDK 完成它自己的 `initialize` 处理。
4. 把结果里的 `capabilities`、`serverInfo`、`instructions` 换成上游的值。`protocolVersion` 保持 SDK 与下游协商出的值。

**直接转发并返回上游结果的方法**：

| 下游方法 | 上游调用 |
| --- | --- |
| `server/discover` | `ClientSession.Discover` |
| `tools/list` | `ListTools` |
| `tools/call` | `CallTool` |
| `prompts/list` | `ListPrompts` |
| `prompts/get` | `GetPrompt` |
| `resources/list` | `ListResources` |
| `resources/templates/list` | `ListResourceTemplates` |
| `resources/read` | `ReadResource` |
| `completion/complete` | `Complete` |

- `server/discover` 只在上游腿是新协议时转发，否则交给 SDK 默认处理器。无状态桥上上游已连接，SDK 客户端的探测又总是带 `Mcp-Method` 头，所以总是转发；有状态桥上 `server/discover` 到不了中间件（见 5.3），这个分支在有状态桥上不会执行。
- `tools/call` 到达中间件时的参数类型是 `CallToolParamsRaw`，要转成 `CallToolParams` 再调用上游。`arguments` 原样传递，`inputResponses` 和 `requestState` 也原样带上，这是 MRTR 重试能到达上游的关键。

**多轮请求（旧协议客户端）**：SDK 自带的 MRTR 中间件在这里帮不上忙。它是 `NewServer` 时装上的，位于代理后来添加的中间件内侧，而转发在代理的中间件里完成，不会经过它。所以对旧协议会话，代理自己完成这个循环：上游返回“需要输入”的结果时，按 `inputRequests` 逐个调用 `ServerSession.Elicit`、`CreateMessage` 或 `ListRoots`，把答复放进 `inputResponses`、把 `requestState` 原样带回，重新转发。最多重试 10 次，与 SDK 的上限一致。做法参照 SDK 的 `serverMultiRoundTripMiddleware`（`mcp/mrtr.go:138-220`）。新协议客户端不需要这一步，结果原样返回，由客户端自己重试。

实施中补充的两点（任务 9）：

- 循环的第一轮就是下游自己的请求，连同它带来的 `inputResponses` 和 `requestState`。新协议客户端自己重试时正是带着这两个字段，丢了它们上游就会反复重新提问。
- 有状态桥上只有旧协议会话：带新版本请求头的请求被 mt 的模式检查拒绝（见 5.3），只在 `_meta` 里带 `protocolVersion` 的请求被 SDK 拒绝。所以“新协议客户端自己重试”只出现在无状态桥上。结果只报“需要输入”却既没有请求也没有状态时，是上游过载，代理回错误。

**透传规则**：

- 参数里的 `_meta` 原样转发，只删掉 `io.modelcontextprotocol/protocolVersion` 这一个键，由 SDK 客户端注入上游腿实际协商的版本。
- `server/discover`、四个列表方法和 `resources/read` 的结果带 SDK 的缓存字段 `ttlMs` 和 `cacheScope`。`cacheScope` 在线上是必填的，缺省的含义是 `public`。SDK 自己的处理器会在应答前把缺省值填上，转发路径绕过了它们，所以代理在返回前补：上游没给就是 `public`，给了就原样保留。不补的话，空字符串会到达新协议客户端，严格的客户端把整个结果判为无效（2026-12-25 用一个 Python SDK 写的真实上游联调时发现，见第 11 节）。这六种结果一律返回一份拷贝，既不改也不转交上游的对象：上游走新协议腿并且设了 TTL 时，SDK 客户端会把缓存的同一个结果交给每个请求，而 SDK 在中间件返回之后还会往结果上写标注，共用的对象就会被并发的请求同时读写。
- 转发保持上游给出的形状。SDK 自己的处理器在应答前还会做三件事，转发不做：结果同时带内容和多轮请求字段时回 -32603、把缺失的数组补成空数组、给资源内容补上 URI 和 MIME 类型。只有不合规范的上游才会碰到，这时客户端看到的就是上游给的。
- 调用上游时使用下游处理函数的 `ctx`。这样下游取消请求时，SDK 会自动向上游发 `notifications/cancelled`。
- 上游返回的 JSON-RPC 错误原样返回：错误码、消息、`data` 都不变。

**需要空结果的方法**：`ping`、`logging/setLevel`、`resources/subscribe`、`resources/unsubscribe`、`subscriptions/listen` 的结果类型在 SDK 里未导出，中间件不能自己构造。这些方法不替换结果，由 SDK 默认处理器产生结果，转发放在副作用里：

- `ping`：上游腿是旧协议时先调 `ClientSession.Ping`，出错就返回错误，成功再调 `next`。上游腿是新协议时不转发（新版协议已移除 `ping`）。
- `logging/setLevel`：上游腿是旧协议时调 `SetLoggingLevel`，再调 `next`。上游腿是新协议时只调 `next`，因为新协议没有会话级的日志级别：级别由每个请求在 `_meta` 里声明（`io.modelcontextprotocol/logLevel`），没声明的请求收不到日志通知。所以旧协议客户端设置的级别到不了新协议腿的上游，双代上游经有状态桥时不会发日志通知（联调证实，见第 11 节）。
- 订阅：通过 `ServerOptions.SubscribeHandler` 和 `UnsubscribeHandler` 转发到 `ClientSession.Subscribe` 和 `Unsubscribe`。统一传上游会话的生命周期 `ctx`。注意 SDK 的 `Subscribe` 在新协议腿上是非阻塞的，自己派生 `ctx` 去开监听流，并且对同一个 URI 幂等；`Unsubscribe` 则会直接取消该 URI 的上游监听。所以共用上游时，`Unsubscribe` 之前必须先看引用计数（见 5.7）。

### 5.6 上游到下游：通知与请求

**列表变更**（`notifications/tools|prompts|resources/list_changed`）：上游的通知处理器被调用后，代理要通知所有下游会话。两种会话走不同的路：

- 新协议会话（开着 `subscriptions/listen` 流）：遍历 `Server.Sessions()`，对每个会话调 `NotifyToolListChanged`、`NotifyPromptListChanged`、`NotifyResourceListChanged`。
- 旧协议会话：SDK 没有公开的推送接口，`Notify*ListChanged` 只发给监听流。变通办法是在代理 Server 上加一个哨兵特性（一个 tool、prompt 或 resource）再立刻移除。SDK 对这两次变更都会安排一次通知（10 毫秒防抖），由它把通知发给旧会话；特性集随即恢复为空，不会让代理多宣告能力。列表类请求都由中间件转发，所以哨兵不会出现在任何列表结果里。

**资源更新**（`notifications/resources/updated`）：调 `Server.ResourceUpdated`，SDK 会分发给新旧两种订阅者。

**进度与日志**（`notifications/progress`、`notifications/message`）：

- 问题：SDK 客户端调用这些处理器时给的是连接的 `ctx`，处理器不知道通知属于哪个下游请求。而 SDK 服务端只有拿到“该请求处理函数的 `ctx`”才能把通知写到那个请求的 POST 流上。
- 办法：转发 `tools/call`、`prompts/get`、`resources/read` 时，如果请求的 `_meta` 带 `progressToken`，先复制 `_meta`，把 token 换成代理生成的唯一值，并在登记表里记下“代理 token → 原始 token、下游会话、下游处理函数的 `ctx`”。上游通知到达时按 token 查表，把 token 还原成原值，用登记的 `ctx` 调 `NotifyProgress` 或 `Log`。调用返回时删除登记项。
- 查不到 token 的通知（上游没带 token 的日志消息）：
  - 有状态模式：上游与下游会话一一对应，直接发给这个会话。
  - 无状态模式：丢弃，并记一条 debug 日志。
  - 联调证实参考 server 发的日志通知就是这一种（第 11 节）：它用 TypeScript SDK 按请求发日志，`notifications/message` 不引用请求的进度 token，即使请求带了也查不到。所以无状态桥上它的日志通知到不了客户端；进度通知能到，因为上游把它写在 `params.progressToken` 里。
- 实施中补充的机制（任务 8）：SDK 的客户端把上游的响应就地交付给等待中的调用，却把响应之前到达的通知排队交给另一个 goroutine。所以代理在释放登记项之前，先等上游连接上“已读取”和“已处理”的请求数与通知数持平，上限 1 秒；超时后把两者对齐，免得一条被 SDK 丢弃的消息让之后的调用反复等待。释放的登记项去掉其中的 `ctx` 后再保留一段（每个链接最多 256 条），迟到的通知仍能把 token 还原成下游的值，并走会话的独立流。代理生成的 token 带每个链接独有的随机前缀，不可猜测。

**上游发起的请求**（旧协议上游用 JSON-RPC 请求向客户端要东西）。只有在“有状态模式且上游腿是旧协议”时才有明确的转发对象：

- `elicitation/create` → `ServerSession.Elicit`
- `sampling/createMessage` → `ServerSession.CreateMessage` 或 `CreateMessageWithTools`
- `roots/list` → 用客户端的接收中间件截获，返回 `ServerSession.ListRoots` 的结果

这些处理器拿到的是上游连接的 ctx，不带下游请求的标识，所以 SDK 把请求写在该会话的独立 SSE 流（GET 流）上。不打开这条流的客户端会在这样的调用上得到错误，而不是一直等着；要支持这类客户端，得把上游的异步请求对应到并发的下游请求上，本设计不做。

其它组合下这些请求到不了下游（见 5.8）。

**下游发给上游的通知**：

- `notifications/initialized`：SDK 客户端连接时已经自动发过，不用处理。
- `notifications/cancelled`：`ctx` 取消时 SDK 自动发送，不用处理。
- `notifications/roots/list_changed`：不转发（见第 7 节）。

### 5.7 会话与进程的生命周期

**有状态模式（`stateless: false`）**：每个 HTTP 会话独占一个 stdio 子进程。

- SDK 对每个不带 `Mcp-Session-Id` 的 POST 调一次 `getServer` 并新建会话。此时只创建代理 Server 和会话状态，不启动上游。
- `initialize` 到达时才启动上游并连接。如果首个 POST 不是 `initialize`，SDK 在代理的中间件之前就拒绝它：应答是一条带 JSON-RPC 错误的 SSE 响应。请求结束后 SDK 因为会话没有初始化而关闭它。桥为这个会话建的链接在创建它的请求结束时被忘掉，不留状态。
- 客户端在 `initialize` 完成之前断开：连接照常跑完（它绑定在桥的 ctx 上），SDK 因为应答无法送达而关闭会话，上游进程随即被回收。代际判断的结果照样被记住。
- 会话结束的触发：客户端发 DELETE；1 小时内没有新的 POST，SDK 因空闲超时关闭会话；上游进程退出。
- 两个方向任一结束都要关闭另一方向：
  - 会话结束 → `ClientSession.Close()`。SDK 的实现是关 stdin、等待、SIGTERM、等待、SIGKILL。
  - 上游退出 → `ServerSession.Close()`。客户端下次请求会得到 404，重新 `initialize` 会得到新进程。
- **链接的拆除先取消它在途的全部调用，两个方向都取消**：转发的请求（含多轮请求的每一轮）、上游发起的提问、采样、根目录请求，都跑在链接登记的、随链接结束而取消的 ctx 下；链接一旦开始结束，新的调用拿到的是已取消的 ctx。原因是 SDK 的 `Close` 先等在途的处理函数返回再关连接，而转发请求的处理函数等上游，上游的请求等下游答复，下游连接又要等排空后才关闭，关停时这几者会围成一个环。取消让每个处理函数返回，SDK 的关闭序列随即运行并终止上游进程；`Serve` 等到上游进程退出才返回。链接由哪一端结束做法都一样：客户端 DELETE（mt 在把 DELETE 交给 SDK 之前先取消该会话链接的调用，因为 SDK 应答 DELETE 的方式就是关闭会话，同样要排空在途处理函数）、空闲超时、上游退出、mt 关闭。
- **绑定上游与链接结束的竞争**：`initialize` 连接上游期间会话可能已经结束。`finish` 在快照里标记链接已结束，`setUpstream` 拒绝把上游绑到已结束的链接，`initialize` 随即关闭这个上游并返回错误；这个上游既没有启动日志也没有退出日志，因为它从未属于这个链接。启动日志在绑定时的同一把锁下写入，不会晚于同一个上游的退出日志。
- 实现：每个会话一个 goroutine，同时等 `ServerSession.Wait()` 和 `ClientSession.Wait()`，先返回的触发另一方向关闭。上游还在连接中时会话就结束的情形，见 5.4。
- 空闲超时取 1 小时是因为 SDK 的空闲计时只看 POST：只挂着 GET 流的客户端也算空闲。时间太短会让长时间闲置的活跃客户端丢失会话。
- mt 关闭时关闭所有下游会话，进而回收上游进程。

**无状态模式（`stateless: true`）**：所有请求共用一个 stdio 子进程。

- SDK 对每个请求调一次 `getServer`。首次调用时启动并连接共享上游，再创建共享的代理 Server。并发的首次请求只启动一次。
- 共享链接不绑定任何请求的会话。每个请求是一个临时会话，应答完就被 SDK 关闭，所以按会话走的生命周期在这里不适用：链接由桥负责，上游退出后下一次请求重建，mt 关闭时直接关掉上游并等它退出。
- 上游退出：进行中的请求失败；旧代理 Server 上的会话全部关闭，挂在它上面的监听流随之结束；下次请求自动重启上游并重建代理 Server。下游的监听不跨重启保留（见第 7 节）。
- 上游资源订阅需要引用计数：多个下游会话可能订阅同一个 URI，而 SDK 客户端的 `Unsubscribe` 会直接取消该 URI 的上游监听。上游只在第一个订阅者出现时 `Subscribe`，最后一个离开时 `Unsubscribe`。无状态桥上只有新协议客户端，订阅全部来自 `subscriptions/listen`；SDK 在每个监听开始时调 `SubscribeHandler`，在监听流结束时调 `UnsubscribeHandler`，一进一出是成对的，按调用次数计数即可。
- 上游连接使用桥生命周期的 `ctx`。

### 5.8 兼容矩阵

`stateless` 开关在 HTTP 一侧是干净的代际选择：

| 桥的模式 | 接纳的 HTTP 客户端 | stdio 上游 | 结果 |
| --- | --- | --- | --- |
| `stateless: false` | 只接旧协议客户端 | 旧协议 | 可用，包括上游发起的提问、采样、根目录请求。 |
| `stateless: false` | 只接旧协议客户端 | 新协议或双代 | 可用。上游返回“需要输入”的结果时，代理替旧客户端把它转成 `elicitation/create` 等请求，拿到答复后带着 `inputResponses` 重新转发（见 5.5）。例外：上游的日志通知到不了客户端（见 5.5 的 `logging/setLevel`）。 |
| `stateless: true` | 只接新协议客户端 | 新协议或双代 | 可用。例外：上游的日志通知到不了客户端（见 5.6）。 |
| `stateless: true` | 只接新协议客户端 | 旧协议 | 工具、提示、资源可用。上游要发起采样、提问或读根目录时会失败：上游发来的是 JSON-RPC 请求，而 SDK 的无状态服务端禁止向客户端发请求，也没有把它转成 MRTR 的途径。 |

不属于本模式的客户端在 HTTP 层就被拒绝（见 5.3）。上游是哪一代由 5.4 的顺序自动判断，双代上游在两种模式下都走新协议腿。

### 5.9 日志与关闭

- `slog` 文本格式，写进日志文件，非守护模式同时写 stderr，见新设计 5.2。
- Info 级别：桥启动（名称、监听地址、模式）；上游进程启动和退出（名称、pid、退出状态）；鉴权失败。
- Debug 级别（`--debug` 开启）：每个下游请求的方法和名称，在转发中间件里记录。不用 SDK 的 `OnRequestSummary` 回调，因为它只给方法和请求 ID，没有工具名。
- SDK 自己的记录（`server connecting`、`server session connected`、`session initialized`、`client log level set`、`server session disconnected`，以及 `resource updated notification sent` 等）在 Debug 级别：mt 交给 SDK（HTTP 处理器、代理 Server、上游客户端）的 logger 把 Warn 以下的记录降为 Debug，所以它们只在 `--debug` 下出现；Warn 及以上保持原级别。mt 自己的日志不经过这个 logger，级别不变。不用 SDK 的 `MCPGODEBUG=demotesessionlifecyclelog`，那不是给发布二进制用的开关。
- 永远不记录：token、工具参数、请求体。
- 配置文件对其它用户可读时输出一条 warn，不阻止启动。
- 收到 SIGINT 或 SIGTERM：停止接受新连接（带超时的 `Shutdown`），关闭所有下游会话和上游进程，然后退出。

## 6. 安全

- **命令只来自配置**。规范的安全最佳实践专门有一节讲这种代理架构：一旦客户端能影响要启动的命令，拿到 token 就等于能在主机上执行任意代码。任何 HTTP 请求的内容都不能影响子进程的命令、参数或环境变量。
- **token**：常量时间比较；不转发上游；不写日志；不出现在子进程的环境变量里。
- **Origin 校验**：规范要求 Streamable HTTP 服务端校验 `Origin`。Go 标准库的 `http.CrossOriginProtection` 可以满足：它拒绝浏览器发起的跨站非安全方法请求，对不带 `Origin` 和 `Sec-Fetch-Site` 的非浏览器客户端一律放行。SDK 自己的注释也是推荐这样包装。
- **Host 头校验**：保留 SDK 默认的 localhost 保护，用来防 DNS 重绑定。
- **请求体上限**：SDK 默认 4 MiB。
- **日志审计**：规范建议记录 stdio 的使用情况。上游进程的启动和退出都记日志；请求级摘要放在 Debug 级别。

## 7. 已知限制

这些是方案 A 的固有代价，不在本次范围内解决：

- 只有 SDK v1.9.1 建模的方法和字段能通过。上游结果里 SDK 不认识的字段会被丢弃。
- 上游 `tools/list` 里 SDK 判定无效的工具会被 SDK 客户端过滤掉（规范要求客户端这样做）。
- 新协议腿上，上游声明了 `ttlMs` 的列表结果会被 SDK 客户端按上游会话缓存。无状态模式下多个下游客户端共享这一份缓存。
- 下游发来的 `notifications/roots/list_changed` 不转发。
- 无状态桥遇到只支持旧协议的上游时，上游发起的采样、提问、根目录请求会失败。
- 有状态模式下，旧协议上游发起的这些请求走下游会话的独立 SSE 流。不打开这条流的客户端会在这样的调用上得到错误，而不是一直等着。
- 无状态桥的上游重启后，下游的监听流不会自动恢复。旧代理 Server 上的会话在上游退出时被关闭，监听流随之结束；SDK 客户端会在下次 `Subscribe` 时重新打开资源监听，但不会重开连接时建立的列表变更监听，所以客户端要重连才能再次收到列表变更通知。
- “最后一个订阅者离开后上游收到退订”只有代码阅读和成对调用的 SDK 语义支撑，没有端到端测试：测试夹具观察不到自己的订阅表。
- 有状态模式下旧会话的 `list_changed` 依赖哨兵变通。SDK 以后的版本如果改了内部行为，需要跟着调整，由测试守护。
- 空闲超时只看 POST，只挂着 GET 流的客户端 1 小时后会话会被回收。
- 对“不回应未知方法”的旧上游，每个桥的第一次连接最长要等 60 秒才换直接握手。这段时间里最早的请求可能在客户端一侧超时，之后恢复正常。
- 只支持静态 bearer token。需要 OAuth 的客户端连不上。
- mt 被 SIGKILL 时子进程可能残留。
- 上游的日志通知（`notifications/message`）只在“有状态桥 + 仅旧协议上游”时能到客户端（走会话的独立流，有测试）。有状态桥配双代上游时，旧协议客户端的 `logging/setLevel` 到不了新协议腿（见 5.5）；无状态桥上，这类通知不引用进度 token，只能丢弃（见 5.6）。
- 协议代际不匹配的客户端只在 HTTP 层得到 400，mt 不为这次拒绝记日志；日志里的 warn 只来自鉴权失败（见 5.3）。唯一的例外是只在请求体 `_meta` 里声明现代版本的请求，mt 看不到它，由 SDK 拒绝并记一条 warn。
- 空闲超时只在没有 POST 在途时才会触发（SDK 在 POST 进行期间暂停计时），所以有请求在途时不会遇到 5.7 说的排空问题。残留情形：上游在没有请求在途时主动发起提问、采样或根目录请求，而客户端一直不答复，此时 SDK 的空闲超时关闭会阻塞到那次调用返回；mt 没有公开接口能观察到 SDK 的关闭已经开始。
- 没有对每座桥的并发会话数或上游进程数的上限，token 是唯一的门槛：持有 token 的客户端可以用大量会话耗尽主机的资源（有状态模式每个会话一个进程）。
- 鉴权失败的 warn 不限速：没有 token 的攻击者可以让日志快速增长。
- 同机反向代理如果原样保留 `Host` 头，会被 SDK 的 loopback 保护回 403（设计第 6 节保留这项保护）。这样的代理必须改写 `Host`。

## 8. 留给实施者的决定

- 包结构。建议 `internal/config`（配置类型、解码、校验）、`internal/bridge`（桥、上游管理、中继、鉴权）。
- 哨兵特性的具体形态和名称。
- 进度 token 的生成方式，只要在同一上游连接内唯一即可。
- `ReadHeaderTimeout` 的具体取值。
- mt 的版本号来源。
- 日志字段的命名。
- 测试里模拟上游 server 的方式。建议用 `go test` 重新执行自身的辅助进程模式，在辅助进程里用 SDK 的 `StdioTransport` 起一个 server，通过环境变量或参数指定它模拟哪种行为（双代、仅旧协议、仅新协议、对未知方法不回应、崩溃、发进度和日志、发列表变更、发起提问）。

超时按第 5 节给出的值实现（连接 60 秒、空闲会话 1 小时）。它们先写成常量，不加配置项，但要以便于测试替换的形式提供（第 9 节有需要缩短超时的测试）。

## 9. 验收

以下行为必须有自动化测试覆盖，测试要驱动真实的子进程和真实的 HTTP 请求，不能只靠 mock：

配置：

- 第 5.1 节的示例原样解码后得到两个桥，`env` 的键保持大写。
- 未知字段、缺少必填字段、重复的 `name` 或 `listen`、`env` 项含零个或多个键、`mcps` 为空，都报错且信息指明位置。

鉴权：

- 缺少、格式错误、错误的 token 都得到 401 和 `WWW-Authenticate`；正确的 token 放行。
- 未鉴权的请求不会启动上游进程。

模式检查：

- 无状态桥上，旧协议客户端的 `initialize` 和不带现代版本头的请求得到 400 和 -32022 错误，并且被拒绝的请求不会启动上游进程。
- 有状态桥上，`server/discover` 得到 400 纯文本；双代客户端随后能通过 `initialize` 连上。带现代版本请求头的其它请求同样得到 mt 的 400 纯文本，不记日志、不启动上游、不建立链接。

中继（两种模式各测一遍）：

- `initialize`（或 `server/discover`）返回的 `capabilities`、`serverInfo`、`instructions` 是上游的值。
- 工具、提示、资源的列表、调用、读取结果与直接连接上游时一致。
- 上游的错误码和消息原样到达客户端。
- 下游请求的 `clientInfo` 和 `clientCapabilities` 到达上游。
- 下游取消请求后，上游收到取消。

通知与多轮请求：

- 上游的进度和日志通知到达对应请求的响应流。
- 上游的列表变更通知到达订阅了的客户端（新协议走监听流，旧协议走会话流）。
- 上游的“需要输入”结果：新协议客户端收到 `input_required` 并重试成功；旧协议客户端收到 `elicitation/create`。
- 旧协议上游发起的 `elicitation/create` 能到达旧协议客户端并拿到答复。

代际判断：

- 对“不回应未知方法”的上游：把超时缩短后，第一个请求在连接完成前断开，不影响连接完成和缓存写入；之后的新连接不再等探测超时。

生命周期：

- 有状态模式：每个会话一个上游进程；DELETE、空闲超时、上游崩溃都会回收进程；上游崩溃后客户端的下一个请求得到 404。
- 无状态模式：多个并发请求只启动一个上游进程；上游退出后下一个请求自动重启；最后一个订阅者离开后上游收到退订。

关闭：mt 收到 SIGTERM 后没有残留的子进程，有工具调用或提问在途时也一样，且 `Serve` 等到上游退出才返回；客户端 DELETE 时有调用在途也一样。

除了自动化测试，还要用真实的 `npx` 类 stdio server 和一个真实的 HTTP MCP 客户端做一次端到端联调，两种模式各一遍。联调已于 2026-12-25 完成，记录见第 11 节。

## 10. 设计者做的提议（供复核）

用户明确决定的之外的提议。

选方案时已列给用户、用户未表异议的：

1. 进程模型：有状态模式每个会话独占子进程，空闲 1 小时回收；无状态模式共用子进程，退出后自动重启。
2. 上游代际自动判断。
3. 配置用 yaml.v3 严格解码；`env` 按单项映射列表解析；子进程继承 mt 的环境变量再叠加。
4. 鉴权形式为 `Authorization: Bearer <token>`，常量时间比较，token 不转发、不记录。
5. 端点路径为 `/mcp`。

写设计文档时新增的：

6. 两种模式统一用“先探测 `server/discover`，超时再直接 `initialize`”的顺序，并在桥内记住结果。
7. 连接超时 60 秒，先写成常量。
8. `--debug` 开关，用于输出请求级摘要。
9. 配置文件权限过宽时输出警告。
10. 未指定 `--config` 时找 `$HOME/.mt.yaml`，找不到就报错退出。
11. 上游的 stderr 加前缀后转到 mt 的 stderr（2026-12-25 起改为记成日志行）。
12. 用标准库的 `http.CrossOriginProtection` 做 Origin 校验。

独立审阅后改的：

13. **无状态桥只接新协议客户端，旧协议客户端被明确拒绝；有状态桥只接旧协议客户端。** 这改了选方案时的说法：当时说无状态桥也会顺带应答旧协议客户端。改的原因见 5.3，那样做会留下永不释放的上游订阅，客户端还会拿到收不到任何更新的“成功”订阅。
14. 上游连接绑定在桥的 ctx 上，不跟随触发它的 HTTP 请求（见 5.4）。没有采用“桥启动时先探测一次”的做法。
15. 有状态桥对 `server/discover` 返回纯文本 400；代理 Server 的占位能力改为空值（见 5.3、5.5）。
16. 哨兵改为“加上再立刻移除”，特性集平时保持为空（见 5.6）。

写实施计划时修正的三处，前两处对外行为不变：

17. 旧协议客户端的多轮请求由代理自己处理，而不是依靠 SDK 的中间件（见 5.5）。SDK 的中间件装在代理的中间件内侧，转发不会经过它。
18. 请求级的 Debug 日志改在转发中间件里记录（见 5.9）。
19. 无状态模式开启 `PropagateRequestCancellation`（见 5.3）。这一处改变了行为：不开的话，无状态桥上客户端取消请求不会传到上游。
20. 实施中核实并修正的表述（见 5.7）：SDK 在代理的中间件之前就拒绝 `initialize` 之前的请求，应答是带 JSON-RPC 错误的 SSE 响应，会话随即关闭。对外行为没有变化。

## 11. 端到端联调记录（2026-12-25）

真实二进制、真实 stdio server、真实 HTTP 客户端，按实施计划任务 12 的步骤跑一遍。临时目录在仓库之外；配置里两个桥指向同一个 server，一个 `stateless: false`，一个 `stateless: true`，各用一个端口和一个本地随意生成的 token，`listen` 绑在 `127.0.0.1`。

**软件与版本。**

| 角色 | 软件 | 版本 |
| --- | --- | --- |
| mt | 本仓库 `go build` | f2f7b6c；修复 c556825 之后复核了鉴权日志 |
| 上游 | `npx -y @modelcontextprotocol/server-everything` | 2.5.0。双代：应答 `server/discover`（`supportedVersions` 为 `["2026-07-28"]`），也接受 `initialize`，所以 mt 的上游腿是新协议 |
| HTTP 客户端 | `npx @modelcontextprotocol/inspector --cli`，不依赖 Go SDK | 2.20.0 |
| HTTP 客户端 | curl 手造请求 | 8.24.0 |
| 运行环境 | node / npm | 26.15.0 / 12.2.3 |

**哪个客户端验证了哪个端口。**

| 端口 | Inspector CLI 2.20.0 | curl |
| --- | --- | --- |
| 有状态（`stateless: false`） | 默认（旧协议）和 `--protocol-era auto`：`tools/list` 列出 23 个工具，`tools/call` 的 `echo`、`get-tiny-image` 成功 | `initialize` 200 并拿到 `Mcp-Session-Id`，会话内 `tools/call`，DELETE 204 |
| 无状态（`stateless: true`） | 默认：被 400 -32022 拒绝；`--protocol-era modern` 和 `auto`：`tools/list`、`tools/call` 成功 | `server/discover`、`tools/call`（带 `MCP-Protocol-Version`、`Mcp-Method`、`Mcp-Name` 和 `_meta` 三元组）、`subscriptions/listen` 流 |

Inspector CLI 的 `--protocol-era` 默认是 `legacy`：不加这个参数，它发的是不带 `MCP-Protocol-Version` 的 `initialize`，无状态桥按 5.3 回 400 -32022。这是客户端的默认值，不是 mt 的缺陷；同一个 CLI 加 `--protocol-era modern` 就能连上。`auto` 模式先发 `server/discover`，有状态桥回纯文本 400 后它回退到 `initialize`，正是 5.3 依赖的形状，所以 `auto` 两种模式都能连。

**步骤与结果。**

1. 构建并准备：`go build` 进临时目录。第一次启动时配置里的 `- @modelcontextprotocol/server-everything@2.5.0` 被 YAML 拒绝（`found character that cannot start any token`），加引号后启动，两座桥各记一条 `bridge listening`。已写进 5.1。
2. 两种模式联调：两个端口都列出 23 个工具并成功调用（见上表）。mt 的 stderr 里有带 `[name] ` 前缀的上游日志（`Starting default (STDIO) server...`）和 `upstream process started pid=…`；`--debug` 下每个请求一行 `method=… name=…`，没有参数。
3. 鉴权与模式检查：去掉 `--header` 后两个端口上 Inspector 都以退出码 3（`auth_required`）结束，mt 各记一条 warn。curl 不带凭证得 401 加 `Bearer realm="mt"`，带错凭证得 401 加 `error="invalid_token"`。不带 `MCP-Protocol-Version` 的 `initialize` 打无状态端口得 400，响应体 `id: null`、`code: -32022`、`data.requested: "2025-03-26"`、消息含 `stateless`。这些被拒绝的请求都没有启动上游。
4. 进程回收：Inspector 每次运行自己结束会话，mt 日志里对应一条 `upstream process exited … reason=closed`。curl 开的有状态会话用日志里的 `Mcp-Session-Id` 发 DELETE（204），它的整棵进程树随之消失。经 `npx` 启动的上游有三层：`npm exec` → `sh -c` → `node`；mt 只关自己启动的那一层（关 stdin、SIGTERM），三层都随之退出，没有残留。SIGTERM 和 SIGINT 各试一次（有状态会话和无状态共享上游都开着）：mt 退出码 0，每座桥的上游都记了 `reason=closed`，事先记下的全部后代 pid 都已不在。

**联调中发现的与设计不一致之处。**

- 鉴权失败的 warn 没有桥名（只有 `component=bridge` 和客户端地址），与 5.3 不符：两个桥的 warn 分不清是哪个端口被探测。已修复（c556825）：`bearerAuth` 多一个桥名参数，补了单元测试。
- SDK 的会话日志以 Info 级别出现在 mt 的 stderr 里，5.9 的清单没有列，无状态模式下每个请求两三行。已写进 5.9；联调时没有降级，终审修复中已降为 Debug（见 5.9）。
- 上游的日志通知到不了客户端：双代上游经有状态桥时，旧协议客户端的 `logging/setLevel` 到不了新协议腿；无状态桥上日志通知不引用进度 token，只能丢弃。已写进 5.5、5.6、5.8 和第 7 节。
- 新协议的 `tools/call` 必须带 `Mcp-Name` 头，否则 SDK 回 400 -32020（`missing required Mcp-Name header`）。手造新协议客户端时要注意；Inspector 自己会带。

**其它观察。**

- 上游的 `get-env` 工具返回它的整个环境：两个 token 都不在其中，也没有任何名字带 `Authorization` 或 `Bearer` 的变量（第 6 节的承诺）。
- 进度通知在两种模式都到了请求自己的响应流，带着客户端原来的 token；`trigger-list-changed` 发出的 `notifications/tools/list_changed` 到了无状态端口上开着的 `subscriptions/listen` 流。
- Inspector CLI 的非交互模式不声明 elicitation 能力，`trigger-elicitation-request` 得到上游的 -32021 错误，原样到达客户端（退出码 5，`jsonRpcCode: -32021`）。
- Inspector 把无状态端口的 400 归为通用错误（退出码 1，`code: "error"`），因为失败发生在连接阶段而不是某个方法上；鉴权失败才是退出码 3。
- 端口被占时 mt 报 `bridge <name>: listen <addr>: … bind: address already in use` 并以退出码 1 结束（5.2 的行为，顺手撞到的）。
- npm 会把 `npx` 启动的完整命令行回显到 stderr（`npm notice run 'inspector' --cli … --header Authorization: Bearer …`），token 就在其中。这是 npm 的行为，不是 mt 的（mt 的日志里没有 token，已逐个文件核对），但在留有日志的终端或 CI 里按上面的命令行传 token 时要想到这一点。

### 第二次联调（2026-12-25）：一个只说旧协议的真实上游

用户给出一个实际在用的配置：`uvx minimax-coding-plan-mcp`（Python SDK 写的，上游版本 1.30.0，`env` 里带 API 密钥），`stateless: true`。它只说旧协议，所以 mt 的上游腿是旧协议，由代理替新协议客户端转换。联调时把它配成两座桥，一座 `stateless: true`，一座 `stateless: false`；监听地址改在 `127.0.0.1` 的空闲端口上，因为机器是共享的，而桥背后是用户的 API 额度。客户端仍是 Inspector CLI 2.20.0 和 curl，另用 Inspector 直连 stdio 作对照。

| 检查 | 结果 |
| --- | --- |
| 有状态桥，Inspector 默认（旧协议） | `tools/list` 与直连 stdio 的结果解析成 JSON 后完全相同；`tools/call` 的结果与直连一致 |
| 有状态桥，Inspector `--protocol-era auto` | 正常 |
| 无状态桥，Inspector `--protocol-era modern` | 修复前 `tools/list` 被判无效（`cacheScope`）。修复后 `tools/list`、三个列表方法和 `tools/call` 全部成功，`tools/list` 与直连的结果相同 |
| 客户端代际不匹配 | 旧协议客户端打无状态桥得 400 -32022，提示明确；只说新协议的客户端连有状态桥被拒 |
| 鉴权 | 没有 token 或 token 错误得 401，并且先于模式检查；被拒绝的请求不启动上游 |
| 密钥与 token | 上游进程（uv 包装进程和它下面的 python）的环境里有配置的两个变量，没有桥接 token；mt 的输出里两者都没有 |
| 生命周期 | 无状态桥全程共用一个上游，杀掉它之后下一个请求自动拉起新的，没有孤儿进程；有状态桥的两个并发会话各占一个上游，DELETE 其一返回 204 且不影响另一个，已结束的会话再请求得 404；SIGTERM 后整棵进程树退出，监听端口释放 |

**发现并修复的缺陷。** 无状态桥上，严格的新协议客户端（Inspector）连得上但 `tools/list` 失败：`Invalid result for tools/list … ["cacheScope"] … expected one of "public"|"private"`。mt 返回的结果里是 `"cacheScope": ""`。原因是 SDK 给 `server/discover`、四个列表和 `resources/read` 的结果类型都带了缓存字段，`cacheScope` 在线上必填、缺省为 `public`，但补缺省值的 `normalize` 只在 SDK 自己的处理器里被调用；mt 的转发中间件直接返回上游的结果，绕过了这一步。第一次联调没有暴露它，因为那时的上游走新协议腿，结果里本来就带着这个字段。已修复：转发结果在返回前补缺省值，上游给了就保留；新增测试对着手写的、不带缓存字段的上游（夹具的 `Silent` 行为，为此补齐了应答）检查五种结果的线上取值。

**工具的真实功能。** 联调的大部分时间里，这个密钥在 MiniMax 侧返回 `1008-insufficient balance`，直连 stdio 也是同样的结果，那一段只验证到经 mt 和直连的结果一致。最后用提交后的代码复核时，`web_search` 在两种模式下都返回了真实的搜索结果：无状态桥（Inspector 的新协议模式）两次、有状态桥（Inspector 的默认模式）一次，每次 10 条。`understand_image` 没有调用。

## 附：SDK v1.9.1 里的依据

设计依赖的 SDK 行为，路径相对模块根目录，行号对应 v1.9.1：

- `mcp/streamable.go:656-775`：有状态模式对每个不带会话 ID 的 POST 调 `getServer` 并新建会话；未初始化的会话在请求后关闭。
- `mcp/streamable.go:414-469`：无状态模式只接受 POST，每个请求调一次 `getServer`，用临时会话，应答完就关闭。
- `mcp/streamable.go:1667-1719`：有状态处理器拒绝 2026-07-28 及以后的请求，`server/discover` 例外。
- `mcp/streamable.go:2008-2070`：服务端按 `ctx` 里的请求 ID 决定通知写到哪条流；无状态连接上不能向客户端发请求。
- `mcp/shared.go:207-226`：标准方法都经过接收中间件；未知方法在此之前就被拒绝。
- `mcp/server.go:2393-2423`：`initialize` 的结果由 Server 配置生成，中间件可以在它之后改写。
- `mcp/server.go:989-1021`：`server/discover` 的默认实现，版本列表取自传输层，能力取自 Server 配置。
- `mcp/server.go:2330-2340`：新协议腿上 SDK 给结果补 `resultType` 和 `_meta` 里的 `serverInfo`（已存在时不覆盖）。
- `mcp/server.go:766-828`、`mcp/server.go:642-660`：特性集变化触发 `changeAndNotify`，它向旧会话发通知、向新协议监听流发通知；`AddResource` 每次都报告“有变化”，10 毫秒防抖。
- `mcp/server.go:682-730`：能力由配置的 `Capabilities` 加上特性集推断而来，配置里非空的字段优先。
- `mcp/server.go:1653-1703`：`Notify*ListChanged` 只发给监听流，旧会话收不到。
- `mcp/server.go:1244-1276`：`ResourceUpdated` 同时覆盖新旧订阅者。
- `mcp/server.go:1286-1346`、`mcp/server.go:1376-1446`：订阅开始和结束时调用 `SubscribeHandler`、`UnsubscribeHandler`。
- `mcp/server.go:1527-1544`：会话断开时只清 SDK 的登记表，不调 `UnsubscribeHandler`。
- `mcp/server.go:2446-2485`：`ServerSession.Close` 与 `Wait`。
- `mcp/mrtr.go:76-129`、`mcp/mrtr.go:138-220`：客户端和服务端的 MRTR 中间件；`MultiRoundTripOptions.Disabled` 的作用。
- `mcp/client.go:309-417`：`Connect` 先探测 `server/discover`，失败回退 `initialize`；`ClientSessionOptions.ProtocolVersion` 可以跳过探测。
- `mcp/client.go:541-567`：`_meta` 注入时已有的键优先。
- `mcp/client.go:1154-1179`：新协议腿上 `Discover` 和 `Ping` 的行为。
- `mcp/client.go:1211-1227`：`ListTools` 的缓存和无效工具过滤。
- `mcp/client.go:1396-1432`、`mcp/client.go:1477-1500`：`Subscribe` 在新协议腿上非阻塞且对同一 URI 幂等；`Unsubscribe` 取消该 URI 的上游监听。
- `mcp/client.go:87-208`：`ClientOptions` 的处理器与能力推断规则。
- `mcp/cmd.go:20-51`、`mcp/cmd.go:73-111`：`CommandTransport` 与关闭序列；关闭序列等待 `cmd.Wait`，所以 `WaitDelay` 能约束孙进程持有管道的情形（`os/exec` 的 `Wait` 在 `WaitDelay` 到期后关闭 mt 这一端的管道，包括 `StdoutPipe` 的读端，SDK 的读循环随之解除阻塞）。
- `internal/jsonrpc2/conn.go:534-537`、`conn.go:82-130`：`Connection.Close` 只置位并等待连接空闲；在途的处理函数计入空闲判定，而它们的 ctx 不会因 `Close` 被取消。
- `mcp/transport.go:296-345`：向上的调用只在收到响应、读循环停止或调用方 ctx 取消时退役；调用方 ctx 取消时 SDK 自己补发 `notifications/cancelled`。
- `mcp/streamable.go:646-649`：SDK 应答 DELETE 的方式是同步调用 `ServerSession.Close`，也就是排空在途处理函数；`mcp/streamable.go:91-125`：会话空闲计时在 POST 进行期间暂停。
- `mcp/server.go:2203-2330`：`ServerSession.handle` 在 `handleReceive`（中间件链）之前执行自己的方法门，不带现代 `_meta` 的 `server/discover` 在这里以 -32601 被拒绝，到不了中间件。
- `mcp/protocol.go:1256-1292`、`mcp/server.go:1178-1183`：`Cacheable` 的 `ttlMs` 和 `cacheScope` 没有 `omitempty`，总是上线；`cacheScope` 缺省为 `public`，由 `normalize` 填上，而它只经 `resolveCacheable` 在 SDK 自己的列表、`server/discover` 和 `resources/read` 处理器里被调用，从中间件返回的结果不经过。
