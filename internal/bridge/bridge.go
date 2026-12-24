package bridge

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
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
	// shutdownTimeout bounds how long Serve waits for upstream processes to
	// exit. It exceeds the SDK's close sequence (three waits of 5s each).
	shutdownTimeout = 20 * time.Second
)

// Options tunes a Bridge. A nil Logger means slog.Default(), a nil Stderr
// means os.Stderr, a zero ConnectTimeout means 60s and a zero
// SessionTimeout means one hour.
type Options struct {
	Logger         *slog.Logger
	Stderr         io.Writer
	ConnectTimeout time.Duration
	SessionTimeout time.Duration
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
}

func New(cfg config.Bridge, opts *Options) (*Bridge, error) {
	var o Options
	if opts != nil {
		o = *opts
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.Stderr == nil {
		o.Stderr = os.Stderr
	}
	if o.ConnectTimeout <= 0 {
		o.ConnectTimeout = defaultConnectTimeout
	}
	if o.SessionTimeout <= 0 {
		o.SessionTimeout = defaultSessionTimeout
	}
	b := &Bridge{cfg: cfg, opts: o, logger: o.Logger, memo: &eraMemo{}, links: make(map[*link]struct{})}

	sdkOpts := &mcp.StreamableHTTPOptions{Stateless: cfg.Stateless, Logger: o.Logger}
	if !cfg.Stateless {
		sdkOpts.SessionTimeout = o.SessionTimeout
	}
	var h http.Handler = mcp.NewStreamableHTTPHandler(b.getServer, sdkOpts)
	h = http.NewCrossOriginProtection().Handler(h)
	h = checkMode(cfg.Stateless, h)
	h = bearerAuth(cfg.Token, o.Logger, h)
	mux := http.NewServeMux()
	mux.Handle(EndpointPath, h)
	b.server = &http.Server{Handler: mux, ReadHeaderTimeout: readHeaderTimeout}
	return b, nil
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

// Addr returns the bound address, or "" before Listen.
func (b *Bridge) Addr() string {
	if b.ln == nil {
		return ""
	}
	return b.ln.Addr().String()
}

// Serve runs the HTTP server until ctx ends, then closes every downstream
// session, waits for their upstream processes to exit and returns nil. If the
// HTTP server stops on its own first, Serve tears everything down the same
// way and returns the server's error.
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

func (b *Bridge) shutdown() {
	b.mu.Lock()
	links := slices.Collect(maps.Keys(b.links))
	b.mu.Unlock()

	var wg sync.WaitGroup
	for _, l := range links {
		wg.Go(l.reclaim)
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

// getServer hands the SDK a fresh proxy server for each new session.
func (b *Bridge) getServer(req *http.Request) *mcp.Server {
	if b.cfg.Stateless {
		return nil
	}
	l := newLink(b, nil)
	b.remember(l)
	go func() {
		<-req.Context().Done()
		l.abandon()
	}()
	return l.server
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
