# mt：文件日志与守护进程 实施计划

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** mt 把日志写进自动轮转的文件，并能在后台运行、停止和查询。

**Architecture:** 日志仍走 `log/slog`，由一个小 handler 把每条记录分发给轮转文件（lumberjack）和可选的 stderr。守护进程由前台进程用同一份可执行文件另起一个子进程（新会话），子进程经一条管道向父进程汇报启动结果；停止和查询都通过 pid 文件。

**Tech Stack:** Go 1.27.5、`log/slog`、`gopkg.in/natefinch/lumberjack.v2` v2.2.1。

**Spec:** docs/superpowers/specs/2026-12-25-mt-logging-and-daemon-design.md

## Global Constraints

以下每一条都适用于所有任务。

- 新增依赖只能是 `gopkg.in/natefinch/lumberjack.v2` v2.2.1。
- 配置严格解析。新增两节，默认值在读取之后填上：
  - `log.file` 默认 `logs/mt.log`，相对路径相对于工作目录。`log.level` 是 `debug`、`info`、`warn`、`error` 之一，不区分大小写，存成小写，默认 `info`。`log.max_size` 默认 `100`，不小于 1。`log.max_backups` 默认 `30`，不小于 0，`0` 表示不限制。
  - `server.daemon` 默认 `false`。`server.pid_file` 默认与日志文件同目录，文件名是日志文件名去掉扩展名再加 `.pid`。
  - `log.file`、`server.pid_file` 可以不填，不能是空白字符串。
- 日志去向：非守护模式写文件和 stderr，守护模式只写文件。两个目的地得到同一条记录，级别相同，互不影响。
- 启动顺序：命令行 → 配置 → 日志文件 → 配置文件权限告警 → 运行。日志文件的父目录不存在就创建（0755），文件以追加方式打开或创建（0600），已存在的文件内容和权限不动。失败时在 stderr 报 `Error: log file <路径>: <原因>`，退出码 1，不启动任何桥。`--stop`、`--status` 不碰日志文件。
- `--debug` 等同 `log.level: debug`，优先于配置。
- 轮转只用 lumberjack 的 `MaxSize` 和 `MaxBackups`，时间用本地时间。不压缩，不按天清理。
- 上游进程的 stderr：每个非空的完整行记一条 WARN，属性依次是 `component=bridge`、`bridge=<name>`、`text=<这一行>`。进程退出时残留的非空白半行也记一条。`bridge.Options` 不再有 `Stderr`。
- `-d/--daemon` 优先于 `server.daemon`：命令行上给了就以命令行为准。`--stop`、`--status`、`-d` 互斥。
- 守护模式：
  - 父进程先核对 pid 文件。其中的进程还活着就拒绝启动；已经不在就把 pid 文件当过期的删掉。
  - 子进程由同一份可执行文件启动：带绝对路径的 `--config` 和 `--debug`（如有），不带 `-d`；环境变量原样继承，外加内部标记 `MT_DAEMON_CHILD`；新会话，标准输入输出都接到 `/dev/null`。
  - 子进程经 fd 3 的管道汇报一行，`ok <pid>` 或 `error <消息>`，汇报后关闭管道。
  - pid 文件以独占方式创建（0600，内容是进程号）。退出时仅当其中仍是自己的进程号才删除。
  - 不切换工作目录，忽略 SIGHUP，只支持 Linux 和 macOS。
- 终端上的消息：

  | 场合 | 输出 | 退出码 |
  | --- | --- | --- |
  | `mt -d` 成功 | 标准输出：`mt started in the background (pid <N>), logs: <日志文件>` | 0 |
  | 已在运行 | stderr：`mt is already running (pid <N>)` | 1 |
  | 子进程启动失败 | stderr：子进程报来的那条消息 | 1 |
  | 子进程没汇报就退出 | stderr：`mt exited before it was ready; see <日志文件>` | 1 |
  | 控制参数冲突 | stderr：`--stop, --status and --daemon cannot be combined` | 1 |
  | 不支持的系统上用守护模式 | stderr：`daemon mode is only supported on Linux and macOS` | 1 |
  | 配置、日志文件、运行中的错误 | stderr 上的 `Error: <错误>` | 1 |
  | `--status` | 标准输出：`running (pid <N>)` 或 `not running` | 0 或 3 |
  | `--stop` | 标准输出：`stopped (pid <N>)` 或 `mt is not running` | 0 |
  | `--stop` 超时 | stderr：`mt did not stop within 25s (pid <N>)` | 1 |

  stderr 上的错误一律以 `Error: ` 开头。Spec 只规定了消息本身；前缀沿用 cobra 现在的输出，是这份计划定的。
- `--stop`：在运行时发 SIGTERM，每 100 毫秒查一次，最多等 25 秒。超时报错，从不发 SIGKILL。
- 退出码：前台运行到收到 SIGTERM 或 SIGINT 为 0。配置错误、日志文件创建失败、绑定端口失败、`mt -d` 失败或已在运行、`--stop` 超时都是 1。其余成功都是 0。
- 不改变转发、鉴权、上游进程管理的既有行为。token 和工具参数不进日志。
- 测试驱动真实的子进程和真实的 HTTP 请求。测试里凡运行 `run` 的地方，都要在配置里把 `log.file` 指到临时目录，或先把工作目录换到临时目录，不得往仓库里写。
- 这台机器上竞态检测需要 cgo：`CGO_ENABLED=1 go test -race -count=1 ./...`。

## Review Focus

1. 日志文件建不出来（父路径是普通文件、路径本身是目录）：必须在启动任何桥之前以退出码 1 结束。任务 3 的 `TestOpenLogFile`、`TestRun_LogFileThatCannotBeCreatedStopsBeforeServing`。
2. 写文件那一路在运行中失败：stderr 那一路照常，记录不丢。任务 3 的 `TestMultiHandler_OneFailingDestinationKeepsTheOther`。
3. 守护子进程启动失败（端口被占）：错误出现在终端里，不留 pid 文件。任务 4 的 `TestDaemon_ReportsAFailedStartInTheTerminal`。
4. 上游的 stderr 被拆在多次写入里、带空行、结尾没有换行：不丢行，不串行。任务 2 的 `TestLineSplitterDropsBlankLinesAndFlushesTheRest`。
5. `--stop` 遇到不肯退的进程：到时限报错，进程还在，不发 SIGKILL。任务 5 的 `TestControl_StopTimesOutWithoutKilling`。

---

### Task 1: 配置增加 `log` 和 `server` 两节

**Files:**
- Modify: `internal/config/config.go`
- Test: `internal/config/config_test.go`

**Interfaces:**
- Produces:
  - 常量 `DefaultLogFile = "logs/mt.log"`、`DefaultLogLevel = "info"`、`DefaultLogMaxSize = 100`、`DefaultLogMaxBackups = 30`。
  - `type Log struct { File, Level string; MaxSize, MaxBackups int }`。
  - `type Server struct { Daemon bool; PidFile string }`。
  - `Root` 增加 `Log Log`（yaml 名 `log`）和 `Server Server`（yaml 名 `server`）。
  - `func (r Root) PidFilePath() string`：`Server.PidFile`；为空时取日志文件所在目录，加上日志文件名去掉扩展名再加 `.pid`。

- [ ] **Step 1: 写失败的测试**

`internal/config/config_test.go` 追加三个测试：

