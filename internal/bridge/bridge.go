package bridge

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/atompi/mt/internal/config"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	defaultConnectTimeout = 60 * time.Second
	defaultSessionTimeout = time.Hour
	readHeaderTimeout     = 10 * time.Second
)

// shutdownTimeout bounds how long Serve waits for upstream processes to exit.
// It exceeds the SDK's close sequence (three waits of 5s each). A variable so
// tests can shorten it.
var shutdownTimeout = 20 * time.Second

// idleTimeout is the http.Server's IdleTimeout, for connections between
// requests. A variable so tests can shorten it.
var idleTimeout = 2 * time.Minute

// Options tunes a Bridge. A nil Logger means slog.Default(), a zero
// ConnectTimeout means 60s and a zero SessionTimeout means one hour.
type Options struct {
	Logger         *slog.Logger
	ConnectTimeout time.Duration
	SessionTimeout time.Duration
	// Ready runs once Serve has bound every address and before any bridge
	// serves, which is when the daemon tells its parent it is up.
	Ready func()
}

// Bridge exposes one stdio upstream over Streamable HTTP.
type Bridge struct {
	cfg    config.Bridge
	opts   Options
	logger *slog.Logger

	ln     net.Listener
	server *http.Server
	memo   *eraMemo

	// ctx is the bridge's lifetime context, set by Serve and the only context
	// upstream connections are ever bound to.
	ctx    context.Context
	cancel context.CancelFunc

	mu    sync.Mutex
	links map[*link]struct{}
	// shared is the stateless mode's one link, which serves every request;
	// stateful mode has none. Guarded by mu.
	shared *link
}

