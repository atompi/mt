# mt

[English](README.en.md) · 简体中文

**把本地的 stdio MCP 服务器暴露成 Streamable HTTP 的 MCP 端点。**

很多 MCP 服务器只能通过 stdio 在本机使用。mt 为每个配置的服务器提供一个 HTTP 端点，别处的客户端（另一个容器、另一台机器）用 URL 加 bearer token 就能访问，而服务器进程本身仍在 mt 所在的机器上按配置启动。

## 特性

- 一份 YAML 配置可以写任意多个 MCP 服务器，各自有独立的监听地址、token、上游进程和日志里的标记。
- 两代 MCP 协议都支持：同一座桥同时服务以 `initialize` 开头的客户端和声明 2026-07-28 的客户端，不用配置。
- bearer token 鉴权，在读取请求体之前完成。
- 对客户端尽量透明：工具、提示、资源、进度通知和取消都原样转发。
- 上游进程由 mt 管理：每座桥一个，所有客户端共用，退出后自动重启。
- 日志写进自动轮转的文件，也能用 `-d` 在后台运行。

## 环境要求

- Go 1.27.5 或更高，以及 GNU make，用于构建。
- 配置里的命令所依赖的运行时，例如 `npx`（Node.js）或 `uvx`（uv）。

## 构建

在仓库根目录下执行 `make`，生成 `bin/mt`，并把示例配置复制一份放在旁边，即 `bin/config.example.yaml`：

```bash
make
bin/mt --help
```

`make help` 列出其余目标：`run`、`test`、`fmt`、`check` 和 `clean`。每次构建都会重新复制这份示例，所以要留一份自己的配置，请放在别处，例如 `~/.mt.yaml`。mt 在哪个目录下运行，默认的 `logs/mt.log` 就生成在那个目录下，所以 `make run` 之后仓库里会多出一个 `logs/`；它已被 `.gitignore` 忽略。

## 快速开始

1. 复制示例配置，改成你自己的：

   ```bash
   cp config.example.yaml ~/.mt.yaml
   chmod 600 ~/.mt.yaml
   ```

   把两个 `token` 换成长随机字符串（`openssl rand -hex 32` 可以生成一个），再按要暴露的服务器修改 `cmd`、`args` 和 `env`。

2. 启动 mt：

   ```bash
   bin/mt                                   # 读取 ~/.mt.yaml
   bin/mt --config path/to/config.yaml      # 或指定别的文件
   bin/mt --config bin/config.example.yaml  # 比如 `make` 放在旁边的副本
   bin/mt --debug                           # 同时记录每个请求
   bin/mt -d                                # 在后台运行，见[后台运行](#后台运行)
   ```

3. 连接客户端。以 MCP Inspector 连示例里的第一座桥为例，Inspector 的三种 `--protocol-era` 设置都能连它：

   ```bash
   npx @modelcontextprotocol/inspector --cli http://127.0.0.1:8080/mcp --transport http \
     --header "Authorization: Bearer <token>" --method tools/list
   ```

## 配置

不带 `--config` 时，mt 读取 `$HOME/.mt.yaml`。文件不存在会报错（`config file not found`）。带注释的完整示例见 [`config.example.yaml`](config.example.yaml)。

```yaml
log:
  file: logs/mt.log
  level: info
  max_size: 100
  max_backups: 30
server:
  daemon: false
mcps:
- name: my-server
  listen: 127.0.0.1:8080
  token: a-long-random-string
  cmd: npx
  args:
  - -y
  - "@scope/package"
  env:
  - API_KEY: value
```

日志和后台运行各由一节配置，都可以省略：

| 字段 | 默认值 | 说明 |
| --- | --- | --- |
| `log.file` | `logs/mt.log` | 日志文件。相对路径相对于启动时的工作目录。 |
| `log.level` | `info` | `debug`、`info`、`warn`、`error` 之一，不区分大小写。 |
| `log.max_size` | `100` | 单个文件写到多大（MB）时轮转，必须不小于 1。 |
| `log.max_backups` | `30` | 最多保留多少个旧文件。`0` 表示不限制。 |

| 字段 | 默认值 | 说明 |
| --- | --- | --- |
| `server.daemon` | `false` | 是否在后台运行。命令行的 `-d` 优先于它。 |
| `server.pid_file` | 日志文件旁边的 `.pid` 文件 | 只在守护模式下读写。文件名取日志文件名去掉扩展名再加 `.pid`：`logs/mt.log` 对应 `logs/mt.pid`。 |

每座桥的字段：

