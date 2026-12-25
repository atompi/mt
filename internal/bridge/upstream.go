package bridge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/atompi/mt/internal/config"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// ErrConnectTimeout reports that an upstream did not finish its connection
// handshake within the configured timeout.
var ErrConnectTimeout = errors.New("upstream did not finish connecting in time")

// upstreamWaitDelay is the exec.Cmd's WaitDelay: once the upstream has
// exited, Wait gives a grandchild holding the stdio pipes this long to let
// go before closing mt's ends of them. A variable so tests can shorten it.
var upstreamWaitDelay = 5 * time.Second

const (
	// legacyProtocolVersion is the newest version that predates the modern
	// server/discover flow; it is what the legacy fallback pins.
	legacyProtocolVersion = "2025-11-25"
	upstreamClientName    = "mt"
	upstreamClientVersion = "dev"
)

// eraMemo remembers that a bridge's upstream only speaks a legacy protocol,
// letting later connections skip the modern probe. Safe for concurrent use.
type eraMemo struct {
	legacy atomic.Bool
}

func (m *eraMemo) pinned() bool { return m.legacy.Load() }

// upstream is one live connection to a stdio upstream process.
type upstream struct {
	session  *mcp.ClientSession
	inbound  *inbound
	splitter *lineSplitter
	pid      int
	done     chan struct{}
	// release ends the connection's own context; the SDK's reader stops
	// once it does, so await calls it only after the connection is over.
	release context.CancelFunc

	mu      sync.Mutex
	waitErr error
}

// Legacy reports whether the negotiated upstream protocol predates
// minProtocolVersion.
func (u *upstream) Legacy() bool {
	return u.session.InitializeResult().ProtocolVersion < minProtocolVersion
}

// PID returns the pid of the upstream process, or 0 once it has exited.
func (u *upstream) PID() int {
	select {
	case <-u.done:
		return 0
	default:
		return u.pid
	}
}

// Done returns a channel closed once the upstream connection has ended.
func (u *upstream) Done() <-chan struct{} { return u.done }

// Err returns the error that ended the upstream connection, or nil while it
// is still connected.
func (u *upstream) Err() error {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.waitErr
}

// Close shuts the upstream down through the SDK's sequence of closing stdin,
// waiting, then SIGTERM and SIGKILL. It is safe to call more than once.
func (u *upstream) Close() error {
	return u.session.Close()
}

// settle waits until the SDK has handled every request and notification it
// read off the upstream before now, so that the notifications the upstream
// sent before a response have been relayed by the time that response goes on,
// and reports whether it did.
func (u *upstream) settle() bool {
	return u.inbound.settle()
}

// connectUpstream starts cfg's command and handshakes with it as an MCP
// client. ctx is the owner's lifetime context, never an HTTP request
// context. impl is the identity the client presents to the upstream; nil
// means mt's own. The first attempt lets the SDK probe server/discover; if
// that times out, a fresh process gets a legacy initialize attempt, and
// success there is pinned in memo. With memo already pinned, only the legacy
// attempt is made. clientOpts may be nil for an identity-only client.
// receive, when not nil, becomes a receiving middleware of the upstream
// client, inside the one that counts the messages it handles. stderrLines,
// when not nil, receives each non-blank line the upstream writes to its
// stderr.
func connectUpstream(ctx context.Context, cfg config.Bridge, impl *mcp.Implementation, clientOpts *mcp.ClientOptions, receive mcp.Middleware, memo *eraMemo, timeout time.Duration, stderrLines func(line []byte)) (*upstream, error) {
	if impl == nil {
		impl = &mcp.Implementation{Name: upstreamClientName, Version: upstreamClientVersion}
	}
	opts := upstreamClientOptions(clientOpts)

	if memo != nil && memo.pinned() {
		u, err := dialUpstream(ctx, cfg, impl, opts, receive, legacySessionOptions(), timeout, stderrLines)
		if err != nil {
			return nil, fmt.Errorf("legacy connect: %w", err)
		}
		return u, nil
	}

	u, err := dialUpstream(ctx, cfg, impl, opts, receive, nil, timeout, stderrLines)
	if err == nil {
		return u, nil
	}
	first := fmt.Errorf("modern connect: %w", err)
	if !errors.Is(err, ErrConnectTimeout) {
		return nil, first
	}
	u, err = dialUpstream(ctx, cfg, impl, opts, receive, legacySessionOptions(), timeout, stderrLines)
	if err != nil {
		return nil, errors.Join(first, fmt.Errorf("legacy connect: %w", err))
	}
	if memo != nil {
		memo.legacy.Store(true)
	}
	return u, nil
}

// upstreamClientOptions fills in what every upstream client must carry, and
// always works on a copy so the caller's options are not mutated.
func upstreamClientOptions(clientOpts *mcp.ClientOptions) *mcp.ClientOptions {
	var opts mcp.ClientOptions
	if clientOpts != nil {
		opts = *clientOpts
	}
	if opts.MultiRoundTrip == nil {
		opts.MultiRoundTrip = &mcp.MultiRoundTripOptions{Disabled: true}
	}
	return &opts
}

func legacySessionOptions() *mcp.ClientSessionOptions {
	return &mcp.ClientSessionOptions{ProtocolVersion: legacyProtocolVersion}
}