```go
func TestLoad_LogAndServerDefaults(t *testing.T) {
	got, err := Load(writeFile(t, oneValid, 0o600))
	if err != nil {
		t.Fatal(err)
	}
	want := Log{File: DefaultLogFile, Level: DefaultLogLevel, MaxSize: DefaultLogMaxSize, MaxBackups: DefaultLogMaxBackups}
	if got.Log != want || got.Server != (Server{}) {
		t.Errorf("log = %+v, server = %+v; want %+v and the zero server", got.Log, got.Server, want)
	}
	if got.PidFilePath() != "logs/mt.pid" {
		t.Errorf("pid file = %q, want logs/mt.pid", got.PidFilePath())
	}
}

func TestLoad_LogAndServerValues(t *testing.T) {
	doc := "log:\n  file: /var/log/mt/mt.log\n  level: WARN\n  max_size: 5\n  max_backups: 0\nserver:\n  daemon: true\n  pid_file: /run/mt.pid\n" + oneValid
	got, err := Load(writeFile(t, doc, 0o600))
	if err != nil {
		t.Fatal(err)
	}
	want := Log{File: "/var/log/mt/mt.log", Level: "warn", MaxSize: 5, MaxBackups: 0}
	if got.Log != want {
		t.Errorf("log = %+v, want %+v", got.Log, want)
	}
	if !got.Server.Daemon || got.Server.PidFile != "/run/mt.pid" || got.PidFilePath() != "/run/mt.pid" {
		t.Errorf("server = %+v, pid file = %q", got.Server, got.PidFilePath())
	}
}

func TestPidFilePath_FollowsTheLogFile(t *testing.T) {
	for _, tt := range []struct {
		root Root
		want string
	}{
		{Root{Log: Log{File: "logs/mt.log"}}, "logs/mt.pid"},
		{Root{Log: Log{File: "/var/log/mt/server.log"}}, "/var/log/mt/server.pid"},
		{Root{Log: Log{File: "/var/log/mt/archive"}}, "/var/log/mt/archive.pid"},
		{Root{Log: Log{File: "/var/log/mt/a.log"}, Server: Server{PidFile: "/run/mt.pid"}}, "/run/mt.pid"},
	} {
		if got := tt.root.PidFilePath(); got != tt.want {
			t.Errorf("PidFilePath() with %+v = %q, want %q", tt.root, got, tt.want)
		}
	}
}
```

在 `TestValidate_ReportsTheLocation` 的表里追加六行：

```go
		{"unknown log level", oneValid + "log:\n  level: verbose\n", "log: level"},
		{"zero max_size", oneValid + "log:\n  max_size: 0\n", "log: max_size"},
		{"negative max_backups", oneValid + "log:\n  max_backups: -1\n", "log: max_backups"},
		{"blank log file", oneValid + "log:\n  file: \"  \"\n", "log: file"},
		{"blank pid file", oneValid + "server:\n  pid_file: \" \"\n", "server: pid_file"},
		{"unknown field under log", oneValid + "log:\n  levle: info\n", "levle"},
```

- [ ] **Step 2: 运行，确认失败**

Run: `go test ./internal/config/`
Expected: FAIL，编译错误（`got.Log`、`Server`、`DefaultLogFile` 未定义）

- [ ] **Step 3: 实现**

- YAML 解码进一个未导出的结构，代替直接解码进 `Root`。它的 `log` 一节用 `*int` 存 `max_size` 和 `max_backups`，用来区分没写和写了 `0`。
- `Load` 的顺序：解码 → 校验 `log`、`server` 两节的原始值 → `Root.Validate()` 照旧校验桥 → 填默认值 → 返回。校验在填默认值之前，错误信息是：
  - `log: level must be debug, info, warn or error`
  - `log: max_size must be at least 1`
  - `log: max_backups must not be negative`
  - `log: file must not be blank`
  - `server: pid_file must not be blank`
- 填默认值：`file` 为空取 `DefaultLogFile`，`level` 为空取 `DefaultLogLevel`，两个指针为 nil 取各自的默认值。级别存成小写。
- `PidFilePath` 见 Interfaces。

- [ ] **Step 4: 运行，确认通过**

Run: `go test ./internal/config/`
Expected: PASS（原有的测试和 `TestLoad_DecodesUserSample` 照旧通过）

- [ ] **Step 5: 提交**

```bash
git add internal/config
git commit -m "feat: configure the log file, its level and rotation, and daemon mode"
```

---

### Task 2: 上游 stderr 记成日志

**Files:**
- Modify: `internal/bridge/upstream.go`（行切分器、`connectUpstream`、`dialUpstream`、`upstream` 结构）, `internal/bridge/bridge.go`（`Options`、`New`、`sharedLink`）, `internal/bridge/relay.go`（`initialize` 里调用 `connectUpstream` 的地方）
- Test: `internal/bridge/upstream_test.go`, `internal/bridge/bridge_test.go`, `internal/bridge/serve_test.go`

**Interfaces:**
- Produces:
  - `type lineSplitter struct{…}`；`func newLineSplitter(sink func(line []byte)) *lineSplitter`；`Write(b []byte) (int, error)`；`flushPartial()`。
  - `connectUpstream` 和 `dialUpstream` 的最后一个参数改成 `stderrLines func(line []byte)`，可以为 nil。
  - `func (b *Bridge) upstreamStderr(line []byte)`。
- `bridge.Options` 删除 `Stderr`。

- [ ] **Step 1: 写失败的测试**

`internal/bridge/upstream_test.go` 追加：

```go
func TestLineSplitterDropsBlankLinesAndFlushesTheRest(t *testing.T) {
	var lines []string
	s := newLineSplitter(func(line []byte) { lines = append(lines, string(line)) })
	fmt.Fprint(s, "first\r\n\n   \nsecond line\nno newline yet")
	s.flushPartial()
	s.flushPartial()
	if want := []string{"first", "second line", "no newline yet"}; !slices.Equal(lines, want) {
		t.Errorf("lines = %q, want %q", lines, want)
	}
}

func TestLineSplitterToleratesANilSink(t *testing.T) {
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("a nil sink panicked: %v", r)
		}
	}()
	s := newLineSplitter(nil)
	fmt.Fprint(s, "line\n")
	s.flushPartial()
}
```

同一个文件里，`TestConnectUpstream_EnvironmentAndStderr` 改名为 `TestConnectUpstream_HandsStderrLinesToTheSink`。`connectUpstream` 的最后一个参数换成下面这个回调，去掉 `defer u.Close()`：

```go
	var lines []string
	u, err := connectUpstream(context.Background(), cfg, nil, nil, nil, &eraMemo{}, 10*time.Second, func(line []byte) { lines = append(lines, string(line)) })
```

环境变量的断言不变。文件末尾的断言改成：

```go
	// Read lines only after the connection is over: await flushed the rest
	// and the exec copier exited before Done closed.
	u.Close()
	<-u.Done()
	if !slices.Contains(lines, "upstream stderr line") {
		t.Errorf("stderr lines = %q", lines)
	}
```

这个文件里其余八处调用 `connectUpstream` 的地方，最后一个参数 `io.Discard` 换成 `nil`。

`internal/bridge/bridge_test.go` 追加：

```go
// waitForLog polls until the bridge's log holds want.
func waitForLog(t *testing.T, env *testEnv, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(env.logs(), want) {
		if time.Now().After(deadline) {
			t.Fatalf("%q never reached the log:\n%s", want, env.logs())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestStateful_UpstreamStderrBecomesAWarnRecord(t *testing.T) {
	env := startBridge(t, testutil.Legacy, false, nil)
	defer connectLegacy(t, env, nil).Close()
	waitForLog(t, env, `level=WARN msg="upstream stderr" component=bridge bridge=abc text="upstream stderr line"`)
}

func TestStateless_UpstreamStderrBecomesAWarnRecord(t *testing.T) {
	env := startBridge(t, testutil.Legacy, true, nil)
	defer connectModern(t, env, nil).Close()
	waitForLog(t, env, `level=WARN msg="upstream stderr" component=bridge bridge=abc text="upstream stderr line"`)
}
```

去掉三处 `Stderr`：`startBridge` 里的 `Stderr: out`，`bridge_test.go` 里 `TestBridge_ServeReturnsWhenTheListenerFails` 的 `Stderr: io.Discard`，`serve_test.go` 的 `quietOptions` 里的 `Stderr: io.Discard`。两个测试文件里提到“上游 stderr 共用缓冲区”“带前缀的 stderr”的注释一并改掉。

- [ ] **Step 2: 运行，确认失败**

Run: `go test ./internal/bridge/ -run 'TestLineSplitter|TestStateful_UpstreamStderr|TestStateless_UpstreamStderr'`
Expected: FAIL，编译错误（`newLineSplitter` 未定义）

