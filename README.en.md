# mt

English · [简体中文](README.md)

**Expose local stdio MCP servers over Streamable HTTP.**

Many MCP servers can only be used through stdio, on the machine they run on. mt gives each configured server an HTTP endpoint, so a client elsewhere — another container, a remote machine — reaches it by URL with a bearer token, while the server process itself is started on mt's machine exactly as configured.

## Features

- One YAML file for any number of MCP servers, each with its own listen address, token, upstream process and log prefix.
- Both generations of the MCP protocol; a `stateless` switch per bridge selects which one to serve (see [Choosing a mode](#choosing-a-mode)).
- Bearer token authentication, checked before the request body is read.
- As transparent to the client as possible: tools, prompts, resources, notifications, cancellation, multi-round requests and upstream-initiated requests are relayed as they are.
- The upstream processes are managed: one ends with its session, and a shared one is restarted after it exits.

## Requirements

- Go 1.27.5 or later, and GNU make, to build.
- Whatever the configured commands need, such as `npx` (Node.js) or `uvx` (uv).

## Build

From the repository root, `make` builds `bin/mt` and puts a copy of the example configuration beside it, as `bin/config.example.yaml`:

```bash
make
bin/mt --help
```

`make help` lists the other targets: `run`, `test`, `fmt`, `check` and `clean`. Every build refreshes that copy of the example, so keep a configuration of your own somewhere else, such as `~/.mt.yaml`.

## Quick start

1. Copy the example configuration and make it yours:

   ```bash
   cp config.example.yaml ~/.mt.yaml
   chmod 600 ~/.mt.yaml
   ```

   Replace both `token` values with long random strings (`openssl rand -hex 32` gives one), and change `cmd`, `args` and `env` to the server you want to expose.

2. Start mt:

   ```bash
   bin/mt                                   # reads ~/.mt.yaml
   bin/mt --config path/to/config.yaml      # or a file of your choice
   bin/mt --config bin/config.example.yaml  # such as the copy `make` put beside it
   bin/mt --debug                           # also log every request
   ```

3. Connect a client. With MCP Inspector against the stateless bridge of the example:

   ```bash
   npx @modelcontextprotocol/inspector --cli http://127.0.0.1:8081/mcp --transport http \
     --protocol-era modern --header "Authorization: Bearer <token>" --method tools/list
   ```

## Configuration

Without `--config`, mt reads `$HOME/.mt.yaml`. A missing file is an error (`config file not found`). The complete, commented example is [`config.example.yaml`](config.example.yaml).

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

| Field | Required | Meaning |
| --- | --- | --- |
| `name` | yes | The bridge's name, unique in the file. It tags the bridge's log lines and prefixes its upstream's stderr. |
| `listen` | yes | The `host:port` to listen on. No two bridges may share one. |
| `token` | yes | The bearer token clients must send. Not empty; no whitespace or control characters. |
| `stateless` | no | The mode switch, `false` by default. See the next section. |
| `cmd` | yes | The command that starts the upstream server. |
| `args` | no | The arguments passed to the command. |
| `env` | no | Environment variables, each entry a single `NAME: value` pair. The upstream process runs with mt's own environment plus these. |

Things worth knowing:

- The file is parsed strictly: a misspelled field name is an error, not something quietly ignored.
- YAML reserves some characters. A value that starts with `@`, as npm package names do, must be quoted.
- mt warns when the configuration file is readable by other users, since it holds tokens in plain text. `chmod 600` keeps it quiet.
- Nothing in an HTTP request can change the upstream's command, arguments or environment; those come from the configuration only.

## Choosing a mode

MCP has two generations of protocol. The older one (2025-11-25 and earlier) begins with an `initialize` handshake and works through a session afterwards. The newer one (2026-07-28) has no `initialize`; every request carries the protocol version it speaks. A bridge serves exactly one of them:

| | `stateless: false` (default) | `stateless: true` |
| --- | --- | --- |
| Serves clients that | start with `initialize` | send no `initialize` and declare version 2026-07-28 |
| Upstream processes | one per client session | one shared by every request, restarted if it exits |
| Sessions | closed after an hour without a POST, or by a `DELETE`; the upstream exits with them | none; each request stands alone |

Which generation the upstream speaks does not matter: both work in either mode. Tools, prompts and resources are available in every combination; the exceptions are listed under [Known limitations](#known-limitations).

Choosing wrong is easy to notice and to fix: a client of the other generation gets HTTP 400, and the response says which setting to use.

## Connecting a client

The endpoint is `http://<host>:<port>/mcp`, and every request carries `Authorization: Bearer <token>`. Any client that supports Streamable HTTP with a custom header can connect.

Claude Code, for a bridge in the default mode:

```bash
claude mcp add --transport http my-server http://127.0.0.1:8080/mcp \
  --header "Authorization: Bearer <token>"
```

MCP Inspector:

```bash
# List the tools of a stateful bridge
npx @modelcontextprotocol/inspector --cli http://127.0.0.1:8080/mcp --transport http \
  --header "Authorization: Bearer <token>" --method tools/list

# Call a tool
npx @modelcontextprotocol/inspector --cli --transport http --server-url http://127.0.0.1:8080/mcp \
  --header "Authorization: Bearer <token>" --method tools/call \
  --tool-name <tool> --tool-args-json '{}'
```

The Inspector speaks the older generation by default. For a stateless bridge add `--protocol-era modern`; `--protocol-era auto` connects to either. npm 12 echoes the command line of what it starts to stderr, token included, so mind that in terminals and CI logs that are kept.

curl, against a stateless bridge:

```bash
curl -s http://127.0.0.1:8081/mcp \
  -H "Authorization: Bearer <token>" \
  -H "Content-Type: application/json" \
  -H "Accept: application/json, text/event-stream" \
  -H "MCP-Protocol-Version: 2026-07-28" \
  -H "Mcp-Method: tools/list" \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientInfo":{"name":"curl","version":"0"},"io.modelcontextprotocol/clientCapabilities":{}}}}'
```

curl, against a stateful bridge:

```bash
BASE=http://127.0.0.1:8080/mcp
AUTH="Authorization: Bearer <token>"
JSON="Content-Type: application/json"
SSE="Accept: application/json, text/event-stream"

# 1. The handshake. The response headers carry Mcp-Session-Id.
curl -s -D - $BASE -H "$AUTH" -H "$JSON" -H "$SSE" \
  -d '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"curl","version":"0"}}}'

# 2. Every later request carries that session id.
SID=<the value of Mcp-Session-Id>
curl -s $BASE -H "$AUTH" -H "$JSON" -H "$SSE" -H "Mcp-Session-Id: $SID" \
  -d '{"jsonrpc":"2.0","method":"notifications/initialized"}'
curl -s $BASE -H "$AUTH" -H "$JSON" -H "$SSE" -H "Mcp-Session-Id: $SID" \
  -d '{"jsonrpc":"2.0","id":2,"method":"tools/list"}'

# 3. End the session; its upstream process exits with it.
curl -s -X DELETE $BASE -H "$AUTH" -H "Mcp-Session-Id: $SID"
```

## Security

- **Tokens.** A request with a missing or wrong token gets 401 and is answered before anything else happens; it never starts an upstream. Tokens are never logged and never passed to an upstream process.
- **Listen address.** The example binds to `127.0.0.1`. `0.0.0.0` opens the bridge to the network; then use a long random token and put TLS in front.
- **No TLS, no OAuth.** Terminate TLS at a reverse proxy when clients are not on the same host. While mt listens on a loopback address it accepts only requests whose `Host` header is a loopback name as well, which is the SDK's DNS-rebinding protection. A reverse proxy on the same machine must therefore set the `Host` it forwards to a loopback one, or its requests get 403.
- **No browser access.** Cross-site requests from a browser are rejected with 403; CORS is not supported.
- **No quotas.** There is no limit on sessions or upstream processes, so a client that holds a token can start as many as it likes.

## Logging and shutdown

- Logs are text on stderr. At Info: bridges starting, upstream processes starting and exiting (with the pid and the reason), and failed authentication. The upstream's own stderr follows, each line prefixed with `[name] `.
- `--debug` adds one line per request with its method and the name of the tool, prompt or resource. Arguments and tokens are never logged.
- Ctrl+C or SIGTERM closes every session and upstream process, then mt exits.

## Known limitations

- No support for the deprecated HTTP+SSE transport (2024-11-05), for hot-reloading the configuration, or for a health endpoint.
- Requests a legacy upstream sends on its own — elicitation, sampling, reading roots — work only on a stateful bridge. On a stateless bridge they fail.
- When the upstream also speaks the newer protocol generation, its log notifications do not reach the client. Progress and list-changed notifications do.
- If an upstream does not answer a method it does not know, the first connection of each bridge waits up to 60 seconds before falling back to a direct handshake.
- On a stateful bridge, the upstream's own requests travel on the session's standalone SSE stream, which the client has to keep open.

The complete list is section 7 of the [design document](docs/superpowers/specs/2026-12-24-mt-stdio-http-bridge-design.md), which is written in Chinese.

## Development

```bash
CGO_ENABLED=1 go test -race -count=1 ./...
```

The tests start real subprocesses and HTTP servers and take about a minute and a half. The race detector needs cgo, hence the variable.

| Directory | Holds |
| --- | --- |
| `cmd` | The command line. |
| `internal/config` | Loading and validating the YAML configuration. |
| `internal/bridge` | The bridges: HTTP handling, authentication, relaying, process lifecycle. |
| `internal/testutil` | The fixture upstream the tests run. |

The design document and the implementation plan are under `docs/superpowers/`.

## License

[MIT](LICENSE)
