# mt：只留无状态的一套，两代客户端都按无状态方式服务（设计）

日期：2026-12-26

关联：[stdio MCP → HTTP MCP 桥接服务（设计）](2026-12-24-mt-stdio-http-bridge-design.md)、[文件日志与守护进程（设计）](2026-12-25-mt-logging-and-daemon-design.md)。本文只写改动的部分，与主设计冲突的地方以本文为准。主设计里被本文取代的部分：5.1 的 `stateless` 字段；5.3 的模式检查；5.5 里为旧客户端把“需要输入”的结果转成请求的那一段；5.6 整节；5.7 里关于下游会话的部分；5.8 的兼容矩阵；第 7 节里与会话有关的限制。

## 1. 意图

桥不再有两种模式，也不再有会话。每座桥只有一个上游进程，所有客户端的请求，不论说的是哪一代协议，都由它服务。配置里的 `stateless` 随之失去意义，一并删除。

用户的原话：“那就只留无状态这一套，旧客户端也按无状态方式服务。”

走到这一步的经过：用户先想去掉 `stateless`、只服务新一代；然后改成两代都支持、桥按请求自动选择。两套并存的做法能把旧客户端的体验原样留住，但了解到新一代客户端只能共用上游，而共用上游的连接又会卡住旧会话的请求之后，用户选择统一成无状态这一套。

## 2. 目标、非目标、反目标

### 目标

1. 配置里不再有 `stateless`。
2. 两代客户端都能连上每一座桥。
3. 新客户端得到的东西与改动前的无状态桥一致。
4. 上游是哪一代不影响客户端能用什么。上游一侧的判断保持原样。
5. 代码只剩一套：有状态模式的会话、每个会话一个上游、上游到客户端的请求转发全部删除。

### 非目标

- 为旧客户端保留会话、各自的上游进程，或者上游发起的采样、提问、读根目录。
- 让不同的客户端各有各的上游。
- 为了判断请求而读请求体。

### 反目标

以下任何一条发生，即使功能“能用”也算失败：

- 客户端得到“成功”，后面却没有下文。例如订阅被接受，更新却永远不来。做不到的事要明确报错。
- 未鉴权的请求启动上游。
- 留下不再被执行的代码，或者一行不起作用的配置。

## 3. 约束

- go-sdk v1.9.1 的无状态处理器：只接 POST；不读也不设 `Mcp-Session-Id`；不能向客户端发请求；每个请求一个用完即关的临时会话。它自己就能应答旧式请求。
- 配置严格解析。
- 不改变鉴权、上游进程的启动与回收、日志、守护进程。
- 测试驱动真实的子进程和真实的 HTTP 请求。

## 4. 考虑过的方案

1. **只留无状态这一套。** 删掉有状态模式的全部代码，桥只剩一个上游、一套逻辑。代价是旧客户端也按无状态方式服务：没有会话，没有各自的上游，5.5 节列的东西拿不到。**选定。**
2. **两套并存，按请求分流。** 旧客户端的体验原样保留。但两套逻辑继续并存，代码不减；新客户端共用的上游在连接期间持有桥的锁，旧会话的请求要等它连完，要避免就得改上次终审加固过的并发代码。用户权衡之后放弃。

## 5. 设计

### 5.1 配置

`stateless` 字段删除。

配置是严格解析的，所以写着 `stateless:` 的旧配置会让 mt 启动失败。这是有意的：悄悄忽略会留下一行不起作用的配置。错误信息要做三件事：点名是哪座桥、点名是这个字段、告诉用户删掉这一行就行。例如：

```
mcps[0] (abc): "stateless" is no longer a setting, every bridge serves both protocol generations without sessions; delete this line
```

### 5.2 处理链

从外到内：token 鉴权 → `http.NewCrossOriginProtection().Handler(...)` → SDK 的无状态处理器。处理器只有这一个，选项是 `Stateless: true` 和 `PropagateRequestCancellation: true`，与改动前无状态桥的一样。最里面多一层 mt 自己的小中间件，见 5.3 的“取消”。

`getServer` 只有一种做法：返回共用链接的代理服务器，链接不存在或上游已退出时先连接。`checkMode` 和它的两条拒绝文案删除。

### 5.3 旧客户端怎样被服务

SDK 的无状态处理器已经做了大半：

- 请求不带新协议的 `_meta` 时，它被当作旧式请求。除了 `initialize`，处理器都为这个临时会话合成“已经初始化”的状态，所以 `tools/call` 这类请求不必先握手也能通过。
- `initialize` 照常交给中间件。
- 它不读也不设 `Mcp-Session-Id`。旧客户端拿不到会话 id，之后也就不带。规范允许服务端不给会话 id。

