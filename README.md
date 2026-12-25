# mt

[English](README.en.md) · 简体中文

**把本地的 stdio MCP 服务器暴露成 Streamable HTTP 的 MCP 端点。**

很多 MCP 服务器只能通过 stdio 在本机使用。mt 为每个配置的服务器提供一个 HTTP 端点，别处的客户端（另一个容器、另一台机器）用 URL 加 bearer token 就能访问，而服务器进程本身仍在 mt 所在的机器上按配置启动。

## 特性

- 一份 YAML 配置可以写任意多个 MCP 服务器，各自有独立的监听地址、token、上游进程和日志前缀。
- 新旧两代 MCP 协议都支持，每座桥用 `stateless` 开关选择服务哪一代（见[选择模式](#选择模式)）。
- bearer token 鉴权，在读取请求体之前完成。
- 对客户端尽量透明：工具、提示、资源、通知、取消、多轮请求和上游发起的请求都原样转发。
- 上游进程由 mt 管理：随会话结束而退出，共享的上游退出后自动重启。

## 环境要求

- Go 1.27.5 或更高，以及 GNU make，用于构建。
- 配置里的命令所依赖的运行时，例如 `npx`（Node.js）或 `uvx`（uv）。

## 构建

在仓库根目录下执行 `make`，生成 `bin/mt`，并把示例配置复制一份放在旁边，即 `bin/config.example.yaml`：

```bash
make
bin/mt --help
```

`make help` 列出其余目标：`run`、`test`、`fmt`、`check` 和 `clean`。每次构建都会重新复制这份示例，所以要留一份自己的配置，请放在别处，例如 `~/.mt.yaml`。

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
   ```

3. 连接客户端。以 MCP Inspector 连示例里的无状态桥为例：

   ```bash
   npx @modelcontextprotocol/inspector --cli http://127.0.0.1:8081/mcp --transport http \
     --protocol-era modern --header "Authorization: Bearer <token>" --method tools/list
   ```

## 配置

不带 `--config` 时，mt 读取 `$HOME/.mt.yaml`。文件不存在会报错（`config file not found`）。带注释的完整示例见 [`config.example.yaml`](config.example.yaml)。

```yaml
mcps:
- name: my-server
  listen: 127.0.0.1:8080
  token: a-long-random-string
  stateless: false
  cmd: npx
  args:
  - -y
  - "@scope/package"
  env:
  - API_KEY: value
```

| 字段 | 必填 | 说明 |
| --- | --- | --- |
| `name` | 是 | 桥的名字，在文件内唯一。它标记这座桥的日志，也作为上游 stderr 的前缀。 |
| `listen` | 是 | 监听的 `host:port`，桥与桥之间不能重复。 |
| `token` | 是 | 客户端必须携带的 bearer token。不能为空，不能含空白或控制字符。 |
| `stateless` | 否 | 模式开关，默认 `false`。见下一节。 |
| `cmd` | 是 | 启动上游服务器的命令。 |
| `args` | 否 | 传给命令的参数。 |
| `env` | 否 | 环境变量，每一项是一个 `NAME: value`。上游进程在 mt 自身环境的基础上加上这些变量运行。 |

几点值得知道的：

- 配置文件是严格解析的：字段名写错会报错，不会被悄悄忽略。
- YAML 保留了一些字符。以 `@` 开头的值（比如 npm 包名）必须加引号。
- 配置文件里是明文 token，所以别的用户也能读它时 mt 会告警。`chmod 600` 可以消除这条告警。
- HTTP 请求里的任何内容都改变不了上游的命令、参数和环境变量，这些只来自配置。

## 选择模式

MCP 有两代协议。旧的一代（2025-11-25 及更早）以 `initialize` 握手开始，之后在会话里工作。新的一代（2026-07-28）没有 `initialize`，每个请求自带它所说的协议版本。一座桥只服务其中一代：

| | `stateless: false`（默认） | `stateless: true` |
| --- | --- | --- |
| 服务的客户端 | 以 `initialize` 开始 | 不发 `initialize`，声明版本 2026-07-28 |
| 上游进程 | 每个客户端会话一个 | 所有请求共用一个，退出后重启 |
| 会话 | 1 小时内没有新的 POST 就关闭，也可以用 `DELETE` 结束；上游随之退出 | 没有会话，每个请求独立 |

上游说的是哪一代不影响这个选择，两代上游在两种模式下都能用。工具、提示和资源在任何组合下都可用，例外见[已知限制](#已知限制)。

选错了容易发现，也容易改：代际不匹配的客户端会得到 HTTP 400，响应里写明该用哪种设置。

## 连接客户端

端点是 `http://<host>:<port>/mcp`，每个请求都带 `Authorization: Bearer <token>`。任何支持 Streamable HTTP 和自定义请求头的客户端都能连接。

Claude Code，连接默认模式的桥：

```bash
claude mcp add --transport http my-server http://127.0.0.1:8080/mcp \
  --header "Authorization: Bearer <token>"
```

MCP Inspector：

```bash
# 列出有状态桥的工具
npx @modelcontextprotocol/inspector --cli http://127.0.0.1:8080/mcp --transport http \
  --header "Authorization: Bearer <token>" --method tools/list

# 调用工具
npx @modelcontextprotocol/inspector --cli --transport http --server-url http://127.0.0.1:8080/mcp \
  --header "Authorization: Bearer <token>" --method tools/call \
  --tool-name <tool> --tool-args-json '{}'
```

Inspector 默认说旧的一代。连无状态桥要加 `--protocol-era modern`；`--protocol-era auto` 则两种都能连。npm 12 会把它启动的命令行回显到 stderr，token 也在其中，在会保留日志的终端和 CI 里要留意这一点。

curl 连无状态桥：

```bash
curl -s http://127.0.0.1:8081/mcp \
  -H "Authorization: Bearer <token>" \
  -H "Content-Type: application/json" \
  -H "Accept: application/json, text/event-stream" \
  -H "MCP-Protocol-Version: 2026-07-28" \
  -H "Mcp-Method: tools/list" \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientInfo":{"name":"curl","version":"0"},"io.modelcontextprotocol/clientCapabilities":{}}}}'
```

curl 连有状态桥：

```bash
BASE=http://127.0.0.1:8080/mcp
AUTH="Authorization: Bearer <token>"
JSON="Content-Type: application/json"
SSE="Accept: application/json, text/event-stream"

# 1. 握手。响应头里带回 Mcp-Session-Id。
curl -s -D - $BASE -H "$AUTH" -H "$JSON" -H "$SSE" \
  -d '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"curl","version":"0"}}}'

# 2. 之后的每个请求都带这个会话 id。
SID=<Mcp-Session-Id 的值>
curl -s $BASE -H "$AUTH" -H "$JSON" -H "$SSE" -H "Mcp-Session-Id: $SID" \
  -d '{"jsonrpc":"2.0","method":"notifications/initialized"}'
curl -s $BASE -H "$AUTH" -H "$JSON" -H "$SSE" -H "Mcp-Session-Id: $SID" \
  -d '{"jsonrpc":"2.0","id":2,"method":"tools/list"}'

# 3. 结束会话，它的上游进程随之退出。
curl -s -X DELETE $BASE -H "$AUTH" -H "Mcp-Session-Id: $SID"
```

## 安全

- **token。** 缺少或错误的 token 得到 401，这一步先于其它任何处理，这样的请求不会启动上游。token 从不写进日志，也从不传给上游进程。
- **监听地址。** 示例绑定在 `127.0.0.1`。`0.0.0.0` 会把桥开放给网络，这时要用长随机 token，并在前面加 TLS。
- **没有 TLS，也没有 OAuth。** 客户端不在同一台机器上时，用反向代理终止 TLS。mt 监听在回环地址上时，只接受 `Host` 头也是回环名字的请求，这是 SDK 的防 DNS 重绑定保护。因此同机上的反向代理必须把转发的 `Host` 设成回环名字，否则请求会得到 403。
- **不允许浏览器访问。** 来自浏览器的跨站请求被拒绝（403），不支持 CORS。
- **没有配额。** 会话数和上游进程数都没有上限，持有 token 的客户端想启动多少都可以。

## 日志与停止

- 日志是文本格式，输出到 stderr。Info 级别记录：桥启动、上游进程启动和退出（带 pid 和原因）、鉴权失败。上游自己的 stderr 也输出到这里，每行加 `[name] ` 前缀。
- `--debug` 为每个请求多记一行，内容是请求的方法以及工具、提示或资源的名字。参数和 token 从不记录。
- Ctrl+C 或 SIGTERM 会关闭所有会话和上游进程，然后 mt 退出。

## 已知限制

- 不支持已废弃的 HTTP+SSE 传输（2024-11-05），不支持配置热加载，也没有健康检查端点。
- 旧协议上游主动发起的请求（提问、采样、读取根目录）只在有状态桥上可用，在无状态桥上会失败。
- 上游同时支持新的一代协议时，它发出的日志通知到不了客户端。进度通知和列表变更通知不受影响。
- 上游对不认识的方法不应答时，每座桥的第一次连接最多要等 60 秒，才改用直接握手。
- 在有状态桥上，上游主动发起的请求走会话的独立 SSE 流，客户端需要保持这条流打开。

完整列表见[设计文档](docs/superpowers/specs/2026-12-24-mt-stdio-http-bridge-design.md)第 7 节。

## 开发

```bash
CGO_ENABLED=1 go test -race -count=1 ./...
```

测试会启动真实的子进程和 HTTP 服务器，大约需要一分半钟。竞态检测需要 cgo，所以要带这个环境变量。

| 目录 | 内容 |
| --- | --- |
| `cmd` | 命令行。 |
| `internal/config` | YAML 配置的加载与校验。 |
| `internal/bridge` | 桥：HTTP 处理、鉴权、转发、进程生命周期。 |
| `internal/testutil` | 测试用的上游夹具。 |

设计文档和实施计划在 `docs/superpowers/` 下。

## 许可证

[MIT](LICENSE)