- [ ] **Step 3: 实现**

- `linePrefixer` 改成 `lineSplitter`：去掉桥名，`io.Writer` 换成 `sink`。切分逻辑不变。`emit` 先 `bytes.TrimSpace`，空白行直接丢掉，`sink` 为 nil 时不做任何事。传给 `sink` 的切片只在调用期间有效。
- `upstream.prefixer` 字段改名 `splitter`，`await` 和 `dialUpstream` 里对它的调用跟着改。
- `Bridge.upstreamStderr` 记一条 WARN：`b.logger.Warn("upstream stderr", "component", "bridge", "bridge", b.cfg.Name, "text", string(line))`。
- `sharedLink` 和 `initialize` 两处调用传 `b.upstreamStderr`。
- `Options` 删除 `Stderr`，连同 `New` 里给它默认值的两行，并改掉 `Options` 的注释。
- 测试文件按编译器的提示增删 import。

- [ ] **Step 4: 运行，确认通过**

Run: `CGO_ENABLED=1 go test -race -count=1 ./internal/bridge/`
Expected: PASS

- [ ] **Step 5: 提交**

```bash
git add internal/bridge
git commit -m "feat: record the upstream's stderr as warnings in the log"
```

---

### Task 3: 日志写文件、级别与轮转

**Files:**
- Create: `cmd/logging.go`, `cmd/logging_test.go`
- Modify: `cmd/root.go`（`run` 的启动顺序和日志器）, `cmd/root_test.go`（`mtConfig`、`logTo`、`writeConfig`、`runUntilStopped`，以及现有测试的调用点）, `.gitignore`, `go.mod`, `go.sum`

**Interfaces:**
- Consumes: 任务 1 的 `config.Log`。
- Produces:
  - `func openLogFile(path string) error`
  - `func logLevel(configured string, debug bool) slog.Level`
  - `func newLogger(cfg config.Log, level slog.Level, stderr io.Writer) (logger *slog.Logger, close func())`：`stderr` 为 nil 时只写文件。
  - `type multiHandler []slog.Handler`
  - 测试辅助（`cmd/root_test.go`，后面的任务都要用）：
    - `type mtConfig struct{ path, addr, pidDir string }`：配置文件、桥的 `host:port`、上游夹具记进程号的目录。
    - `func (c mtConfig) url() string`；`func (c mtConfig) load(t *testing.T) config.Root`
    - `func logTo(dir, level string) string`：一个 `log` 节的 YAML，写 `dir/mt.log`；`level` 为空时不写级别。
    - `func writeConfig(t *testing.T, behavior string, perm fs.FileMode, top string) mtConfig`：`top` 是排在 `mcps:` 之前的顶层内容，可以为空。
    - `func runUntilStopped(t *testing.T, c mtConfig, debug bool, out io.Writer)`：前台运行 `run`，连上桥之后取消，`run` 返回错误则测试失败。
- `run` 的签名在本任务里不变。

- [ ] **Step 1: 加依赖**

Run: `go get gopkg.in/natefinch/lumberjack.v2@v2.2.1 && go mod tidy`
Expected: `go.mod` 的直接依赖里多出 lumberjack v2.2.1，没有别的变化。下载失败时带上代理重试：`https_proxy=http://127.0.0.1:10811`。

- [ ] **Step 2: 写失败的测试**

`cmd/logging_test.go`：

```go
type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, errors.New("disk full") }

func TestMultiHandler_OneFailingDestinationKeepsTheOther(t *testing.T) {
	var kept bytes.Buffer
	h := multiHandler{slog.NewTextHandler(failWriter{}, nil), slog.NewTextHandler(&kept, nil)}
	if err := h.Handle(context.Background(), slog.NewRecord(time.Now(), slog.LevelInfo, "still here", 0)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(kept.String(), "still here") {
		t.Errorf("the working destination got %q", kept.String())
	}
}

func TestOpenLogFile(t *testing.T) {
	t.Run("creates the directory and the file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "logs", "mt.log")
		if err := openLogFile(path); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Errorf("log file mode = %o, want 600", info.Mode().Perm())
		}
	})
	t.Run("keeps an existing file as it is", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "mt.log")
		if err := os.WriteFile(path, []byte("earlier\n"), 0o640); err != nil {
			t.Fatal(err)
		}
		if err := openLogFile(path); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != "earlier\n" {
			t.Errorf("content = %q, want it kept", got)
		}
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o640 {
			t.Errorf("mode = %v, %v; want 640 kept", info, err)
		}
	})
	t.Run("fails when the parent is a file", func(t *testing.T) {
		blocker := filepath.Join(t.TempDir(), "not-a-directory")
		if err := os.WriteFile(blocker, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := openLogFile(filepath.Join(blocker, "logs", "mt.log")); err == nil {
			t.Error("want an error")
		}
	})
	t.Run("fails when the path is a directory", func(t *testing.T) {
		if err := openLogFile(t.TempDir()); err == nil {
			t.Error("want an error")
		}
	})
}

func TestNewLogger_WritesToTheFileAndToStderr(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mt.log")
	var console bytes.Buffer
	logger, closeLog := newLogger(config.Log{File: path, MaxSize: 100, MaxBackups: 3}, slog.LevelInfo, &console)
	logger.Info("hello both")
	closeLog()
	logged, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{"file": string(logged), "stderr": console.String()} {
		if !strings.Contains(text, "msg=hello both") {
			t.Errorf("the record is not in %s: %q", name, text)
		}
	}
}

func TestNewLogger_RotatesBySizeAndKeepsTheLatestBackups(t *testing.T) {
	dir := t.TempDir()
	logger, closeLog := newLogger(config.Log{File: filepath.Join(dir, "mt.log"), MaxSize: 1, MaxBackups: 2}, slog.LevelInfo, nil)
	line := strings.Repeat("x", 4093) // one record comes to about 4 KB
	for range 900 {
		logger.Info(line)
	}
	closeLog()
	// Removing old backups runs on its own, so poll for it.
	name := regexp.MustCompile(`^mt-\d{4}-\d{2}-\d{2}T\d{2}-\d{2}-\d{2}\.\d{3}\.log$`)
	var backups []string
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		backups = backups[:0]
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			if name.MatchString(e.Name()) {
				backups = append(backups, e.Name())
			}
		}
		if len(backups) <= 2 || time.Now().After(deadline) {
			break
		}
	}
	if len(backups) != 2 {
		t.Errorf("backups = %v, want exactly the latest 2", backups)
	}
	if info, err := os.Stat(filepath.Join(dir, "mt.log")); err != nil || info.Size() > 1<<20 {
		t.Errorf("current file: %v, %v; want at most 1 MB", info, err)
	}
}

func TestLogLevel(t *testing.T) {
	for _, tt := range []struct {
		configured string
		debug      bool
		want       slog.Level
	}{
		{"info", false, slog.LevelInfo},
		{"debug", false, slog.LevelDebug},
		{"warn", false, slog.LevelWarn},
		{"error", false, slog.LevelError},
		{"error", true, slog.LevelDebug},
	} {
		if got := logLevel(tt.configured, tt.debug); got != tt.want {
			t.Errorf("logLevel(%q, %v) = %v, want %v", tt.configured, tt.debug, got, tt.want)
		}
	}
}
```

`cmd/root_test.go`：`writeConfig` 改成 Interfaces 里的样子，函数体照旧，只是文档以 `top` 开头，`testutil.Command` 的第二个参数存进 `pidDir`。另外两个辅助函数：

```go
// logTo is a log section writing to dir/mt.log. An empty level leaves it out.
func logTo(dir, level string) string {
	doc := fmt.Sprintf("log:\n  file: %s\n", filepath.Join(dir, "mt.log"))
	if level != "" {
		doc += "  level: " + level + "\n"
	}
	return doc
}

// runUntilStopped runs mt in the foreground until it serves c, then stops it.
func runUntilStopped(t *testing.T, c mtConfig, debug bool, out io.Writer) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() { done <- run(ctx, c.path, debug, out) }()
	waitUntilConnected(t, c.url()).Close()
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("run returned %v", err)
	}
}
```