mt 这边：

- **`initialize`**：请求到达中间件时上游已经连上，`getServer` 保证了这一点。中间件让 SDK 自己的处理器应答。代理服务器本来就是按上游的初始化结果建的，所以应答里是上游的身份、能力和说明，协议版本按客户端请求的版本协商。共用链接上的 `initialize` 现在就是这个行为，不用改。
- **之后的请求**：由上游应答，走的是改动前有状态桥上“旧客户端配双代上游”的同一条路。
- **进度通知**：带进度令牌的调用，上游的进度通知在这次请求的响应流里送回。
- **取消**：客户端断开响应流，这次调用就在上游被取消。这件事 SDK 只对新一代的请求做：`PropagateRequestCancellation` 只作用于 2026-07-28 及以后的请求，旧式请求的处理器上下文与 HTTP 请求是隔开的，客户端走了它也不知道。所以 mt 自己补上，对新旧请求一视同仁：最里面那层中间件把 HTTP 请求的上下文放进请求里带下去，转发时上游调用的上下文从它派生，而不是从处理器的上下文。客户端一断开，上游调用就被取消。这样做是安全的，理由与 SDK 自己给出的相同：应答已经送不到了。旧客户端发出的 `notifications/cancelled` 仍然不生效，见 5.5。

客户端的身份和能力不再传给上游，这是共用链接原有的行为：上游看到的是 mt，新客户端的能力随每个请求的 `_meta` 到达。旧客户端在 `initialize` 里声明的能力到不了上游。

### 5.4 明确报错的三件事

1. **旧协议的订阅。** `resources/subscribe` 和 `resources/unsubscribe` 来自说旧协议的会话时，返回一个错误，说明这座桥不保留会话、订阅送不到客户端。不这样做的话，转给上游就是让上游订阅一个再也没有人听的资源，而客户端永远收不到更新。新协议的 `subscriptions/listen` 不受影响。判断依据是发请求的会话所用的协议版本。
2. **上游要求补充输入。** 上游的“需要输入”的结果到达，而客户端说的是旧协议时，返回一个错误，说明桥没有能向这个客户端提问的会话。新客户端照旧拿到结果本身，自己重试。
3. **上游主动发起的请求。** 采样、提问、读根目录，上游从 mt 这里得到错误。这是共用链接原有的行为，对所有客户端一样。

第 1、2 条返回给客户端的错误，以及上游过载时给旧客户端的那个错误（结果说“需要输入”，却没有任何可问的东西），都以 JSON-RPC 的 -32600（Invalid request）发出，与“上游未连接”的错误一致。它们是有意的答复，不是服务端故障：不带错误码的错误会被 SDK 发成 -32603（Internal error），客户端会把它记成服务器的毛病。（实施计划最初把它们写成不带错误码的错误，终审之后改定。）

### 5.5 旧客户端拿不到什么

都是“没有会话”的直接后果：

- 各自的上游进程。所有客户端共用一个，上游进程里的状态也是共用的。
- 用 GET 打开的独立事件流：405。列表变更通知只送到开着 `subscriptions/listen` 流的会话，旧客户端收不到。
- DELETE：405。
- `notifications/cancelled` 不生效。每个请求是一个独立的会话，这条通知找不到它要取消的那次调用。要取消，客户端得断开那次请求的响应流。
- 上游的日志通知，除非是在一次带进度令牌的调用期间发来的。

### 5.6 删除清单

- `internal/bridge/mode.go` 整个文件。里面的协议版本常量挪到别处。
- `config.Bridge` 的 `Stateless`。
- `Bridge` 上与会话有关的部分：会话链接表、`remember`、`forget`、`linkForSession`、`endCallsOnDelete`、`getServer` 里新建链接的分支、`Options.SessionTimeout` 及其默认值。
- `link` 上会话的一侧：`down`、`sid`、`adopt`、`abandon`、`awaitDownstream`、`reclaim`、`sessionID`、`initMu`，以及处处出现的 `shared` 标记和 `!l.shared` 分支。
- 只为会话链接服务的函数：`initialize` 里连接上游的分支、`clientIdentity`、`upstreamClientOptionsFor`、`mirrorInitialize`、`fulfilInputRequests`、`fulfilInputRequest`、`elicit`、`createMessage`、`relayRootsList`、`declaredRoots`、`notifyListChanged` 和三个哨兵处理函数、`route` 里退回会话的那一步、`downstream`、`errNoDownstream`、`errSessionEnded`。
- `bridge listening` 日志行里的 `stateless=`。
- 测试：专测有状态模式的测试、模式检查的测试、断言旧客户端被拒绝的测试。其余测试随辅助函数的改动调整。