func New(cfg config.Bridge, opts *Options) (*Bridge, error) {
	var o Options
	if opts != nil {
		o = *opts
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.ConnectTimeout <= 0 {
		o.ConnectTimeout = defaultConnectTimeout
	}
	if o.SessionTimeout <= 0 {
		o.SessionTimeout = defaultSessionTimeout
	}
	b := &Bridge{cfg: cfg, opts: o, logger: o.Logger, memo: &eraMemo{}, links: make(map[*link]struct{})}

	sdkOpts := &mcp.StreamableHTTPOptions{Stateless: cfg.Stateless, Logger: b.sdkLogger()}
	if cfg.Stateless {
		// The spec makes a client closing its response stream a cancellation
		// of that request; the SDK leaves the propagation off by default.
		sdkOpts.PropagateRequestCancellation = true
	} else {
		sdkOpts.SessionTimeout = o.SessionTimeout
	}
	var h http.Handler = mcp.NewStreamableHTTPHandler(b.getServer, sdkOpts)
	if cfg.Stateless {
		h = withRequestContext(h)
	}
	if !cfg.Stateless {
		h = b.endCallsOnDelete(h)
	}
	h = http.NewCrossOriginProtection().Handler(h)
	if !cfg.Stateless {
		h = checkMode(h)
	}
	h = bearerAuth(cfg.Name, cfg.Token, o.Logger, h)
	mux := http.NewServeMux()
	mux.Handle(EndpointPath, h)
	// IdleTimeout applies to keep-alive connections between requests only; a
	// request stream in progress is an active connection, which it does not
	// touch. Without it an unauthenticated client could hold idle connections
	// open indefinitely.
	b.server = &http.Server{Handler: mux, ReadHeaderTimeout: readHeaderTimeout, IdleTimeout: idleTimeout}
	return b, nil
}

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

// Listen binds the configured address.
func (b *Bridge) Listen() error {
	ln, err := net.Listen("tcp", b.cfg.Listen)
	if err != nil {
		return fmt.Errorf("listen %s: %w", b.cfg.Listen, err)
	}
	b.ln = ln
	b.logger.Info("bridge listening", "component", "bridge", "bridge", b.cfg.Name, "addr", ln.Addr().String(), "stateless", b.cfg.Stateless)
	return nil
}

// sdkLogger is the logger mt hands the SDK, for its HTTP handler, the proxy
// servers and the upstream clients: the SDK's records below Warn, its
// session bookkeeping above all, come out at Debug, so they show with
// --debug and not otherwise, while everything from Warn up keeps its level.
// mt's own lines do not go through it and keep their levels.
func (b *Bridge) sdkLogger() *slog.Logger {
	return slog.New(demotingHandler{b.logger.Handler()})
}

// demotingHandler emits every record below Warn at Debug, through the
// handler it wraps.
type demotingHandler struct{ slog.Handler }

func (d demotingHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return d.Handler.Enabled(ctx, demoted(level))
}

func (d demotingHandler) Handle(ctx context.Context, r slog.Record) error {
	r.Level = demoted(r.Level)
	return d.Handler.Handle(ctx, r)
}

func (d demotingHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return demotingHandler{d.Handler.WithAttrs(attrs)}
}

func (d demotingHandler) WithGroup(name string) slog.Handler {
	return demotingHandler{d.Handler.WithGroup(name)}
}

// demoted maps a level below Warn to Debug and leaves the rest alone.
func demoted(level slog.Level) slog.Level {
	if level < slog.LevelWarn {
		return slog.LevelDebug
	}
	return level
}

// Addr returns the bound address, or "" before Listen.
func (b *Bridge) Addr() string {
	if b.ln == nil {
		return ""
	}
	return b.ln.Addr().String()
}

// Serve runs the HTTP server until ctx ends, then closes every downstream
// session and the shared upstream, waits for the upstream processes to exit
// and returns nil. If the HTTP server stops on its own first, Serve tears
// everything down the same way and returns the server's error.
func (b *Bridge) Serve(ctx context.Context) error {
	if b.ln == nil {
		return errors.New("bridge is not listening")
	}
	b.ctx, b.cancel = context.WithCancel(ctx)
	serveErr := make(chan error, 1)
	go func() { serveErr <- b.server.Serve(b.ln) }()
	var err error
	select {
	case <-b.ctx.Done():
	case err = <-serveErr:
	}
	// Ending the lifetime context first stops any upstream connect still in
	// flight, so the sessions below can close without waiting for it.
	b.cancel()
	b.shutdown()
	if err == nil {
		err = <-serveErr
	}
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// releaseListener closes the listener Listen bound when Serve will never run
// for this bridge, as Serve's own shutdown otherwise does. It has no effect
// before Listen.
func (b *Bridge) releaseListener() error {
	if b.ln == nil {
		return nil
	}
	err := b.ln.Close()
	b.ln = nil
	return err
}

func (b *Bridge) shutdown() {
	// The lock is held for the snapshot only. sharedLink holds it across a
	// whole connect, and Serve has already ended the lifetime context, so a
	// shared link is either in this snapshot or is never stored.
	b.mu.Lock()
	links := slices.Collect(maps.Keys(b.links))
	shared := b.shared
	b.mu.Unlock()

	var wg sync.WaitGroup
	for _, l := range links {
		wg.Go(l.reclaim)
	}
	if shared != nil {
		wg.Go(shared.release)
	}
	finished := make(chan struct{})
	go func() {
		wg.Wait()
		close(finished)
	}()
	select {
	case <-finished:
	case <-time.After(shutdownTimeout):
		b.logger.Warn("upstream processes did not exit in time", "component", "bridge", "bridge", b.cfg.Name, "timeout", shutdownTimeout)
	}
	if err := b.server.Close(); err != nil {
		b.logger.Warn("closing the HTTP server", "component", "bridge", "bridge", b.cfg.Name, "error", err)
	}
}

// getServer hands the SDK the proxy server for a request: the bridge's shared
// one in stateless mode, a fresh one for each new session otherwise.
func (b *Bridge) getServer(req *http.Request) *mcp.Server {
	if b.cfg.Stateless {
		// A failed connect is logged, with its cause, by sharedLink.
		l := b.sharedLink()
		if l == nil {
			return nil
		}
		return l.proxy()
	}
	l := newLink(b, nil)
	b.remember(l)
	go func() {
		<-req.Context().Done()
		l.abandon()
	}()
	return l.proxy()
}

// upstreamStderr records one line of an upstream's stderr as a warning. It
// is the sink every connect of this bridge's upstreams is given, so the
// lines come out wherever the bridge's log goes.
func (b *Bridge) upstreamStderr(line []byte) {
	b.logger.Warn("upstream stderr", "component", "bridge", "bridge", b.cfg.Name, "text", string(line))
}

// sharedLink returns the bridge's shared link, connecting its upstream and
// creating its proxy server first, and doing so again whenever the upstream
// has exited since; nil when the connect fails. The bridge's mutex is held
// across a connect, so concurrent requests start one upstream and not one
// each, and shutdown's snapshot never misses a link.
func (b *Bridge) sharedLink() *link {
	b.mu.Lock()
	defer b.mu.Unlock()
	if l := b.shared; l != nil {
		select {
		case <-l.upstream().Done():
			// Exited; a new link takes its place below.
		default:
			return l
		}
	}
	l := &link{b: b, done: make(chan struct{}), tokenPrefix: randomTokenPrefix(), shared: true}
	u, err := connectUpstream(b.ctx, b.cfg, nil, l.sharedClientOptions(), nil, b.memo, b.opts.ConnectTimeout, b.upstreamStderr)
	if err != nil {
		b.logger.Warn("upstream connect failed", "component", "bridge", "bridge", b.cfg.Name, "error", err)
		return nil
	}
	l.mountProxy(u.session.InitializeResult())
	l.setUpstream(u)
	b.shared = l
	go l.awaitUpstream(u)
	return l
}

func (b *Bridge) remember(l *link) {
	b.mu.Lock()
	b.links[l] = struct{}{}
	b.mu.Unlock()
}

func (b *Bridge) forget(l *link) {
	b.mu.Lock()
	delete(b.links, l)
	b.mu.Unlock()
}

// sessionIDHeader is the header the SDK keys stateful sessions by; the SDK's
// constant is unexported.
const sessionIDHeader = "Mcp-Session-Id"

// linkForSession returns the registered link serving the downstream session
// with the given ID, or nil when none does.
func (b *Bridge) linkForSession(id string) *link {
	b.mu.Lock()
	defer b.mu.Unlock()
	for l := range b.links {
		if l.sessionID() == id {
			return l
		}
	}
	return nil
}

// endCallsOnDelete cancels the in-flight calls of the link serving the
// session a DELETE addresses, before the SDK's own handling closes that
// session: the close drains in-flight handlers first, and a handler parked on
// an upstream call would hold the DELETE, and with it the session and its
// upstream process, until the call returned.
func (b *Bridge) endCallsOnDelete(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			if l := b.linkForSession(r.Header.Get(sessionIDHeader)); l != nil {
				l.endCalls()
			}
		}
		next.ServeHTTP(w, r)
	})
}

