package bridge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	methodInitialize = "initialize"
	methodListTools  = "tools/list"
	methodCallTool   = "tools/call"
)

// link is one proxy server together with the downstream session it serves
// and that session's stdio upstream.
type link struct {
	b      *Bridge
	server *mcp.Server

	mu   sync.Mutex
	down *mcp.ServerSession
	up   *upstream
	pid  int

	// initMu serializes initialize handling, so a client that sends it twice
	// can never start two upstreams.
	initMu     sync.Mutex
	finishOnce sync.Once
	done       chan struct{}
}

// newLink creates a proxy server whose identity is the upstream's once an
// upstream exists; identity nil selects placeholders that advertise nothing.
func newLink(b *Bridge, identity *mcp.InitializeResult) *link {
	impl := &mcp.Implementation{Name: upstreamClientName, Version: upstreamClientVersion}
	caps := &mcp.ServerCapabilities{}
	var instructions string
	if identity != nil {
		if identity.ServerInfo != nil {
			impl = identity.ServerInfo
		}
		if identity.Capabilities != nil {
			caps = identity.Capabilities
		}
		instructions = identity.Instructions
	}
	srv := mcp.NewServer(impl, &mcp.ServerOptions{Instructions: instructions, Capabilities: caps, Logger: b.logger})
	l := &link{b: b, server: srv, done: make(chan struct{})}
	srv.AddReceivingMiddleware(l.middleware)
	return l
}

// setUpstream binds the upstream this link relays to.
func (l *link) setUpstream(u *upstream) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.up = u
	l.pid = u.PID()
}

func (l *link) upstream() *upstream {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.up
}

// upstreamPID is the pid recorded when the upstream was bound, so the start
// and exit log lines always agree even if the process dies in between.
func (l *link) upstreamPID() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.pid
}

func (l *link) middleware(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		ss, _ := req.GetSession().(*mcp.ServerSession)
		if ss != nil {
			l.adopt(ss)
		}
		l.logRequest(ss, method, req.GetParams())
		switch method {
		case methodInitialize:
			return l.initialize(ctx, next, req)
		case methodListTools, methodCallTool:
			return l.forward(ctx, next, method, req)
		}
		return next(ctx, method, req)
	}
}

// adopt binds the link to its downstream session and starts watching it, so
// the link is reclaimed whenever the session ends, whether or not initialize
// ever arrived.
func (l *link) adopt(ss *mcp.ServerSession) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.down != nil {
		return
	}
	l.down = ss
	l.b.remember(l)
	go l.awaitDownstream(ss)
}

// abandon forgets a link whose creating request ended before the SDK ever
// dispatched a message from it, as happens for a request it rejects before
// dispatch.
func (l *link) abandon() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.down == nil {
		l.b.forget(l)
	}
}

func (l *link) awaitDownstream(ss *mcp.ServerSession) {
	_ = ss.Wait()
	l.finish()
}

func (l *link) awaitUpstream(u *upstream) {
	<-u.Done()
	l.finish()
}

// finish closes whichever side is still open, logs the upstream's exit and
// unregisters the link. It runs at most once per link, and the link stays
// registered until its upstream has actually exited, so Serve's shutdown
// waits for a teardown that is already under way.
func (l *link) finish() {
	l.finishOnce.Do(func() {
		l.mu.Lock()
		down, up, pid := l.down, l.up, l.pid
		l.mu.Unlock()
		if down != nil {
			_ = down.Close()
		}
		if up != nil {
			up.Close()
			<-up.Done()
			// A nil wait error means the bridge closed the upstream; anything
			// else is how the process ended on its own.
			reason, err := "closed", up.Err()
			if err != nil {
				reason = "error"
			}
			attrs := []any{"component", "bridge", "bridge", l.b.cfg.Name, "pid", pid, "reason", reason}
			if err != nil {
				attrs = append(attrs, "error", err)
			}
			l.b.logger.Info("upstream process exited", attrs...)
		}
		l.b.forget(l)
		close(l.done)
	})
}

// reclaim ends the downstream session and waits for the upstream to be
// closed. A link that never got a session has nothing to reclaim.
func (l *link) reclaim() {
	l.mu.Lock()
	down := l.down
	l.mu.Unlock()
	if down == nil {
		return
	}
	_ = down.Close()
	<-l.done
}

// initialize connects the upstream on the first initialize, lets the SDK
// produce its own result and mirrors the upstream's identity into it.
func (l *link) initialize(ctx context.Context, next mcp.MethodHandler, req mcp.Request) (mcp.Result, error) {
	l.initMu.Lock()
	defer l.initMu.Unlock()
	if l.upstream() != nil {
		return next(ctx, methodInitialize, req)
	}
	params, ok := req.GetParams().(*mcp.InitializeParams)
	if !ok || params == nil {
		return next(ctx, methodInitialize, req)
	}
	u, err := connectUpstream(l.b.ctx, l.b.cfg, clientIdentity(params), upstreamClientOptionsFor(params), l.b.memo, l.b.opts.ConnectTimeout, l.b.opts.Stderr)
	if err != nil {
		l.b.logger.Warn("upstream connect failed", "component", "bridge", "bridge", l.b.cfg.Name, "error", err)
		return nil, err
	}
	// A request the SDK cancelled must not leave the upstream it connected
	// behind.
	if err := ctx.Err(); err != nil {
		u.Close()
		return nil, err
	}
	res, err := next(ctx, methodInitialize, req)
	if err != nil {
		u.Close()
		return nil, err
	}
	l.setUpstream(u)
	l.b.logger.Info("upstream process started", "component", "bridge", "bridge", l.b.cfg.Name, "pid", l.upstreamPID())
	go l.awaitUpstream(u)
	if ir, ok := res.(*mcp.InitializeResult); ok {
		return mirrorInitialize(ir, u.session.InitializeResult()), nil
	}
	return res, nil
}

