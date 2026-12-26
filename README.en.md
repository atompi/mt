# mt

English · [简体中文](README.md)

**Expose local stdio MCP servers over Streamable HTTP.**

Many MCP servers can only be used through stdio, on the machine they run on. mt gives each configured server an HTTP endpoint, so a client elsewhere — another container, a remote machine — reaches it by URL with a bearer token, while the server process itself is started on mt's machine exactly as configured.

## Features

- One YAML file for any number of MCP servers, each with its own listen address, token, upstream process and tag in the log.
- Both generations of the MCP protocol: one bridge serves the clients that start with `initialize` and those that declare 2026-07-28 at the same time, with nothing to configure.
- Bearer token authentication, checked before the request body is read.
- As transparent to the client as possible: tools, prompts, resources, progress notifications and cancellation are relayed as they are.
- The upstream process is managed: one per bridge, shared by every client and restarted after it exits.
- Logs go to a file that rotates by itself, and `-d` runs mt in the background.

## Requirements

- Go 1.27.5 or later, and GNU make, to build.
- Whatever the configured commands need, such as `npx` (Node.js) or `uvx` (uv).

## Build

From the repository root, `make` builds `bin/mt` and puts a copy of the example configuration beside it, as `bin/config.example.yaml`:

```bash
make
bin/mt --help
```

`make help` lists the other targets: `run`, `test`, `fmt`, `check` and `clean`. Every build refreshes that copy of the example, so keep a configuration of your own somewhere else, such as `~/.mt.yaml`. mt writes its default log file, `logs/mt.log`, under the directory it is started from, so `make run` leaves a `logs/` directory in the repository; `.gitignore` already ignores it.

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
   bin/mt -d                                # in the background, see [Running in the background](#running-in-the-background)
   ```

3. Connect a client. With MCP Inspector against the first bridge of the example; all three of its `--protocol-era` settings connect to it:

   ```bash
   npx @modelcontextprotocol/inspector --cli http://127.0.0.1:8080/mcp --transport http \
     --header "Authorization: Bearer <token>" --method tools/list
   ```

## Configuration

Without `--config`, mt reads `$HOME/.mt.yaml`. A missing file is an error (`config file not found`). The complete, commented example is [`config.example.yaml`](config.example.yaml).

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

Logging and the background mode each take one section, and both can be left out:

| Field | Default | Meaning |
| --- | --- | --- |
| `log.file` | `logs/mt.log` | The log file. A relative path is relative to the working directory mt is started from. |
| `log.level` | `info` | One of `debug`, `info`, `warn`, `error`, case-insensitive. |
| `log.max_size` | `100` | The size in MB at which the file is rotated. Must be at least 1. |
| `log.max_backups` | `30` | How many rotated files to keep. `0` keeps them all. |

| Field | Default | Meaning |
| --- | --- | --- |
| `server.daemon` | `false` | Whether to run in the background. `-d` on the command line wins over it. |
| `server.pid_file` | A `.pid` file beside the log file | Read and written in daemon mode only. The name is the log file's name without its extension plus `.pid`: `logs/mt.log` goes with `logs/mt.pid`. |

The fields of each bridge:

| Field | Required | Meaning |
| --- | --- | --- |
| `name` | yes | The bridge's name, unique in the file. It tags the bridge's log lines and the lines logged from its upstream's stderr. |
| `listen` | yes | The `host:port` to listen on. No two bridges may share one. |
| `token` | yes | The bearer token clients must send. Not empty; no whitespace or control characters. |
| `cmd` | yes | The command that starts the upstream server. |
| `args` | no | The arguments passed to the command. |
| `env` | no | Environment variables, each entry a single `NAME: value` pair. The upstream process runs with mt's own environment plus these. |

Things worth knowing:

- The file is parsed strictly: a misspelled field name is an error, not something quietly ignored.
- An old configuration that still carries `stateless` fails at start, with an error that names the bridge and the field and says to delete the line: `mcps[0] (my-server): "stateless" is no longer a setting, every bridge serves both protocol generations without sessions; delete this line`.
- YAML reserves some characters. A value that starts with `@`, as npm package names do, must be quoted.
- mt warns when the configuration file is readable by other users, since it holds tokens in plain text. `chmod 600` keeps it quiet.
- Nothing in an HTTP request can change the upstream's command, arguments or environment; those come from the configuration only.

## How it works

MCP has two generations of protocol. The older one (2025-11-25 and earlier) begins with an `initialize` handshake and works through a session afterwards. The newer one (2026-07-28) has no `initialize`; every request carries the protocol version it speaks.

A bridge keeps no sessions. It has one upstream process, which every client shares, and so is the state inside that process, such as logins and conversation history. Clients of both generations connect to the same bridge, with nothing to configure; which generation the upstream speaks does not matter either, as mt finds that out itself, and tools, prompts and resources are available in every combination; the exceptions are listed under [Known limitations](#known-limitations).

- **Clients that start with `initialize`** shake hands as usual, they just get no session id: the response headers carry no `Mcp-Session-Id`, so later requests send none. Tools, prompts, resources and completion work; a call that carries a progress token gets its progress notifications in that call's response stream.
- **Clients that declare 2026-07-28** take the newer generation. A client that speaks both takes the newer one as well.

What a legacy client does not get, all of it a direct consequence of having no session:

- An upstream process of its own.
- A standalone event stream opened with GET: 405.
- `DELETE`: 405.
- `notifications/cancelled` has no effect. To cancel a call, disconnect from that request's response stream; the call on the upstream is cancelled with it.
- List-changed notifications outside a request: they reach only the `subscriptions/listen` streams a modern client keeps open.
- The upstream's elicitation and sampling.

A legacy client that sends `resources/subscribe` or `resources/unsubscribe` gets an error saying so, rather than a success whose updates never come.

Requests an upstream sends on its own — sampling, elicitation, reading roots — are available to no client; the upstream gets an error from mt. Elicitation that an upstream poses as an input-required result is for modern clients only, which retry by themselves; a legacy client gets an error saying so.

To keep clients apart, give each one a bridge of its own: a distinct port and token, pointing at the same upstream command, with an upstream process of its own.

## Connecting a client

The endpoint is `http://<host>:<port>/mcp`, and every request carries `Authorization: Bearer <token>`. Any client that supports Streamable HTTP with a custom header can connect.