保留不动的：共用链接，上游的连接与代际判断，各方法的转发，进度令牌的替换，通知在请求内的路由和“先送完通知再回响应”的那道闸，`subscriptions/listen` 与列表变更通知。取消的做法也保留，只是上游调用所用上下文的来源换成 5.3 说的那个。

### 5.7 关闭

桥关闭时只有共用链接要回收：结束它的调用，关掉上游，等它退出。`Serve` 和 `shutdown` 随之简化，`shutdownTimeout` 不变。

### 5.8 日志

`bridge listening` 去掉 `stateless=`。Info 级别记的仍是：桥启动、上游进程启动和退出、鉴权失败。

### 5.9 文档

- 两份 README：特性；配置的示例和字段表去掉 `stateless`；“选择模式”一节删掉，换成“工作方式”，说明桥不保留会话、所有客户端共用一个上游、两代协议都支持，以及 5.4 和 5.5；curl 的例子去掉会话 id 和 `DELETE` 那一步；“已知限制”按本文第 7 节重写；“安全”一节加上共用状态那一条。
- `config.example.yaml`：去掉两处 `stateless` 和解释模式的注释。
- 主设计：文首加一句指向本文，并列出被取代的小节。

## 6. 安全

- token 鉴权仍在最外层。未鉴权的请求到不了处理器，也启动不了上游。
- 本机 Host 头校验、请求体上限、跨站保护照旧。
- 一座桥上的所有客户端共用一个 token、一个上游进程。同一个上游里的状态，比如登录信息、对话记录，对所有客户端可见。要隔离，就给不同的客户端各配一座桥。

## 7. 已知限制

- 所有客户端共用一个上游和它的状态。
- 旧客户端拿不到的东西见 5.5。
- 上游发起的采样、提问、读根目录，对任何客户端都不可用。上游用“需要输入”的结果提出的提问，只对新客户端可用。
- 共用上游连接期间，这座桥上的所有请求都在排队。上游对不认识的方法不应答时，每座桥的第一次连接最多要等 60 秒。这是改动前无状态桥就有的行为。
- 上游同时支持新的一代协议时，它发出的日志通知到不了客户端。

## 8. 留给实施者的决定

- `link` 是否并入 `Bridge`，文件怎么分。
- 测试的组织。`startBridge` 的 `stateless` 参数去掉之后各测试怎么改。
- 5.4 里两处错误信息的措辞，以及旧配置错误信息的实现方式。
- 5.3 里 HTTP 请求的上下文怎样带到转发处。
- README 的具体措辞。

## 9. 验收

1. 旧客户端（不带版本头的 `initialize`）连上一座桥：`initialize` 的应答里是上游的身份和它请求的协议版本，没有会话 id；随后 `tools/list`、`tools/call` 可用。
2. 同时新客户端（先 `server/discover`）连上同一座桥：可用。此时上游进程只有 1 个。
3. 旧客户端的 `resources/subscribe` 得到一个说明订阅不可用的错误，上游没有被订阅。新客户端的 `subscriptions/listen` 照旧可用。
4. 上游返回“需要输入”的结果时，旧客户端得到一个说明情况的错误；新客户端照旧拿到结果本身。
5. GET 和 DELETE 得到 405，带着 `Mcp-Session-Id` 也一样。
6. 带进度令牌的调用，旧客户端在响应流里收到进度通知。
7. 旧客户端断开一次调用的响应流，上游观察到这次调用被取消。新客户端的这一条照旧。
8. 配置里写 `stateless:` 时启动失败，错误信息做到 5.1 的三件事。
9. `bridge listening` 这一行不再带 `stateless=`。
10. 关闭桥时上游退出，没有残留。上游退出之后，下一个请求重新启动它。
11. 未鉴权的请求到不了处理器，上游不被启动。
12. 用真实客户端联调：Inspector 的 `--protocol-era legacy`、`auto`、`modern` 连同一座桥，都列出工具并调用成功；curl 的 `initialize` 流程照旧。
13. 保留下来的原有测试全部通过。

## 10. 旧客户端接受不接受，已经探过路

写这份设计时，这曾是最大的不确定点：真实世界里的旧客户端是不是都接受“没有会话”的服务端。规范要求它们接受：会话 id 是服务端可选的，GET 得到 405 时不得重试，DELETE 得到 405 是正常情况。SDK 自带的客户端按此实现。