// dialUpstream performs one connection attempt against a freshly started
// process, bounded by timeout. On timeout the process is killed, the connect's
// own context is cancelled so that Connect unwinds through the SDK's close
// sequence, and that cleanup is awaited before the attempt reports
// ErrConnectTimeout. The attempt stays bound to ctx, the owner's lifetime
// context, throughout: the connect's context is derived from it and lives as
// long as the connection does.
func dialUpstream(ctx context.Context, cfg config.Bridge, impl *mcp.Implementation, clientOpts *mcp.ClientOptions, receive mcp.Middleware, sessionOpts *mcp.ClientSessionOptions, timeout time.Duration, stderrLines func(line []byte)) (*upstream, error) {
	cmd := exec.Command(cfg.Cmd, cfg.Args...)
	cmd.Env = append(os.Environ(), cfg.EnvList()...)
	// mt owns the Cmd, so mt bounds Wait: a grandchild that inherited the
	// stdio pipes and outlives the process would otherwise hold Wait, and
	// with it the SDK's close sequence, for as long as it lives. Past the
	// delay Wait closes mt's ends of the pipes, which also unblocks the
	// SDK's reader and the stderr copier, so await's flushPartial never
	// races the copier.
	cmd.WaitDelay = upstreamWaitDelay
	splitter := newLineSplitter(stderrLines)
	cmd.Stderr = splitter

	in := newInbound()
	client := mcp.NewClient(impl, clientOpts)
	// Added in one call, the counting middleware stays the outermost, so a
	// message receive answers without calling next is counted all the same.
	receiving := []mcp.Middleware{in.middleware}
	if receive != nil {
		receiving = append(receiving, receive)
	}
	client.AddReceivingMiddleware(receiving...)
	transport := &startedTransport{inner: &mcp.CommandTransport{Command: cmd}, started: make(chan struct{}), inbound: in}

	// connectCtx is the connection's own context: the SDK's reader stops
	// once it is cancelled, so it is cancelled only when the connection is
	// over, by await, or when this attempt gives up on the connection.
	connectCtx, cancel := context.WithCancel(ctx)
	type connectResult struct {
		cs  *mcp.ClientSession
		err error
	}
	ch := make(chan connectResult, 1)
	go func() {
		cs, err := client.Connect(connectCtx, transport, sessionOpts)
		ch <- connectResult{cs, err}
	}()

	var res connectResult
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case res = <-ch:
	case <-timer.C:
		<-transport.started
		if cmd.Process != nil {
			cmd.Process.Kill()
		}
		// With the process dead, cancelling makes Connect give up its
		// handshake and run the SDK's close sequence, whose Wait is
		// bounded by cmd.WaitDelay should a grandchild hold the pipes.
		cancel()
		res = <-ch
		if res.cs != nil {
			res.cs.Close()
		}
		splitter.flushPartial()
		if ctx.Err() != nil && res.err != nil {
			// The owner gave up, not the timer: report the connect's own
			// error rather than invite a legacy retry on a dead context.
			return nil, res.err
		}
		return nil, ErrConnectTimeout
	}
	if res.err != nil {
		cancel()
		splitter.flushPartial()
		return nil, res.err
	}
	// cmd.Process was written by Start on the connect goroutine, which
	// returned before res arrived on ch.
	u := &upstream{session: res.cs, inbound: in, splitter: splitter, pid: cmd.Process.Pid, done: make(chan struct{}), release: cancel}
	go u.await()
	return u, nil
}

// startedTransport records when the command has been started, so the connect
// timeout path can kill the process only after Start wrote cmd.Process on the
// connect goroutine, and hands the connection it started to countingConn.
type startedTransport struct {
	inner   *mcp.CommandTransport
	started chan struct{}
	inbound *inbound
}

func (t *startedTransport) Connect(ctx context.Context) (mcp.Connection, error) {
	conn, err := t.inner.Connect(ctx)
	close(t.started)
	if err != nil {
		return conn, err
	}
	return &countingConn{Connection: conn, inbound: t.inbound}, nil
}

// await records how the connection ended, drains any trailing partial stderr
// line, and only then marks the upstream as done. By then the stderr copier
// has exited as well: cmd.Wait, which the SDK's close sequence awaits, has
// returned, its WaitDelay bounding the wait should a grandchild hold the
// pipe, and it closes the pipe's mt end.
func (u *upstream) await() {
	err := u.session.Wait()
	u.release()
	u.mu.Lock()
	u.waitErr = err
	u.mu.Unlock()
	u.splitter.flushPartial()
	close(u.done)
}

// lineSplitter splits an upstream's stderr into lines and hands each
// non-blank one to sink without its trailing whitespace, a CRLF's carriage
// return included. A blank line carries nothing a record could be read for;
// the leading whitespace stays, being part of the message, a stack trace's
// or pretty-printed JSON's. The slice sink receives is valid only during the
// call. Its Write is called by the single exec copy goroutine; flushPartial
// runs from await once the connection is over, which is after cmd.Wait
// returned and the copier exited, bounded by cmd.WaitDelay should a grandchild
// hold the pipe, so the two never overlap.
type lineSplitter struct {
	sink func(line []byte)
	pend []byte
}

func newLineSplitter(sink func(line []byte)) *lineSplitter {
	return &lineSplitter{sink: sink}
}

func (p *lineSplitter) Write(b []byte) (int, error) {
	p.pend = append(p.pend, b...)
	for {
		i := bytes.IndexByte(p.pend, '\n')
		if i < 0 {
			break
		}
		p.emit(p.pend[:i])
		p.pend = p.pend[i+1:]
	}
	return len(b), nil
}

func (p *lineSplitter) emit(line []byte) {
	blank := len(bytes.TrimSpace(line)) == 0
	if p.sink == nil || blank {
		return
	}
	p.sink(bytes.TrimRightFunc(line, unicode.IsSpace))
}

// flushPartial emits a line the upstream ended without a newline.
func (p *lineSplitter) flushPartial() {
	if len(p.pend) == 0 {
		return
	}
	p.emit(p.pend)
	p.pend = nil
}