现有的三个调用点改用新签名，都写成 `c := writeConfig(t, testutil.Legacy, <原来的权限>, logTo(t.TempDir(), ""))`，之后用 `c.path` 和 `c.url()`：`TestRun_ServesBridgesAndStopsWithContext`、`TestRun_DebugFlagLogsRequests`、`TestRun_WarnsWhenOthersCanReadTheConfig`。`syncBuffer` 的注释里提到上游 stderr 的那半句删掉。

追加四个测试：

```go
func TestRun_LogsToTheFileAndToStderr(t *testing.T) {
	dir := t.TempDir()
	out := &syncBuffer{}
	runUntilStopped(t, writeConfig(t, testutil.Legacy, 0o600, logTo(dir, "")), false, out)
	logged, err := os.ReadFile(filepath.Join(dir, "mt.log"))
	if err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{"file": string(logged), "stderr": out.String()} {
		if !strings.Contains(text, `msg="bridge listening"`) {
			t.Errorf("the bridge's start is not logged to %s:\n%s", name, text)
		}
	}
}

func TestRun_LogsToLogsMtLogInTheWorkingDirectory(t *testing.T) {
	t.Chdir(t.TempDir())
	runUntilStopped(t, writeConfig(t, testutil.Legacy, 0o600, ""), false, io.Discard)
	if _, err := os.Stat(filepath.Join("logs", "mt.log")); err != nil {
		t.Errorf("logs/mt.log was not created: %v", err)
	}
}

func TestRun_LevelComesFromTheConfigAndDebugOverridesIt(t *testing.T) {
	for _, tt := range []struct {
		name       string
		level      string
		debug      bool
		wantListed bool // whether "bridge listening", an Info record, is logged
	}{
		{"level warn hides Info", "warn", false, false},
		{"debug beats level error", "error", true, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			runUntilStopped(t, writeConfig(t, testutil.Legacy, 0o600, logTo(dir, tt.level)), tt.debug, io.Discard)
			logged, err := os.ReadFile(filepath.Join(dir, "mt.log"))
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Contains(string(logged), `msg="bridge listening"`); got != tt.wantListed {
				t.Errorf(`"bridge listening" logged = %v, want %v:\n%s`, got, tt.wantListed, logged)
			}
		})
	}
}

func TestRun_LogFileThatCannotBeCreatedStopsBeforeServing(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	logFile := filepath.Join(blocker, "logs", "mt.log")
	c := writeConfig(t, testutil.Legacy, 0o600, fmt.Sprintf("log:\n  file: %s\n", logFile))
	err := run(context.Background(), c.path, false, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "log file "+logFile) {
		t.Fatalf("err = %v", err)
	}
	if conn, err := net.Dial("tcp", c.addr); err == nil {
		conn.Close()
		t.Error("the bridge is serving although its log file could not be created")
	}
}
```

`.gitignore` 在 `/bin/` 那一段后面加：

```
# The default log directory: an mt started here writes into it.
/logs/
```

- [ ] **Step 3: 运行，确认失败**

Run: `go test ./cmd/ -run 'TestMultiHandler|TestOpenLogFile|TestNewLogger|TestLogLevel|TestRun_Log'`
Expected: FAIL，编译错误（`multiHandler`、`openLogFile`、`newLogger`、`logLevel` 未定义）

- [ ] **Step 4: 实现**

- `multiHandler`：`Enabled` 只要有一个 handler 可用就为真。`Handle` 把记录的副本依次交给每一个，返回 nil。`WithAttrs`、`WithGroup` 对每一个分别调用，返回新的 `multiHandler`。
- `openLogFile`：`os.MkdirAll(filepath.Dir(path), 0o755)`，再以 `O_CREATE|O_APPEND|O_WRONLY`、`0600` 打开并关闭。
- `newLogger`：`lumberjack.Logger{Filename: cfg.File, MaxSize: cfg.MaxSize, MaxBackups: cfg.MaxBackups, LocalTime: true}` 包进 `slog.NewTextHandler`；`stderr` 不为 nil 时再加一个写 stderr 的。两个 handler 共用一个 `slog.HandlerOptions{Level: level}`。`close` 关闭 lumberjack。
- `logLevel`：`debug` 为真返回 `slog.LevelDebug`，否则按 `configured` 的小写取四个级别之一，认不出按 Info。
- `run` 的顺序改为：解析配置路径 → `config.Load` → `openLogFile`（失败返回 `fmt.Errorf("log file %s: %w", cfg.Log.File, err)`）→ `newLogger(cfg.Log, logLevel(cfg.Log.Level, debug), stderr)` → 配置文件权限告警，改用这个 logger → `bridge.Serve`。“找不到配置文件”的错误信息保持不变。

- [ ] **Step 5: 运行，确认通过**

Run: `CGO_ENABLED=1 go test -race -count=1 ./...`
Expected: PASS

- [ ] **Step 6: 提交**

```bash
git add cmd .gitignore go.mod go.sum
git commit -m "feat: log to a rotating file as well as to stderr"
```

---

### Task 4: 守护模式启动

**Files:**
- Create: `cmd/daemon.go`, `cmd/daemon_unix.go`（`//go:build unix`）, `cmd/daemon_other.go`（`//go:build !unix`）, `cmd/daemon_test.go`
- Modify: `cmd/root.go`（`invocation`、`run` 返回退出码、`-d/--daemon`、`Execute`）, `cmd/root_test.go`（`TestMain`、`runUntilStopped` 和现有测试改用新签名）, `main.go`, `internal/bridge/bridge.go`（`Options.Ready`）
- Test: `cmd/daemon_test.go`, `internal/bridge/serve_test.go`

**Interfaces:**
- Consumes: 任务 1 的 `config.Root`、`PidFilePath`；任务 3 的 `openLogFile`、`newLogger`、`logLevel`、`mtConfig`、`writeConfig`、`logTo`、`runUntilStopped`。
- Produces:
  - `bridge.Options` 增加 `Ready func()`。`bridge.Serve` 绑定完所有地址之后、开始服务之前调用它一次，为 nil 时不调用。
  - `type invocation struct { config string; debug, daemon, daemonGiven, stop, status bool }`。本任务用前四个字段，后两个留给任务 5。
  - `func run(ctx context.Context, in invocation, stdout, stderr io.Writer) int`
  - `func Execute() int`
  - `cmd/daemon.go`（所有平台）：
    - `const daemonChildEnv = "MT_DAEMON_CHILD"`
    - `var errDaemonUnsupported = errors.New("daemon mode is only supported on Linux and macOS")`
    - `func daemonStatus(pidFile string) (running bool, pid int, err error)`：pid 文件不存在返回 `(false, 0, nil)`；其中的进程还活着返回 `(true, pid, nil)`，已经不在返回 `(false, pid, nil)`；文件读不出或内容不是正整数时返回错误。
    - `func claimPidFile(path string, pid int) error`
    - `func releasePidFile(path string, pid int)`
    - `func parseDaemonReport(report, logFile string) (pid int, err error)`
  - `cmd/daemon_unix.go`：
    - `func startDaemon(configPath string, debug bool, logFile string) (pid int, err error)`
    - `func daemonReport() (*os.File, error)`
    - `func processAlive(pid int) (bool, error)`
    - `func terminate(pid int) error`
    - `func ignoreHup()`
  - `cmd/daemon_other.go`：上面五个同名函数都返回 `errDaemonUnsupported`（`processAlive` 返回 `(false, errDaemonUnsupported)`）。

- [ ] **Step 1: 写失败的测试**

`internal/bridge/serve_test.go` 追加：