func (l *link) forward(ctx context.Context, next mcp.MethodHandler, method string, req mcp.Request) (mcp.Result, error) {
	u := l.upstream()
	if u == nil {
		return nil, &jsonrpc.Error{
			Code:    jsonrpc.CodeInvalidRequest,
			Message: fmt.Sprintf("no upstream for this session: initialize must succeed before %s", method),
		}
	}
	switch p := req.GetParams().(type) {
	case *mcp.CallToolParamsRaw:
		return u.session.CallTool(ctx, callToolParams(p))
	case *mcp.ListToolsParams:
		return u.session.ListTools(ctx, listToolsParams(p))
	}
	return next(ctx, method, req)
}

func (l *link) logRequest(ss *mcp.ServerSession, method string, params mcp.Params) {
	attrs := []any{"component", "bridge", "bridge", l.b.cfg.Name, "method", method}
	if ss != nil {
		attrs = append(attrs, "session", ss.ID())
	}
	if p, ok := params.(*mcp.CallToolParamsRaw); ok && p != nil {
		attrs = append(attrs, "name", p.Name)
	}
	l.b.logger.Debug("request", attrs...)
}

// clientIdentity is what the upstream client calls itself: the downstream
// client's identity, or mt's own when the client gave none.
func clientIdentity(p *mcp.InitializeParams) *mcp.Implementation {
	if p.ClientInfo != nil {
		return p.ClientInfo
	}
	return &mcp.Implementation{Name: upstreamClientName, Version: upstreamClientVersion}
}

// upstreamClientOptionsFor maps the downstream client's declared
// capabilities onto the upstream client's. A handler is set only when the
// downstream declared the matching capability, because the SDK advertises
// every capability that has a handler.
func upstreamClientOptionsFor(p *mcp.InitializeParams) *mcp.ClientOptions {
	caps := &mcp.ClientCapabilities{}
	if c := p.Capabilities; c != nil {
		caps.Experimental = c.Experimental
		caps.Extensions = c.Extensions
		caps.RootsV2 = c.RootsV2
		caps.Sampling = c.Sampling
		caps.Elicitation = c.Elicitation
	}
	opts := &mcp.ClientOptions{Capabilities: caps}
	if caps.Elicitation != nil {
		opts.ElicitationHandler = refuseElicitation
	}
	if caps.Sampling != nil {
		opts.CreateMessageHandler = refuseSampling
	}
	return opts
}

func refuseElicitation(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
	return nil, errors.New("mt does not forward elicitation yet")
}

func refuseSampling(context.Context, *mcp.CreateMessageRequest) (*mcp.CreateMessageResult, error) {
	return nil, errors.New("mt does not forward sampling yet")
}

// mirrorInitialize replaces the proxy's placeholder identity in res with the
// upstream's, leaving the negotiated protocol version alone.
func mirrorInitialize(res, up *mcp.InitializeResult) *mcp.InitializeResult {
	if up == nil {
		return res
	}
	out := *res
	out.Capabilities = up.Capabilities
	out.Instructions = up.Instructions
	if up.ServerInfo != nil {
		out.ServerInfo = up.ServerInfo
	}
	return &out
}

func listToolsParams(p *mcp.ListToolsParams) *mcp.ListToolsParams {
	q := &mcp.ListToolsParams{}
	if p != nil {
		*q = *p
		q.SetMeta(forwardedMeta(p))
	}
	return q
}

// callToolParams converts the raw server-side params into the typed params
// the client sends. Absent or null arguments stay nil, which the SDK sends
// as an empty object.
func callToolParams(p *mcp.CallToolParamsRaw) *mcp.CallToolParams {
	q := &mcp.CallToolParams{}
	if p != nil {
		q.Name = p.Name
		q.InputResponses = p.InputResponses
		q.RequestState = p.RequestState
		if args := bytes.TrimSpace(p.Arguments); len(args) > 0 && !bytes.Equal(args, []byte("null")) {
			q.Arguments = p.Arguments
		}
		q.SetMeta(forwardedMeta(p))
	}
	return q
}

// forwardedMeta copies a request's _meta without the protocol version the SDK
// injects for the upstream leg.
func forwardedMeta(p mcp.Params) map[string]any {
	m := p.GetMeta()
	if m == nil {
		return nil
	}
	m = maps.Clone(m)
	delete(m, mcp.MetaKeyProtocolVersion)
	return m
}