| 字段 | 必填 | 说明 |
| --- | --- | --- |
| `name` | 是 | 桥的名字，在文件内唯一。它标记这座桥的日志，也标记它的上游 stderr 写进日志的那些行。 |
| `listen` | 是 | 监听的 `host:port`，桥与桥之间不能重复。 |
| `token` | 是 | 客户端必须携带的 bearer token。不能为空，不能含空白或控制字符。 |
| `cmd` | 是 | 启动上游服务器的命令。 |
| `args` | 否 | 传给命令的参数。 |
| `env` | 否 | 环境变量，每一项是一个 `NAME: value`。上游进程在 mt 自身环境的基础上加上这些变量运行。 |

几点值得知道的：

- 配置文件是严格解析的：字段名写错会报错，不会被悄悄忽略。
- 旧的配置里如果还写着 `stateless`，mt 启动时报错，点名那座桥和这个字段，并提示删掉这一行：`mcps[0] (my-server): "stateless" is no longer a setting, every bridge serves both protocol generations without sessions; delete this line`。
- YAML 保留了一些字符。以 `@` 开头的值（比如 npm 包名）必须加引号。
- 配置文件里是明文 token，所以别的用户也能读它时 mt 会告警。`chmod 600` 可以消除这条告警。
- HTTP 请求里的任何内容都改变不了上游的命令、参数和环境变量，这些只来自配置。

## 工作方式

MCP 有两代协议。旧的一代（2025-11-25 及更早）以 `initialize` 握手开始，之后在会话里工作。新的一代（2026-07-28）没有 `initialize`，每个请求自带它所说的协议版本。