```go
func TestServe_ReadyRunsOnceEveryListenerIsBound(t *testing.T) {
	a := fixtureBridge(t, "a", testutil.FreePort(t), testutil.Dual)
	b := fixtureBridge(t, "b", testutil.FreePort(t), testutil.Dual)
	var calls atomic.Int32
	opts := quietOptions()
	opts.Ready = func() {
		calls.Add(1)
		for _, listen := range []string{a.Listen, b.Listen} {
			conn, err := net.Dial("tcp", listen)
			if err != nil {
				t.Errorf("bridge %s is not listening when Ready runs: %v", listen, err)
				continue
			}
			conn.Close()
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, []config.Bridge{a, b}, opts) }()
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("Ready ran %d times, want once", got)
	}
}
```

`cmd/root_test.go`：定义 `const mtMainEnv = "MT_TEST_MAIN"`。`TestMain` 在夹具那个分支之后、`m.Run()` 之前加：

```go
	if os.Getenv(mtMainEnv) != "" || os.Getenv(daemonChildEnv) != "" {
		// A daemon, or a foreground mt, that outlives its test after a crash
		// or a timeout stops itself instead of staying on the machine. Commands
		// that return on their own are gone long before this fires.
		go func() {
			time.Sleep(2 * time.Minute)
			_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
		}()
		os.Exit(Execute())
	}
```

守护进程忽略 SIGHUP，测试进程崩溃时 cleanup 不会运行，所以要有这个兜底。

`runUntilStopped` 改成新签名，退出码不是 0 就失败：

```go
	done := make(chan int, 1)
	go func() { done <- run(ctx, invocation{config: c.path, debug: debug}, io.Discard, out) }()
	waitUntilConnected(t, c.url()).Close()
	cancel()
	if code := <-done; code != 0 {
		t.Fatalf("run returned %d, want 0", code)
	}
```

现有的两个测试改用 `run(ctx, invocation{config: …}, stdout, stderr) int`：`TestRun_MissingConfigFileIsAnError` 断言退出码 1、stderr 含 `missing.yaml`；`TestRun_LogFileThatCannotBeCreatedStopsBeforeServing` 断言退出码 1、stderr 含 `log file <路径>`。

`cmd/daemon_test.go`。辅助函数里只有 `startMT` 的细节要照抄，其余按签名和一句话写：

```go
// mtProcess is the test binary running as mt itself, started by startMT.
type mtProcess struct {
	cmd            *exec.Cmd
	stdout, stderr *bytes.Buffer
}

func (p *mtProcess) exitCode() int { return p.cmd.ProcessState.ExitCode() }

// startMT runs the test binary as mt, the way a user would, with dir as its
// working directory and env added to its environment. It returns without
// waiting; should the test fail first, a cleanup stops the process.
func startMT(t *testing.T, dir string, env []string, args ...string) *mtProcess {
	t.Helper()
	cmd := exec.Command(os.Args[0], args...)
	cmd.Env = append(append(os.Environ(), mtMainEnv+"=1"), env...)
	cmd.Dir = dir
	p := &mtProcess{cmd: cmd, stdout: &bytes.Buffer{}, stderr: &bytes.Buffer{}}
	cmd.Stdout, cmd.Stderr = p.stdout, p.stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	return p
}
```

- `func runMT(t *testing.T, dir string, env []string, args ...string) *mtProcess`：`startMT` 之后 `Wait`，给出退出码。
- `func daemonPID(t *testing.T, res *mtProcess) int`：核对 `res` 的退出码是 0，标准输出匹配 `(?m)^mt started in the background \(pid (\d+)\), logs: (.+)$`，返回进程号。登记一个 cleanup：守护进程还活着就 `terminate` 并 `waitDead`。
- `func startDaemonOK(t *testing.T, c mtConfig) int`：`runMT(t, t.TempDir(), nil, "-d", "--config", c.path)`，`daemonPID`，再核对其中的日志文件等于 `c.load(t).Log.File`。
- `func waitDead(t *testing.T, pid int)`：每 20 毫秒 `processAlive` 一次，10 秒后进程还在就失败。
- `func waitLogged(t *testing.T, path, want string)`：每 20 毫秒读一次日志文件，10 秒后仍不含 `want` 就失败。
- `func exitedPID(t *testing.T) int`：跑一次 `true`，返回它那个已经退出并被回收的进程号。
- `func wantPIDFile(t *testing.T, path string, want int)`：`daemonStatus` 报告在运行，且进程号是 `want`，否则失败。
- `func wantNoPIDFile(t *testing.T, path string)`：pid 文件不存在，否则失败。

测试：