// Serve runs every configured bridge at once. It binds every address before
// any bridge serves, so a failing bind is reported, naming its bridge, while
// nothing is up yet, and the listeners already bound are released. Options'
// Ready runs once at that point, every address bound and none serving yet.
// The bridges then serve together: ctx ending stops them all and Serve
// returns nil, while a bridge whose server stops on its own with an error
// cancels the rest through their context, and the first such error is
// returned once every bridge has returned.
func Serve(ctx context.Context, cfgs []config.Bridge, opts *Options) error {
	bridges := make([]*Bridge, 0, len(cfgs))
	for _, cfg := range cfgs {
		b, err := New(cfg, opts)
		if err != nil {
			releaseListeners(bridges)
			return fmt.Errorf("bridge %s: %w", cfg.Name, err)
		}
		bridges = append(bridges, b)
	}
	for _, b := range bridges {
		if err := b.Listen(); err != nil {
			err = fmt.Errorf("bridge %s: %w", b.cfg.Name, err)
			releaseListeners(bridges)
			return err
		}
	}
	if opts != nil && opts.Ready != nil {
		opts.Ready()
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	errs := make(chan error, len(bridges))
	var wg sync.WaitGroup
	for _, b := range bridges {
		wg.Go(func() {
			if err := b.Serve(runCtx); err != nil {
				errs <- err
				cancel()
			}
		})
	}
	// A ctx end makes each bridge return nil, and a bridge error cancels
	// runCtx so the rest return too; either way every bridge is awaited.
	wg.Wait()
	select {
	case err := <-errs:
		return err
	default:
		return nil
	}
}

// releaseListeners releases the listeners of bridges already bound, so a
// later failure leaves no address behind.
func releaseListeners(bridges []*Bridge) {
	for _, b := range bridges {
		_ = b.releaseListener()
	}
}