2026-12-26 探过一次路。在仓库外的一份临时副本里，只去掉“无状态桥拒绝旧客户端”这一条检查，其余代码不动；上游是真实的 `@modelcontextprotocol/server-everything`。

- SDK 自带的旧协议客户端连上无状态桥，列工具、调用都成功。双代上游和只说旧协议的上游各试了一次。
- Inspector 的 `--protocol-era legacy`、`auto`、`modern` 连同一座桥，都列出了工具；`legacy` 模式下调用 `echo` 成功。
- curl 走旧协议的握手：`initialize` 得到 200，应答里没有 `Mcp-Session-Id`，结果是上游的能力；之后不带会话 id 的 `tools/list` 成功；GET 和 DELETE 得到 405。
- 以上所有客户端一共只启动了 1 个上游进程。

所以实施不必先停下来探路。这里验证过的客户端是 SDK 自带的和 Inspector，别的没有试过。

## 11. 联调记录（2026-12-26）

真实二进制、真实 stdio 上游、真实 HTTP 客户端，按实施计划任务 6 的八个步骤跑一遍，看第 9 节第 12 条，以及第 5 条、第 8 条、第 9 条，和第 10 条的前半条，关闭时上游退出、没有残留。全部在仓库外一个 `mktemp -d` 建的临时目录里进行：二进制、两份配置、日志文件、pid 文件都在其中，Inspector 的目录文件和客户端配置文件也指到那里；跑完后目录已删除。端口是启动前查到空闲的 33556，`listen` 绑在 `127.0.0.1`，机器是共享的。token 是占位值 `e2e-secret`。只按进程号停本次启动的进程，守护进程用 `--stop` 停。

**软件与版本。**

| 角色 | 软件 | 版本 |
| --- | --- | --- |
| mt | 本仓库 `go build -o <临时目录>/mt .` | 7d6c9c8。工作树里带着本次尚未提交的文档改动，代码与该提交相同 |
| 上游 | `npx -y @modelcontextprotocol/server-everything` | 2.5.1（`initialize` 应答里 `serverInfo.version` 的值，名字是 `mcp-servers/everything`）。本机 npx 缓存里已有，这次没有下载 |
| HTTP 客户端 | `npx -y @modelcontextprotocol/inspector --cli` | 2.20.0 |
| HTTP 客户端 | curl 手造请求 | 8.24.0 |
| 运行环境 | Go | 1.27.5 |
| 运行环境 | node / npm | 26.15.0 / 12.2.3 |

**步骤与结果。** 八个步骤全部符合预期，联调中没有发现缺陷，代码没有改动。

1. 构建：`go build -o <临时目录>/mt .`。仓库里没有生成 `bin/`。
2. 配置：一座桥 `everything`，上游是 `npx -y @modelcontextprotocol/server-everything`（包名以 `@` 开头，加了引号），token `e2e-secret`，`log.file` 指到临时目录，pid 文件随之落在它旁边。另一份旧配置只多一行 `stateless: true`，留给第 8 步。
3. `mt -d`：约 13 毫秒返回，退出码 0，标准输出 `mt started in the background (pid 3502251), logs: <临时目录>/mt.log`。`mt --status`：`running (pid 3502251)`，退出码 0。`ss` 看到 33556 由该进程监听；它挂在 pid 1 下，自成一个进程会话（`setsid`），没有控制终端。日志文件和 pid 文件权限 0600。日志第一条是 `bridge listening`，不带 `stateless=`（第 9 节第 9 条）。
4. Inspector 连同一座桥。`--protocol-era legacy` 的 `tools/list` 列出 23 个工具，约 3.2 秒，含首次启动上游的时间；`legacy` 的 `tools/call`（`echo`，`--tool-arg message=hi`）返回 `Echo: hi`，退出码 0；`auto` 和 `modern` 的 `tools/list` 各列出 23 个工具，退出码都是 0。四次运行里 npm 都把带 token 的命令行回显到了自己的 stderr。
5. curl 走旧协议的握手。`initialize` 得到 200，`text/event-stream`；应答头只有 `Cache-Control`、`Connection`、`Content-Type`、`X-Accel-Buffering`、`Date`、`Transfer-Encoding`，没有 `Mcp-Session-Id`；应答里 `serverInfo` 是上游的（`mcp-servers/everything`，`Everything Reference Server`，2.5.1），`protocolVersion` 是客户端请求的 `2025-11-25`。不带会话 id 的 `notifications/initialized` 得到 202，`tools/list` 得到 200，列出 23 个工具。带 `Mcp-Session-Id` 的 GET 和 DELETE 都是 405 `Method Not Allowed`；不带也是 405。
6. 日志：此时共 5 行，`bridge listening` 1 条，`upstream stderr` 3 条（npm 的两行提示，上游自己的 `Starting default (STDIO) server...`），`upstream process started` 1 条，pid=3502753。以上所有客户端共用了一个上游进程。整个文件里搜不到 `e2e-secret`、`Bearer` 和 `hi`。`upstream process started` 记在上游连上的时候，所以上游启动期间写的 stderr 行排在它前面。
7. `mt --stop`：约 109 毫秒后打印 `stopped (pid 3502251)`，退出码 0。之后 `mt --status` 打印 `not running`，退出码 3；pid 文件不在了；守护进程 3502251、上游 3502753 和它的整棵树（`npm exec` → `sh -c` → `node`，3502852 和 3502853）都已不在，`pgrep` 找不到任何带该配置路径的进程，33556 已释放。日志最后一条是 `upstream process exited pid=3502753 reason=closed`，共 6 行。
8. 带 `stateless: true` 的旧配置：`mt --status --config <它>` 退出码 1，stderr 是 `Error: mcps[0] (everything): "stateless" is no longer a setting, every bridge serves both protocol generations without sessions; delete this line`，与 5.1 的文案一致，只是桥名换成本次的；没有创建日志文件和 pid 文件。`mt -d --config <它>` 同样以退出码 1 结束，不留进程。