```go
func TestDaemon_FlagStartsMtInTheBackground(t *testing.T) {
	c := writeConfig(t, testutil.Legacy, 0o600, logTo(t.TempDir(), ""))
	pid := startDaemonOK(t, c)
	cfg := c.load(t)
	wantPIDFile(t, cfg.PidFilePath(), pid)
	waitLogged(t, cfg.Log.File, `msg="bridge listening"`)
	waitUntilConnected(t, c.url()).Close()
	waitLogged(t, cfg.Log.File, `level=WARN msg="upstream stderr" component=bridge bridge=abc`)
}

func TestDaemon_ConfigurationStartsItAndTheFlagTurnsItOff(t *testing.T) {
	const daemon = "server:\n  daemon: true\n"
	t.Run("server.daemon", func(t *testing.T) {
		startDaemonOK(t, writeConfig(t, testutil.Legacy, 0o600, logTo(t.TempDir(), "")+daemon))
	})
	t.Run("--daemon=false", func(t *testing.T) {
		c := writeConfig(t, testutil.Legacy, 0o600, logTo(t.TempDir(), "")+daemon)
		p := startMT(t, t.TempDir(), nil, "--daemon=false", "--config", c.path)
		waitUntilConnected(t, c.url()).Close()
		wantNoPIDFile(t, c.load(t).PidFilePath())
		if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
		_ = p.cmd.Wait()
		if code := p.exitCode(); code != 0 {
			t.Errorf("a foreground mt stopped by SIGTERM exited %d, want 0", code)
		}
	})
}

func TestDaemon_ReportsAFailedStartInTheTerminal(t *testing.T) {
	c := writeConfig(t, testutil.Legacy, 0o600, logTo(t.TempDir(), ""))
	ln, err := net.Listen("tcp", c.addr) // the bridge's port is taken
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	res := runMT(t, t.TempDir(), nil, "-d", "--config", c.path)
	stderr := res.stderr.String()
	if res.exitCode() != 1 || !strings.Contains(stderr, "abc") || !strings.Contains(stderr, "already in use") {
		t.Errorf("mt -d exited %d with stderr %q; want 1 and the bridge's bind error", res.exitCode(), stderr)
	}
	wantNoPIDFile(t, c.load(t).PidFilePath())
}

func TestDaemon_ReportsABadConfigurationInTheTerminal(t *testing.T) {
	c := writeConfig(t, testutil.Legacy, 0o600, logTo(t.TempDir(), ""))
	pidFile := c.load(t).PidFilePath()
	if err := os.WriteFile(c.path, []byte("mcps: []\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	res := runMT(t, t.TempDir(), nil, "-d", "--config", c.path)
	if res.exitCode() != 1 || !strings.Contains(res.stderr.String(), "at least one") {
		t.Errorf("mt -d exited %d with stderr %q; want 1 and the configuration error", res.exitCode(), res.stderr)
	}
	wantNoPIDFile(t, pidFile)
}

func TestDaemon_RefusesToStartTwice(t *testing.T) {
	c := writeConfig(t, testutil.Legacy, 0o600, logTo(t.TempDir(), ""))
	pid := startDaemonOK(t, c)
	res := runMT(t, t.TempDir(), nil, "-d", "--config", c.path)
	stderr := res.stderr.String()
	if res.exitCode() != 1 || !strings.Contains(stderr, fmt.Sprintf("mt is already running (pid %d)", pid)) {
		t.Errorf("the second mt -d exited %d with stderr %q", res.exitCode(), stderr)
	}
	wantPIDFile(t, c.load(t).PidFilePath(), pid)
}

func TestDaemon_IgnoresAStalePidFile(t *testing.T) {
	c := writeConfig(t, testutil.Legacy, 0o600, logTo(t.TempDir(), ""))
	pidFile := c.load(t).PidFilePath()
	os.MkdirAll(filepath.Dir(pidFile), 0o755)
	os.WriteFile(pidFile, []byte(strconv.Itoa(exitedPID(t))+"\n"), 0o600)
	pid := startDaemonOK(t, c)
	wantPIDFile(t, pidFile, pid)
}

func TestDaemon_SurvivesSIGHUP(t *testing.T) {
	c := writeConfig(t, testutil.Legacy, 0o600, logTo(t.TempDir(), ""))
	pid := startDaemonOK(t, c)
	if err := syscall.Kill(pid, syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if alive, _ := processAlive(pid); !alive {
		t.Fatal("the daemon died on SIGHUP")
	}
	cs := waitUntilConnected(t, c.url())
	defer cs.Close()
	if got := testutil.Call(t, context.Background(), cs, "echo", map[string]any{"name": "still"}); got != "hello still" {
		t.Errorf("echo = %q", got)
	}
}

func TestDaemon_SigtermLeavesNothingBehind(t *testing.T) {
	c := writeConfig(t, testutil.Legacy, 0o600, logTo(t.TempDir(), ""))
	pid := startDaemonOK(t, c)
	cs := waitUntilConnected(t, c.url()) // its upstream stays up with the session
	defer cs.Close()
	if err := terminate(pid); err != nil {
		t.Fatal(err)
	}
	waitDead(t, pid)
	wantNoPIDFile(t, c.load(t).PidFilePath())
	deadline := time.Now().Add(5 * time.Second)
	for len(testutil.LivePIDs(c.pidDir)) > 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if pids := testutil.LivePIDs(c.pidDir); len(pids) > 0 {
		t.Errorf("upstream processes left behind: %v", pids)
	}
}

func TestDaemon_KeepsTheWorkingDirectoryForUpstreams(t *testing.T) {
	dir := t.TempDir()
	if err := os.Symlink(os.Args[0], filepath.Join(dir, "upstream")); err != nil {
		t.Fatal(err)
	}
	addr := testutil.FreePort(t)
	doc := fmt.Sprintf("mcps:\n- name: abc\n  listen: %s\n  token: secret\n  cmd: ./upstream\n  env:\n  - %s: %s\n  - %s: %s\n",
		addr, testutil.EnvBehavior, testutil.Legacy, testutil.EnvPiddir, t.TempDir())
	path := filepath.Join(dir, "mt.yaml")
	if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	// No log section: the default logs/mt.log and logs/mt.pid land in dir.
	daemonPID(t, runMT(t, dir, nil, "-d", "--config", path))
	waitUntilConnected(t, "http://"+addr+bridge.EndpointPath).Close()
	for _, name := range []string{"mt.log", "mt.pid"} {
		if _, err := os.Stat(filepath.Join(dir, "logs", name)); err != nil {
			t.Errorf("logs/%s was not created in the working directory: %v", name, err)
		}
	}
}

func TestDaemon_ChildMarkerWithoutAPipeIsRefused(t *testing.T) {
	c := writeConfig(t, testutil.Legacy, 0o600, logTo(t.TempDir(), ""))
	res := runMT(t, t.TempDir(), []string{daemonChildEnv + "=1"}, "--config", c.path)
	if res.exitCode() != 1 || !strings.Contains(res.stderr.String(), "report pipe") {
		t.Errorf("exit %d, stderr %q; want 1 and a missing report pipe", res.exitCode(), res.stderr)
	}
	wantNoPIDFile(t, c.load(t).PidFilePath())
}

func TestParseDaemonReport(t *testing.T) {
	for _, tt := range []struct {
		report  string
		pid     int
		wantErr string
	}{
		{"ok 42\n", 42, ""},
		{"error bridge abc: listen 127.0.0.1:8080: address already in use\n", 0, "bridge abc: listen 127.0.0.1:8080: address already in use"},
		{"", 0, "exited before it was ready; see logs/mt.log"},
	} {
		pid, err := parseDaemonReport(tt.report, "logs/mt.log")
		if pid != tt.pid || (err == nil) != (tt.wantErr == "") || (err != nil && !strings.Contains(err.Error(), tt.wantErr)) {
			t.Errorf("parseDaemonReport(%q) = %d, %v; want %d, %q", tt.report, pid, err, tt.pid, tt.wantErr)
		}
	}
}
```

- [ ] **Step 2: 运行，确认失败**

Run: `go test ./cmd/ ./internal/bridge/ -run 'TestDaemon|TestParseDaemonReport|TestServe_Ready'`
Expected: FAIL，编译错误（`processAlive`、`daemonStatus` 等未定义）

- [ ] **Step 3: 实现**

`internal/bridge/bridge.go`：`Options` 增加 `Ready func()`，`Serve` 在所有 `Listen` 成功之后、建立 `runCtx` 之前调用它。

`cmd/daemon.go`：

- `daemonStatus` 见 Interfaces。错误信息是 `read pid file <路径>: <原因>` 和 `pid file <路径> does not hold a process id`。
- `claimPidFile`：先建父目录（0755），再以 `O_CREATE|O_EXCL|O_WRONLY`、`0600` 创建文件并写入 `<pid>` 和换行。文件已存在时返回错误。
- `releasePidFile`：文件里记的仍是 `pid` 才删除。
- `parseDaemonReport`：`ok <pid>` 返回进程号；`error <消息>` 以消息作为错误返回；其它情况（包括什么都没读到）返回 `mt exited before it was ready; see <日志文件>`。

`cmd/daemon_unix.go`：

- `startDaemon`：
  - `os.Executable()` 取可执行文件。参数是 `--config <configPath 的绝对路径>`（不是绝对路径就用 `filepath.Abs` 转换），`debug` 为真再加 `--debug`。
  - 环境是 `os.Environ()` 加 `MT_DAEMON_CHILD=1`。`SysProcAttr{Setsid: true}`。
  - 标准输入输出都不设，exec 默认把它们接到 `/dev/null`。
  - `os.Pipe()` 的写端放进 `ExtraFiles`，子进程里它是 fd 3。`Start` 之后父进程关掉自己的写端，把读端读到结束，交给 `parseDaemonReport`，再关掉读端。
  - 失败时同步 `cmd.Wait()`，再返回错误。成功时起一个 goroutine 去 `cmd.Wait()`：父进程随即退出时子进程交给系统；父进程不退出时（测试里它就是测试进程）子进程退出后会被回收。
- `daemonReport`：`syscall.Fstat(3)` 不是管道就报 `daemon child without a report pipe`。Spec 第 6 节说，用户手动设置内部标记的结果只是启动失败；这一步让这句话成立。是管道就 `syscall.CloseOnExec(3)`，免得上游进程继承它，然后 `os.NewFile(3, …)` 返回。
- `processAlive`：`syscall.Kill(pid, 0)`。`ESRCH` 是不在，`EPERM` 是在，其它错误原样返回。
- `terminate` 发 SIGTERM。`ignoreHup` 是 `signal.Ignore(syscall.SIGHUP)`。

`cmd/root.go`：