桥不保留会话。每座桥只有一个上游进程，所有客户端共用它，上游进程里的状态（登录信息、对话记录之类）也是共用的。两代客户端连的是同一座桥，不用配置；上游说的是哪一代也不影响，mt 自己判断，工具、提示和资源在任何组合下都可用，例外见[已知限制](#已知限制)。

- **以 `initialize` 开头的客户端**照常握手，只是拿不到会话 id：应答头里没有 `Mcp-Session-Id`，之后的请求也就不用带。工具、提示、资源和补全可用；调用带了进度令牌时，进度通知在这次调用的响应流里送达。
- **声明 2026-07-28 的客户端**走新的一代。两代都能说的客户端会走新的一代。

旧客户端拿不到的东西，都是“没有会话”的直接后果：

- 各自的上游进程。
- 用 GET 打开的独立事件流：405。
- `DELETE`：405。
- `notifications/cancelled` 不生效。要取消一次调用，就断开那次请求的响应流，上游上的调用随之取消。
- 请求之外的列表变更通知：它们只送到新客户端开着的 `subscriptions/listen` 流。
- 上游的提问和采样。

旧客户端发 `resources/subscribe` 或 `resources/unsubscribe` 会得到一个说明情况的错误，而不是一个永远等不到更新的成功应答。

上游主动发起的采样、提问、读根目录，对任何客户端都不可用，上游从 mt 这里得到错误。上游用“需要输入”的结果提出的提问只有新客户端能用，由客户端自己重试；旧客户端得到一个说明情况的错误。

要让客户端彼此隔离，就给它们各配一座桥：不同的端口和 token，指向同一个上游命令，各有一个上游进程。

## 连接客户端

端点是 `http://<host>:<port>/mcp`，每个请求都带 `Authorization: Bearer <token>`。任何支持 Streamable HTTP 和自定义请求头的客户端都能连接。

Claude Code：

```bash
claude mcp add --transport http my-server http://127.0.0.1:8080/mcp \
  --header "Authorization: Bearer <token>"
```

MCP Inspector：

```bash
# 列出工具
npx @modelcontextprotocol/inspector --cli http://127.0.0.1:8080/mcp --transport http \
  --header "Authorization: Bearer <token>" --method tools/list

# 调用工具
npx @modelcontextprotocol/inspector --cli --transport http --server-url http://127.0.0.1:8080/mcp \
  --header "Authorization: Bearer <token>" --method tools/call \
  --tool-name <tool> --tool-args-json '{}'
```

Inspector 的 `--protocol-era` 有 `legacy`、`auto`、`modern` 三种设置，三种都能连同一座桥：`legacy` 以 `initialize` 开头，`modern` 声明 2026-07-28，`auto` 先探测再选。像上面这样直接给 URL 时它默认用 `legacy`。npm 12 会把它启动的命令行回显到 stderr，token 也在其中，在会保留日志的终端和 CI 里要留意这一点。

curl 以新的一代协议连接：

```bash
curl -s http://127.0.0.1:8080/mcp \
  -H "Authorization: Bearer <token>" \
  -H "Content-Type: application/json" \
  -H "Accept: application/json, text/event-stream" \
  -H "MCP-Protocol-Version: 2026-07-28" \
  -H "Mcp-Method: tools/list" \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientInfo":{"name":"curl","version":"0"},"io.modelcontextprotocol/clientCapabilities":{}}}}'
```

curl 以旧的一代协议连接：

```bash
BASE=http://127.0.0.1:8080/mcp
AUTH="Authorization: Bearer <token>"
JSON="Content-Type: application/json"
SSE="Accept: application/json, text/event-stream"

# 1. 握手。响应头里没有 Mcp-Session-Id，桥不保留会话。
curl -s -D - $BASE -H "$AUTH" -H "$JSON" -H "$SSE" \
  -d '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"curl","version":"0"}}}'

# 2. 之后的请求照常发，不用带会话 id。
curl -s $BASE -H "$AUTH" -H "$JSON" -H "$SSE" \
  -d '{"jsonrpc":"2.0","method":"notifications/initialized"}'
curl -s $BASE -H "$AUTH" -H "$JSON" -H "$SSE" \
  -d '{"jsonrpc":"2.0","id":2,"method":"tools/list"}'
```

## 安全

- **token。** 缺少或错误的 token 得到 401，这一步先于其它任何处理，这样的请求不会启动上游。token 从不写进日志，也从不传给上游进程。
- **监听地址。** 示例绑定在 `127.0.0.1`。`0.0.0.0` 会把桥开放给网络，这时要用长随机 token，并在前面加 TLS。
- **没有 TLS，也没有 OAuth。** 客户端不在同一台机器上时，用反向代理终止 TLS。mt 监听在回环地址上时，只接受 `Host` 头也是回环名字的请求，这是 SDK 的防 DNS 重绑定保护。因此同机上的反向代理必须把转发的 `Host` 设成回环名字，否则请求会得到 403。
- **不允许浏览器访问。** 来自浏览器的跨站请求被拒绝（403），不支持 CORS。
- **共用一个上游。** 一座桥上的所有客户端共用一个 token 和一个上游进程，上游里的登录信息、对话记录对它们都可见。要让它们彼此隔离，就各配一座桥，见[工作方式](#工作方式)。
- **没有配额。** 并发请求数没有上限，持有 token 的客户端想同时发多少都可以，它们都落在那一个上游进程上。
- **日志文件。** mt 新建的日志文件权限是 0600，别的用户读不到。
- **停止。** `--stop` 只对 pid 文件里记着的进程发 SIGTERM。

## 日志

- 日志是 `slog` 的文本格式。非守护模式同时写日志文件和 stderr，两处得到同一条记录；守护进程只写文件。
- 默认文件是 `logs/mt.log`，相对路径相对于启动时的工作目录。目录不存在就创建；新建的文件权限 0600，已有的文件内容和权限不动。
- 级别由 `log.level` 决定，默认 `info`。`--debug` 等同于 `log.level: debug`，优先于配置。
- Info 级别记录：桥启动、上游进程启动和退出（带 pid 和原因）、鉴权失败。上游自己的 stderr 每个非空行记成一条 WARN，带桥名。
- `--debug` 为每个请求多记一行，内容是请求的方法以及工具、提示或资源的名字。参数和 token 从不记录。
- 文件写到 `log.max_size` 就轮转：当前文件改名为 `mt-2026-12-25T10-30-00.000.log` 这样带轮转时刻（本地时间）的旧文件，放在同一目录，不压缩；只保留最新的 `log.max_backups` 个旧文件。
- 日志写失败是静默的：`slog` 丢弃写入时的错误，守护模式下没有别的地方可报。临时故障恢复后，之后的写入会重新打开文件，自行恢复。
- 一个日志文件只给一个 mt 进程用。两个进程写同一个文件时，轮转会互相干扰。

## 后台运行

- `bin/mt -d` 让 mt 在后台运行：不占终端，关掉终端也不受影响。`server.daemon: true` 效果相同；命令行上给了 `-d` 或 `--daemon` 就以命令行为准，`--daemon=false` 可以盖过配置里的 `true`。
- 启动成功时命令立即返回，打印一行 `mt started in the background (pid N), logs: logs/mt.log`，退出码 0。配置错误、日志文件创建失败、端口被占都直接报在终端上，退出码 1，不留进程和 pid 文件。`mt -d` 等待期间按 Ctrl+C，终端上出现 `Error: interrupted while mt was starting in the background; it keeps starting, so ask it with mt --status`，退出码 1；守护进程不受影响，会继续启动。
- `bin/mt --status`：在运行时打印 `running (pid N)`，退出码 0；否则打印 `not running`，退出码 3。
- `bin/mt --stop`：在运行时发 SIGTERM，等它退出后打印 `stopped (pid N)`，退出码 0；本来就没在运行时打印 `mt is not running`，退出码 0。最多等 25 秒，超时报错，退出码 1。从不发 SIGKILL，那会留下上游进程。`--stop`、`--status` 和 `-d` 不能同时给。
- 这两个命令靠 pid 文件找到进程。pid 文件只在守护模式下创建和删除，位置由 `server.pid_file` 决定，默认在日志文件旁边：`logs/mt.log` 对应 `logs/mt.pid`。pid 文件被删之后，只能用 `kill` 手动停止。
- 守护模式只支持 Linux 和 macOS，别的系统上 `-d` 报错 `daemon mode is only supported on Linux and macOS`。`--stop` 和 `--status` 在没有 pid 文件时照常回答没在运行，有 pid 文件时才报同样的错。长期运行建议交给 systemd 这类服务管理器，mt 自己不会在崩溃后重启。
- 前台运行时 Ctrl+C 和 SIGTERM 的行为不变：关闭所有上游进程，然后 mt 以退出码 0 退出。守护进程忽略 SIGHUP，收到 SIGTERM 时走同样的关闭流程。

## 已知限制

- 不支持已废弃的 HTTP+SSE 传输（2024-11-05），不支持配置热加载，也没有健康检查端点。
- 一座桥上的所有客户端共用一个上游进程和它的状态，见[工作方式](#工作方式)。
- 以 `initialize` 开头的客户端拿不到各自的上游、独立的事件流、`DELETE`、`notifications/cancelled`、请求之外的列表变更通知，以及上游的提问和采样，见[工作方式](#工作方式)。
- 上游主动发起的采样、提问、读根目录，对任何客户端都不可用。上游用“需要输入”的结果提出的提问，只有新的一代客户端能用。
- 共用上游连接期间，这座桥上的所有请求都在排队。上游对不认识的方法不应答时，每座桥的第一次连接最多要等 60 秒，才改用直接握手。
- 上游同时支持新的一代协议时，它发出的日志通知到不了客户端。进度通知照常到达带进度令牌的那次调用；列表变更通知只送到新客户端开着的 `subscriptions/listen` 流。
- 日志只按大小轮转，不按天，旧文件以轮转时刻命名。
- 日志写失败是静默的，守护模式下没有别的地方可报；临时故障恢复后会自行恢复。
- 单条日志超过 `log.max_size` 时写不进文件。日志行最多几 KB，实际碰不到。
- 一个日志文件只供一个 mt 进程使用。
- 进程号可能被别的进程复用。`--stop` 只凭 pid 文件判断，复用时会把 SIGTERM 发给那个不相干的进程。这只在“进程意外退出、pid 文件还在、进程号恰好被复用”时发生。
- pid 文件被删之后，只能用 `kill` 手动停止。
- 在没人回收孤儿进程的系统上（比如容器的 pid 1 是 `sleep infinity`），崩溃的守护进程会留下僵尸进程和 pid 文件：`--status` 报告在运行，`mt -d` 拒绝启动，要手动删掉 pid 文件。正常停止的守护进程不受影响。
- 没有崩溃后自动重启，需要的话用 systemd。

桥的完整列表分在两份设计文档的第 7 节：[无状态桥设计](docs/superpowers/specs/2026-12-26-mt-stateless-for-both-generations-design.md)第 7 节和它引用的 5.5 节，再加上[主设计](docs/superpowers/specs/2026-12-24-mt-stdio-http-bridge-design.md)第 7 节里与会话无关的条目，与会话有关的已被前者取代。日志与后台运行的见[文件日志与守护进程设计](docs/superpowers/specs/2026-12-25-mt-logging-and-daemon-design.md)第 7 节。

## 开发

```bash
CGO_ENABLED=1 go test -race -count=1 ./...
```

测试会启动真实的子进程和 HTTP 服务器，大约需要一分钟，几乎全部时间花在 `internal/bridge` 上。竞态检测需要 cgo，所以要带这个环境变量。

| 目录 | 内容 |
| --- | --- |
| `cmd` | 命令行。 |
| `internal/config` | YAML 配置的加载与校验。 |
| `internal/bridge` | 桥：HTTP 处理、鉴权、转发、进程生命周期。 |
| `internal/testutil` | 测试用的上游夹具。 |

设计文档和实施计划在 `docs/superpowers/` 下。

## 许可证

[MIT](LICENSE)