**收尾检查。** `gofmt -l . && go vet ./... && CGO_ENABLED=1 go test -race -count=1 ./...`：`gofmt` 和 `go vet` 没有输出。测试第一次跑时 `TestBridge_IdleConnectionsTimeOutButStreamsDoNot` 失败（`the idle connection was closed after 199.179599ms, before the 200ms timeout`），整套以失败结束；它单独跑 `-count=3` 通过，再跑一遍整套也全部通过。这个测试从客户端一侧量服务端关闭空闲连接的时刻，机器负载高时量到的值会比超时略短；这次联调没有改任何 Go 代码，与它无关。整套大约 55 秒，几乎全部在 `internal/bridge` 上。

**观察（都不是缺陷，代码没有改）。**

- 直接给 `--server-url` 的 Inspector 运行不写目录文件和客户端配置文件，两个路径都指到临时目录后，那里没有出现它们。`~/.mcp-inspector/storage` 目录的修改时间在 Inspector 运行时变了，里面仍是空的。
- `upstream process started` 的 pid 是 mt 启动的那一层（`npm exec`），`node` 在它下面两层。`--stop` 之后三层都不在了。

**没有验证的。**

- 第 10 条的后半条：上游退出之后，下一个请求重新启动它。这一条没有用真实二进制跑，由 `TestBridge_RestartsUpstreamAfterItExits` 覆盖。
- `auto` 和 `modern` 只跑了 `tools/list`，工具调用只以 `legacy` 跑了 `echo`；也没有看 `auto` 最终协商的是哪一代。
- 第 9 节的其余各条（订阅的报错、“需要输入”的报错、进度通知、断开取消、未鉴权的请求不启动上游）由自动化测试覆盖，这次没有用真实客户端重跑。
- 只说旧协议的真实上游：第 10 节探路时用 SDK 客户端试过，这次没有用。

## 附：依据

路径相对模块根目录，行号对应 go-sdk v1.9.1。

- `mcp/streamable.go`：
  - 148-163：`Stateless` 的说明。不读也不设 `Mcp-Session-Id`，不能向客户端发请求，GET 和 DELETE 得到 405。
  - 417-480：`serveStateless` 只接 POST，每个请求一个临时会话。
  - 483-540：`ephemeralConnectOpts`。旧式请求的临时会话被合成“已经初始化”的状态，`initialize` 除外。
  - 227-235、458：`PropagateRequestCancellation` 的说明和它生效的条件。只对版本头是 2026-07-28 及以后的请求生效，旧式请求不受影响。
- `mcp/server.go:2203-2300`：`initialize`、`ping`、`notifications/initialized`、`resources/subscribe` 等方法在新协议下被拒，在旧协议下放行；初始化前的门只拦旧协议里 `initialize`、`ping` 以外的调用。
- `mcp/streamable_client.go:108-140`：SDK 的客户端把独立事件流的 405 和没有会话的服务端都当作正常情况。