Claude Code:

```bash
claude mcp add --transport http my-server http://127.0.0.1:8080/mcp \
  --header "Authorization: Bearer <token>"
```

MCP Inspector:

```bash
# List the tools
npx @modelcontextprotocol/inspector --cli http://127.0.0.1:8080/mcp --transport http \
  --header "Authorization: Bearer <token>" --method tools/list

# Call a tool
npx @modelcontextprotocol/inspector --cli --transport http --server-url http://127.0.0.1:8080/mcp \
  --header "Authorization: Bearer <token>" --method tools/call \
  --tool-name <tool> --tool-args-json '{}'
```

The Inspector's `--protocol-era` has three settings, `legacy`, `auto` and `modern`, and all three connect to the same bridge: `legacy` starts with `initialize`, `modern` declares 2026-07-28, and `auto` probes first and then picks. Given a URL directly, as above, it defaults to `legacy`. npm 12 echoes the command line of what it starts to stderr, token included, so mind that in terminals and CI logs that are kept.

curl, speaking the newer generation:

```bash
curl -s http://127.0.0.1:8080/mcp \
  -H "Authorization: Bearer <token>" \
  -H "Content-Type: application/json" \
  -H "Accept: application/json, text/event-stream" \
  -H "MCP-Protocol-Version: 2026-07-28" \
  -H "Mcp-Method: tools/list" \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientInfo":{"name":"curl","version":"0"},"io.modelcontextprotocol/clientCapabilities":{}}}}'
```

curl, speaking the older generation:

```bash
BASE=http://127.0.0.1:8080/mcp
AUTH="Authorization: Bearer <token>"
JSON="Content-Type: application/json"
SSE="Accept: application/json, text/event-stream"

# 1. The handshake. The response headers carry no Mcp-Session-Id: the bridge keeps no sessions.
curl -s -D - $BASE -H "$AUTH" -H "$JSON" -H "$SSE" \
  -d '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"curl","version":"0"}}}'

# 2. Later requests go out as usual, with no session id.
curl -s $BASE -H "$AUTH" -H "$JSON" -H "$SSE" \
  -d '{"jsonrpc":"2.0","method":"notifications/initialized"}'
curl -s $BASE -H "$AUTH" -H "$JSON" -H "$SSE" \
  -d '{"jsonrpc":"2.0","id":2,"method":"tools/list"}'
```

## Security

- **Tokens.** A request with a missing or wrong token gets 401 and is answered before anything else happens; it never starts an upstream. Tokens are never logged and never passed to an upstream process.
- **Listen address.** The example binds to `127.0.0.1`. `0.0.0.0` opens the bridge to the network; then use a long random token and put TLS in front.
- **No TLS, no OAuth.** Terminate TLS at a reverse proxy when clients are not on the same host. While mt listens on a loopback address it accepts only requests whose `Host` header is a loopback name as well, which is the SDK's DNS-rebinding protection. A reverse proxy on the same machine must therefore set the `Host` it forwards to a loopback one, or its requests get 403.
- **No browser access.** Cross-site requests from a browser are rejected with 403; CORS is not supported.
- **One shared upstream.** Every client of a bridge shares one token and one upstream process, so logins, conversation history and the like inside the upstream are visible to all of them. To keep clients apart, give each one a bridge of its own; see [How it works](#how-it-works).
- **No quotas.** There is no limit on concurrent requests, so a client that holds a token can send as many at a time as it likes, all of them answered by that one upstream process.
- **Log file.** A log file mt creates is mode 0600; other users cannot read it.
- **Stopping.** `--stop` sends SIGTERM only to the process the pid file names.

## Logging

- Logs are `slog` text. Outside daemon mode mt writes both the log file and stderr, and both get the same records; a daemon writes the file alone.
- The default file is `logs/mt.log`; a relative path is relative to the working directory mt is started from. A missing directory is created. A new file is mode 0600; an existing file keeps its contents and permissions.
- The level comes from `log.level`, `info` by default. `--debug` is the same as `log.level: debug` and wins over the configuration.
- At Info: bridges starting, upstream processes starting and exiting (with the pid and the reason), and failed authentication. Each non-empty line of the upstream's own stderr is logged as a WARN carrying the bridge's name.
- `--debug` adds one line per request with its method and the name of the tool, prompt or resource. Arguments and tokens are never logged.
- Once the file reaches `log.max_size` it is rotated: it is renamed to a file named after the moment of rotation in local time, such as `mt-2026-12-25T10-30-00.000.log`, in the same directory and not compressed, and only the latest `log.max_backups` rotated files are kept.
- A failed write is silent: `slog` drops the errors of writing, and in daemon mode there is nowhere else to report it. Once the trouble is over, the next write reopens the file and logging recovers on its own.
- One log file serves one mt process. Two processes writing the same file interfere with each other's rotation.

## Running in the background

- `bin/mt -d` runs mt in the background: it takes no terminal and survives the terminal going away. `server.daemon: true` does the same; when `-d` or `--daemon` is on the command line, the command line wins, and `--daemon=false` overrides a `true` in the configuration.
- On success the command returns at once and prints one line, `mt started in the background (pid N), logs: logs/mt.log`, with exit code 0. A configuration error, a log file that cannot be created or a port in use is reported on the terminal, exit code 1, leaving no process and no pid file behind. Pressing Ctrl+C while `mt -d` waits prints `Error: interrupted while mt was starting in the background; it keeps starting, so ask it with mt --status` and exits with code 1; the daemon is not affected and keeps starting.
- `bin/mt --status` prints `running (pid N)` with exit code 0 while mt runs, and `not running` with exit code 3 otherwise.
- `bin/mt --stop` sends SIGTERM to a running mt and prints `stopped (pid N)` once it is gone, exit code 0; when nothing runs it prints `mt is not running`, exit code 0. It waits at most 25 seconds; a timeout is an error with exit code 1. It never sends SIGKILL, which would leave the upstream processes behind. `--stop`, `--status` and `-d` cannot be combined.
- Both commands find the process through the pid file. It is created and removed in daemon mode only; `server.pid_file` decides where, by default beside the log file: `logs/mt.log` goes with `logs/mt.pid`. Once the pid file is gone, only `kill` can stop mt.
- Daemon mode is for Linux and macOS only; elsewhere `-d` fails with `daemon mode is only supported on Linux and macOS`. `--stop` and `--status` answer `mt is not running` and `not running` as usual where there is no pid file, and fail with the same error only where there is one. For a long-running installation prefer a service manager such as systemd; mt does not restart itself after a crash.
- In the foreground, Ctrl+C and SIGTERM behave as before: every upstream process is closed, then mt exits with code 0. The daemon ignores SIGHUP and runs the same shutdown on SIGTERM.

## Known limitations

- No support for the deprecated HTTP+SSE transport (2024-11-05), for hot-reloading the configuration, or for a health endpoint.
- Every client of a bridge shares one upstream process and its state; see [How it works](#how-it-works).
- A client that starts with `initialize` gets no upstream of its own, no standalone event stream, no `DELETE`, no `notifications/cancelled`, no list-changed notifications outside a request, and no elicitation or sampling from the upstream; see [How it works](#how-it-works).
- Requests an upstream sends on its own — sampling, elicitation, reading roots — are available to no client. Elicitation that an upstream poses as an input-required result is for modern clients only.
- While the shared upstream is connecting, every request on the bridge queues. If an upstream does not answer a method it does not know, the first connection of each bridge waits up to 60 seconds before falling back to a direct handshake.
- When the upstream also speaks the newer protocol generation, its log notifications do not reach the client. Progress notifications still reach the call that carries the progress token; list-changed notifications reach only the `subscriptions/listen` streams a modern client keeps open.
- Logs rotate by size only, not by day, and a rotated file is named after the moment of rotation.
- A failed log write is silent, and in daemon mode there is nowhere else to report it; logging recovers on its own once the trouble is over.
- A single log line longer than `log.max_size` does not make it into the file. Log lines are a few KB at most, so this does not happen in practice.
- One log file serves one mt process.
- A pid may be reused by another process. `--stop` goes by the pid file alone, so on a reuse it sends SIGTERM to that unrelated process. This takes a process that died unexpectedly, its pid file still there and the pid reused in between, all at once.
- Once the pid file is gone, only `kill` can stop mt.
- On a system that does not reap orphans, such as a container whose pid 1 is `sleep infinity`, a daemon that crashes stays as a zombie beside its pid file: `--status` reports it running and `mt -d` refuses to start until the pid file is removed by hand. A daemon that is stopped normally is not affected.
- There is no restart after a crash; use systemd for that.

The complete list for the bridges is spread over section 7 of two design documents, both written in Chinese: section 7 of the [design for the sessionless bridge](docs/superpowers/specs/2026-12-26-mt-stateless-for-both-generations-design.md) with the section 5.5 it refers to, plus the entries unrelated to sessions in section 7 of the [main design document](docs/superpowers/specs/2026-12-24-mt-stdio-http-bridge-design.md), whose session-related entries the former supersedes. The one for logging and the background mode is section 7 of the [design document for file logging and daemon mode](docs/superpowers/specs/2026-12-25-mt-logging-and-daemon-design.md).

## Development

```bash
CGO_ENABLED=1 go test -race -count=1 ./...
```

The tests start real subprocesses and HTTP servers and take about a minute, nearly all of it in `internal/bridge`. The race detector needs cgo, hence the variable.

| Directory | Holds |
| --- | --- |
| `cmd` | The command line. |
| `internal/config` | Loading and validating the YAML configuration. |
| `internal/bridge` | The bridges: HTTP handling, authentication, relaying, process lifecycle. |
| `internal/testutil` | The fixture upstream the tests run. |

The design document and the implementation plan are under `docs/superpowers/`.

## License

[MIT](LICENSE)