- 新参数 `-d/--daemon`。`daemonGiven` 取 `cmd.Flags().Changed("daemon")`。
- `Execute() int`：信号处理不变。`RunE` 调 `run`，把退出码记下来，自己返回 nil。`ExecuteContext` 出错（命令行用法错误）时返回 1。`main.go` 改成 `os.Exit(cmd.Execute())`。
- `run` 的流程：
  1. 解析配置路径（空则 `$HOME/.mt.yaml`），`config.Load`。出错时 stderr 打印 `Error: <错误>`，返回 1。
  2. `openLogFile(cfg.Log.File)`。出错时打印 `Error: log file <路径>: <原因>`，返回 1。
  3. 当前进程是守护子进程时（环境里有 `daemonChildEnv`）：
     - `os.Unsetenv(daemonChildEnv)`，免得上游进程继承这个标记。`ignoreHup()`。`daemonReport()` 取管道，取不到就打印 `Error: <错误>`，返回 1。
     - logger 只写文件。`claimPidFile` 失败：记一条 ERROR 日志，经管道发 `error <消息>`，返回 1。
     - `bridge.Serve`，`Ready` 里经管道发 `ok <pid>` 并关闭管道。`Serve` 返回错误时记一条 ERROR 日志，还没汇报过就经管道发 `error <消息>`，返回 1。返回 nil 则返回 0。退出前 `releasePidFile`。
  4. 否则 logger 写文件和 stderr，记配置文件权限告警。
  5. 要以守护方式运行时（`daemonGiven` 为真取 `daemon`，否则取 `cfg.Server.Daemon`）：
     - `daemonStatus`：出错打印 `Error: <错误>`，返回 1。pid 文件读不出或内容不对也算出错，不当成过期的：宁可让人手动删，也不悄悄顶掉。在运行打印 `Error: mt is already running (pid <N>)`，返回 1。不在运行而 pid 文件还在，就删除它。
     - `startDaemon`：出错打印 `Error: <错误>`，返回 1。
     - 标准输出打印成功的那一行，返回 0。
  6. 前台运行。`bridge.Serve` 出错时打印 `Error: <错误>`，返回 1；否则返回 0。
- ERROR 日志是 `logger.Error("mt stopped with an error", "component", "cmd", "err", err)`。经管道发的消息里，换行换成空格。

- [ ] **Step 4: 运行，确认通过**

Run: `CGO_ENABLED=1 go test -race -count=1 ./...`
Expected: PASS

Run: `GOOS=windows go build ./... && GOOS=darwin GOARCH=arm64 go build ./...`
Expected: 没有输出（不支持守护进程的平台也能编译）

- [ ] **Step 5: 提交**

```bash
git add cmd main.go internal/bridge
git commit -m "feat: run in the background with -d or server.daemon"
```

---

### Task 5: `--stop` 与 `--status`

**Files:**
- Modify: `cmd/root.go`（两个参数、互斥检查、`run` 里对应的分支）, `cmd/daemon.go`（`stopDaemon`、`stopWait`）
- Create: `cmd/stop_test.go`

**Interfaces:**
- Consumes: 任务 4 的 `invocation`、`daemonStatus`、`processAlive`、`terminate`。
- Produces: `var stopWait = 25 * time.Second`（测试可以缩短）；`func stopDaemon(pidFile string, stdout, stderr io.Writer) int`。

- [ ] **Step 1: 写失败的测试**

`cmd/stop_test.go`。先定义一个辅助函数，再写六个测试：

```go
// control runs mt with a control flag and returns its exit code and output.
func control(t *testing.T, c mtConfig, in invocation) (code int, stdout, stderr string) {
	t.Helper()
	var out, errs bytes.Buffer
	code = run(context.Background(), in, &out, &errs)
	return code, out.String(), errs.String()
}

func TestControl_WithoutADaemon(t *testing.T) {
	c := writeConfig(t, testutil.Legacy, 0o600, logTo(t.TempDir(), ""))
	if code, out, errs := control(t, c, invocation{config: c.path, status: true}); code != 3 || !strings.Contains(out, "not running") {
		t.Errorf("--status: exit %d, stdout %q, stderr %q; want 3 and not running", code, out, errs)
	}
	if code, out, errs := control(t, c, invocation{config: c.path, stop: true}); code != 0 || !strings.Contains(out, "mt is not running") {
		t.Errorf("--stop: exit %d, stdout %q, stderr %q; want 0 and mt is not running", code, out, errs)
	}
}

func TestControl_DoesNotNeedTheLogFile(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	c := writeConfig(t, testutil.Legacy, 0o600, fmt.Sprintf("log:\n  file: %s\n", filepath.Join(blocker, "logs", "mt.log")))
	code, out, errs := control(t, c, invocation{config: c.path, status: true})
	if code != 3 || !strings.Contains(out, "not running") {
		t.Errorf("--status: exit %d, stdout %q, stderr %q; want 3 and not running, no log file error", code, out, errs)
	}
}

func TestControl_StatusReportsTheRunningDaemon(t *testing.T) {
	c := writeConfig(t, testutil.Legacy, 0o600, logTo(t.TempDir(), ""))
	pid := startDaemonOK(t, c)
	code, out, errs := control(t, c, invocation{config: c.path, status: true})
	if code != 0 || !strings.Contains(out, fmt.Sprintf("running (pid %d)", pid)) {
		t.Errorf("--status: exit %d, stdout %q, stderr %q; want 0 and running (pid %d)", code, out, errs, pid)
	}
}

func TestControl_StopTerminatesTheDaemon(t *testing.T) {
	c := writeConfig(t, testutil.Legacy, 0o600, logTo(t.TempDir(), ""))
	pid := startDaemonOK(t, c)
	waitUntilConnected(t, c.url()).Close()
	code, out, errs := control(t, c, invocation{config: c.path, stop: true})
	if code != 0 || !strings.Contains(out, fmt.Sprintf("stopped (pid %d)", pid)) {
		t.Errorf("--stop: exit %d, stdout %q, stderr %q; want 0 and stopped (pid %d)", code, out, errs, pid)
	}
	waitDead(t, pid)
	wantNoPIDFile(t, c.load(t).PidFilePath())
	testutil.WaitLivePIDs(t, c.pidDir, 0)
}

func TestControl_StopTimesOutWithoutKilling(t *testing.T) {
	c := writeConfig(t, testutil.Legacy, 0o600, logTo(t.TempDir(), ""))
	stubborn := exec.Command("sh", "-c", `trap "" TERM; sleep 5`)
	if err := stubborn.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = stubborn.Process.Kill(); _ = stubborn.Wait() }()
	wait := stopWait
	stopWait = 300 * time.Millisecond
	t.Cleanup(func() { stopWait = wait })
	pidFile := c.load(t).PidFilePath()
	if err := os.MkdirAll(filepath.Dir(pidFile), 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(pidFile, []byte(strconv.Itoa(stubborn.Process.Pid)+"\n"), 0o600)

	code, _, errs := control(t, c, invocation{config: c.path, stop: true})
	if code != 1 || !strings.Contains(errs, "did not stop within") {
		t.Errorf("--stop: exit %d, stderr %q; want 1 and a timeout", code, errs)
	}
	if alive, _ := processAlive(stubborn.Process.Pid); !alive {
		t.Error("--stop killed a process that ignored SIGTERM")
	}
}

func TestControl_ControlFlagsCannotBeCombined(t *testing.T) {
	c := writeConfig(t, testutil.Legacy, 0o600, logTo(t.TempDir(), ""))
	for _, in := range []invocation{
		{stop: true, status: true},
		{stop: true, daemon: true},
		{status: true, daemon: true},
	} {
		in.config = c.path
		code, _, errs := control(t, c, in)
		if code != 1 || !strings.Contains(errs, "cannot be combined") {
			t.Errorf("%+v: exit %d, stderr %q; want 1 and a conflict error", in, code, errs)
		}
	}
	wantNoPIDFile(t, c.load(t).PidFilePath())
}

func TestExecute_ReturnsTheExitCode(t *testing.T) {
	c := writeConfig(t, testutil.Legacy, 0o600, logTo(t.TempDir(), ""))
	args := os.Args
	t.Cleanup(func() { os.Args = args })
	os.Args = []string{"mt", "--status", "--config", c.path}
	if code := Execute(); code != 3 {
		t.Errorf("Execute() = %d, want 3 for a daemon that is not running", code)
	}
}
```

- [ ] **Step 2: 运行，确认失败**

Run: `go test ./cmd/ -run 'TestControl|TestExecute_ReturnsTheExitCode'`
Expected: FAIL（`--stop`、`--status` 还没有行为，退出码不对）

- [ ] **Step 3: 实现**

- `cmd/root.go`：注册 `--stop` 和 `--status` 两个布尔参数，填进 `invocation`。
- `run` 一开头做互斥检查：`stop`、`status`、守护开关（`daemon` 或 `daemonGiven` 任一为真，也就是命令行上出现过 `-d`，或本次要求了守护模式）三者里同时成立两个及以上，就打印 `Error: --stop, --status and --daemon cannot be combined`，返回 1。配置里的 `server.daemon: true` 不算，`--stop` 要能停掉这样的配置。
- 读完配置之后、碰日志文件之前处理这两个命令。
  - `--status`：`daemonStatus(cfg.PidFilePath())`，出错打印 `Error: <错误>`，返回 1。在运行时标准输出打印 `running (pid <N>)`，返回 0；否则打印 `not running`，返回 3。
  - `--stop`：交给 `stopDaemon(cfg.PidFilePath(), stdout, stderr)`。
- `stopDaemon`：自己调 `daemonStatus`，出错打印 `Error: <错误>`，返回 1。没在运行时打印 `mt is not running`，返回 0。在运行时 `terminate`，然后每 100 毫秒 `processAlive` 一次，最多等 `stopWait`。进程没了打印 `stopped (pid <N>)`，返回 0。超时则在 stderr 打印 `mt did not stop within <stopWait> (pid <N>)`，返回 1。不发 SIGKILL。

- [ ] **Step 4: 运行，确认通过**

Run: `CGO_ENABLED=1 go test -race -count=1 ./...`
Expected: PASS

- [ ] **Step 5: 提交**

```bash
git add cmd
git commit -m "feat: stop and query the daemon with --stop and --status"
```

---

### Task 6: 文档、示例配置与真实二进制联调

**Files:**
- Modify: `README.md`, `README.en.md`, `config.example.yaml`, `docs/superpowers/specs/2026-12-24-mt-stdio-http-bridge-design.md`（主设计）, `docs/superpowers/specs/2026-12-25-mt-logging-and-daemon-design.md`（新设计）

**Interfaces:**
- Consumes: 任务 1 到 5 的行为。

- [ ] **Step 1: 示例配置**

`config.example.yaml` 在 `mcps:` 之前加两节，英文注释，与文件其余部分一致。`pid_file` 注释掉，免得改了 `log.file` 之后 pid 文件还留在原处：

```yaml
# Where the logs go. A missing directory is created. The file is rotated once
# it reaches max_size MB, and the latest max_backups rotated files are kept
# (0 keeps them all). Level is debug, info, warn or error.
log:
  file: logs/mt.log
  level: info
  max_size: 100
  max_backups: 30

# Run in the background with `mt -d`, or set daemon: true. The pid file is
# used in that mode only; by default it sits beside the log file.
server:
  daemon: false
  # pid_file: logs/mt.pid
```

- [ ] **Step 2: README**

两份 README 逐节对应，按下面的清单改。中文版的节名如下，英文版改对应的节。

1. “特性”：第一条里的“日志前缀”改成“日志里的标记”。加一条：日志写进自动轮转的文件，也能用 `-d` 在后台运行。
2. “构建”：末尾加一句。mt 在哪个目录下运行，就在那里的工作目录下生成 `logs/mt.log`，所以 `make run` 之后仓库里会多出 `logs/`，它已被 `.gitignore` 忽略。
3. “快速开始”第 2 步的命令清单加一行 `bin/mt -d`，指向“后台运行”一节。
4. “配置”：示例 YAML 在 `mcps:` 之前加上 `log:` 和 `server:`。在现有字段表之前加两张表，内容取自 Spec 5.1 的表。`name` 一行里的“也作为上游 stderr 的前缀”改成“也标记它的上游 stderr 写进日志的那些行”。
5. “日志与停止”拆成两节：
   - “日志”：去向（非守护模式写文件和 stderr，守护模式只写文件）；默认文件，相对路径相对于工作目录；级别和 `--debug`；轮转（写到 `max_size` 就轮转，保留最新的 `max_backups` 个旧文件，旧文件名形如 `mt-2026-12-25T10-30-00.000.log`，不压缩）；Info 级别记什么；上游的 stderr 是带桥名的 WARN 行；token 和参数从不记录；日志写失败是静默的；一个日志文件只给一个 mt 进程用。
   - “后台运行”：`bin/mt -d`；`server.daemon` 与 `-d` 的优先级；成功时打印的那一行；`--status` 的两种结果和退出码；`--stop` 的结果、超时和退出码，从不发 SIGKILL；pid 文件的位置和 `server.pid_file`；只支持 Linux 和 macOS；长期运行建议交给 systemd；Ctrl+C 和 SIGTERM 的行为不变。
6. “安全”：加两条。新建的日志文件权限是 0600。`--stop` 只对 pid 文件里记着的进程发 SIGTERM。
7. “已知限制”：按 Spec 第 7 节逐条补上，指向设计文档的那句话加上新设计的链接。
8. “开发”：测试耗时如实更新，没变就不改。

- [ ] **Step 3: 主设计文档**

- 文首关联处加一句：日志与守护进程以新设计为准。
- 5.4 “启动子进程”的第一条（`Stderr` 接到 mt 的 stderr，每行加前缀）改成：上游的 stderr 每个非空行记成一条带桥名的 WARN 日志，见新设计 5.5。
- 5.9 第一条改成：`slog` 文本格式，写进日志文件，非守护模式同时写 stderr，见新设计 5.2。
- “写设计文档时新增的”清单里第 11 条后面加括注：2026-12-25 起改为记成日志行。
- 第 11 节的联调记录是当时的记录，不改。

- [ ] **Step 4: 用真实二进制走一遍**

测试跑的是测试二进制，这里用 `make` 产出的 `bin/mt` 把守护进程的流程走一遍。全部在仓库外的一个临时目录里进行，token 用占位值，只按进程号停本次启动的进程。

配置里一座有状态桥，上游先用 `sh` 往 stderr 写两万行，再 `exec` 真正的服务器；`log.max_size: 1`、`log.max_backups: 2`，让轮转真的发生。客户端用 MCP Inspector：

```yaml
log:
  max_size: 1
  max_backups: 2
mcps:
- name: noisy
  listen: 127.0.0.1:18080
  token: e2e-secret
  cmd: sh
  args:
  - -c
  - |
    for i in $(seq 20000); do echo "noisy line $i" >&2; done
    exec npx -y @modelcontextprotocol/server-everything
```

把这个临时目录当作工作目录，`mt` 指仓库里的 `bin/mt`。依次检查，结果不符就是缺陷，修好并补测试再继续：

1. `mt -d`：立刻返回，退出码 0，打印 `mt started in the background (pid N), logs: logs/mt.log`。
2. `mt --status`：打印 `running (pid N)`，退出码 0。
3. Inspector 连上这座桥，`tools/list` 列出工具。
4. `logs/` 里有 `mt.log` 和两个 `mt-<时间戳>.log`，没有更多。三个文件里 `msg="upstream stderr"` 合计约两万条。日志里搜不到 `e2e-secret`。
5. 再跑一次 `mt -d`：退出码 1，stderr 是 `Error: mt is already running (pid N)`。
6. `mt --stop`：打印 `stopped (pid N)`，退出码 0。之后 `mt --status` 打印 `not running`，退出码 3；`logs/mt.pid` 不在了；进程 N 和上游进程都不在了。
7. 占住 18080 端口后跑 `mt -d`：退出码 1，stderr 里有 `noisy` 和 `already in use`，没有 pid 文件。放开端口。
8. 前台运行（`mt --debug &`，记下它的进程号）：stderr 和 `logs/mt.log` 里都有 `method=tools/call` 的行。对它发 SIGTERM，它以退出码 0 结束。

- [ ] **Step 5: 收尾检查、记录并提交**

Run: `gofmt -l . && go vet ./... && CGO_ENABLED=1 go test -race -count=1 ./...`
Expected: `gofmt` 和 `go vet` 没有输出，测试 PASS

新设计文档末尾加一节「10. 联调记录」，写明步骤、结果，以及联调中发现并修掉的问题（没有就写没有）。然后提交：

```bash
git add README.md README.en.md config.example.yaml docs/superpowers/specs
git commit -m "docs: describe logging and daemon mode, and record the end-to-end run"
```
