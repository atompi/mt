package bridge

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"reflect"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	methodInitialize            = "initialize"
	methodDiscover              = "server/discover"
	methodListPrompts           = "prompts/list"
	methodGetPrompt             = "prompts/get"
	methodListTools             = "tools/list"
	methodCallTool              = "tools/call"
	methodListResources         = "resources/list"
	methodListResourceTemplates = "resources/templates/list"
	methodReadResource          = "resources/read"
	methodComplete              = "completion/complete"
	methodPing                  = "ping"
	methodSetLoggingLevel       = "logging/setLevel"

	// progressTokenKey is the _meta key that carries a progress token; the
	// SDK keeps its constant unexported.
	progressTokenKey = "progressToken"

	// tokenPrefixBytes is how much randomness a link's progress token
	// prefix carries.
	tokenPrefixBytes = 16

	// retiredTokenLimit bounds how many retired progress tokens a link keeps
	// for notifications the SDK routes only after their call returned; the
	// SDK's handler goroutine lags the read loop that retires a response by
	// microseconds, not by hundreds of calls.
	retiredTokenLimit = 256

	// maxInputRounds bounds the rounds one downstream request may make
	// through an upstream that keeps asking for input; it is the SDK's own
	// limit for the loop it runs.
	maxInputRounds = 10
)

// errBusy answers a result that reports input required but carries neither
// requests nor a state: the upstream is shedding load, and a legacy client
// could act on the error, not on the result.
var errBusy = errors.New("the server is busy, retry later")

// errSessionEnded answers an initialize whose session ended while its
// upstream was connecting: there is nobody left to serve the result to.
var errSessionEnded = errors.New("the session ended while the upstream was connecting")

// tokenEntry remembers the downstream side of a progress token the proxy
// minted: the original token, the session to notify and the context the
// request runs under. A retired entry keeps everything but ctx, so that a
// notification the SDK routes only after the call returned is still mapped
// back to the client's own token.
type tokenEntry struct {
	orig any
	down *mcp.ServerSession
	ctx  context.Context
}

// link is one proxy server together with the downstream session it serves
// and that session's stdio upstream. A stateless bridge's shared link is the
// exception that serves every request: it adopts no session, and the bridge
// owns it.
type link struct {
	b *Bridge

	// server is the proxy server downstream connects to; guarded by mu,
	// because a shared link's is created once its upstream is connected,
	// by which time the upstream client's handlers on the link can be
	// running. Read through proxy.
	server *mcp.Server

	// shared reports that the link is the bridge's shared one, serving every
	// request under the session the request arrived on rather than adopting
	// a session of its own. Set at construction.
	shared bool

	// tokenPrefix makes the progress tokens this link mints unguessable, so
	// that a downstream client cannot name one of them on a request the proxy
	// does not mint for. It is empty when the prefix could not be generated,
	// and then no token is minted. Set once by newLink.
	tokenPrefix string

	mu   sync.Mutex
	down *mcp.ServerSession
	sid  string
	up   *upstream
	// pid is the upstream's pid as recorded at binding, so the start and
	// exit lines agree even if the process died in between.
	pid int
	// finished is set by finish, under the same snapshot of the other
	// fields, after which setUpstream refuses an upstream.
	finished bool

	// calls holds the cancel of every call the link has in flight on either
	// side, toward the upstream and toward the downstream, and ending is set
	// once the link started ending, after which every new call starts
	// cancelled; both guarded by mu.
	calls  map[*inFlightCall]struct{}
	ending bool

	// tokens maps the proxy progress tokens in flight to their downstream
	// side, retired lists the released ones whose entry lingers, oldest
	// first, and tokenSeq mints them; all guarded by mu.
	tokens   map[string]tokenEntry
	retired  []string
	tokenSeq int

	// subs counts, per resource URI, the downstream listens that want the
	// shared upstream's updates, so that the upstream is subscribed on a
	// URI's first listen and unsubscribed on its last. subMu guards it and
	// is held across the upstream calls, so a subscribe and an unsubscribe
	// of one URI never interleave.
	subMu sync.Mutex
	subs  map[string]int

	// initMu serializes initialize handling, so a client that sends it twice
	// can never start two upstreams.
	initMu     sync.Mutex
	finishOnce sync.Once
	done       chan struct{}
}

// inFlightCall is the registration of one call a link has in flight.
type inFlightCall struct {
	cancel context.CancelFunc
}

// newLink creates a proxy server whose identity is the upstream's once an
// upstream exists; identity nil selects placeholders that advertise nothing.
func newLink(b *Bridge, identity *mcp.InitializeResult) *link {
	l := &link{b: b, done: make(chan struct{}), tokenPrefix: randomTokenPrefix()}
	l.mountProxy(identity)
	return l
}

// mountProxy creates the link's proxy server, with identity as newLink
// describes it, wired to the link's subscription handlers and forwarding
// middleware. A shared link calls it only once its upstream is connected,
// since its identity is the upstream's, though its handlers needed the link
// before that; they can therefore run before the proxy exists, and the ones
// that need it drop what arrives until then.
func (l *link) mountProxy(identity *mcp.InitializeResult) {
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
	server := mcp.NewServer(impl, &mcp.ServerOptions{
		Instructions:       instructions,
		Capabilities:       caps,
		Logger:             l.b.sdkLogger(),
		SubscribeHandler:   l.subscribe,
		UnsubscribeHandler: l.unsubscribe,
	})
	server.AddReceivingMiddleware(l.middleware)
	l.mu.Lock()
	defer l.mu.Unlock()
	l.server = server
}

// proxy returns the link's proxy server, or nil while a shared link's is
// still to be mounted, a window only the upstream client's handlers run in;
// every other caller runs from the proxy or after sharedLink has stored the
// link, both of which mean the server exists.
func (l *link) proxy() *mcp.Server {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.server
}

// randomTokenPrefix returns tokenPrefixBytes random bytes in hex, or "" when
// the system's entropy source failed.
func randomTokenPrefix() string {
	b := make([]byte, tokenPrefixBytes)
	if _, err := io.ReadFull(rand.Reader, b); err != nil {
		return ""
	}
	return hex.EncodeToString(b)
}

// setUpstream binds the upstream this link relays to and logs its start,
// reporting false without binding or logging when the link has finished
// instead: the session can end while the upstream is connecting, and an
// upstream bound then would be tracked by nobody and never closed. The start
// is logged under the same lock as the binding, so it can never come after
// the exit line finish logs for the same upstream.
func (l *link) setUpstream(u *upstream) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.finished {
		return false
	}
	l.up = u
	l.pid = u.PID()
	l.b.logger.Info("upstream process started", "component", "bridge", "bridge", l.b.cfg.Name, "pid", l.pid)
	return true
}

func (l *link) upstream() *upstream {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.up
}

// sessionID is the ID of the downstream session the link adopted, or "".
func (l *link) sessionID() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.sid
}

// callContext derives from ctx the context of one call the link makes on
// either side, registered so that ending the link cancels it; the returned
// function drops the registration and cancels the context once the call
// returned. A link that is already ending hands out a cancelled context, so
// no call outlives the link by starting after its teardown.
func (l *link) callContext(ctx context.Context) (context.Context, func()) {
	callCtx, cancel := context.WithCancel(ctx)
	c := &inFlightCall{cancel: cancel}
	l.mu.Lock()
	if l.ending {
		cancel()
	} else {
		if l.calls == nil {
			l.calls = make(map[*inFlightCall]struct{})
		}
		l.calls[c] = struct{}{}
	}
	l.mu.Unlock()
	return callCtx, func() {
		cancel()
		l.mu.Lock()
		delete(l.calls, c)
		l.mu.Unlock()
	}
}

// endCalls cancels every call the link has in flight and makes every later
// one start cancelled. The SDK's Close drains in-flight handlers before it
// closes anything, and a forwarded call parks its handler until the upstream
// answers, while an upstream's request parks its handler until the
// downstream does; at a teardown neither side may be left answering, and the
// two can even wait on each other. Cancelling is what lets every handler
// return, whereupon the SDK's close sequence runs and terminates the
// upstream process.
func (l *link) endCalls() {
	l.mu.Lock()
	l.ending = true
	calls := l.calls
	l.calls = nil
	l.mu.Unlock()
	for c := range calls {
		c.cancel()
	}
}

func (l *link) middleware(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		ss, _ := req.GetSession().(*mcp.ServerSession)
		// The SDK closes a stateless request's session once the handler
		// returns, so a shared link that adopted one would end with the
		// first request; it serves each request under the session that
		// request came on instead.
		if ss != nil && !l.shared {
			l.adopt(ss)
		}
		l.logRequest(ss, method, req.GetParams())
		switch method {
		case methodInitialize:
			return l.initialize(ctx, next, req)
		case methodPing:
			return l.forwardPing(ctx, next, req)
		case methodSetLoggingLevel:
			return l.forwardSetLoggingLevel(ctx, next, req)
		case methodDiscover, methodListTools, methodCallTool, methodListPrompts, methodGetPrompt,
			methodListResources, methodListResourceTemplates, methodReadResource, methodComplete:
			// A result returned from here skips the SDK's own handlers, so
			// what they would have filled in has to be done here.
			res, err := l.relay(ctx, next, method, req)
			return ownRelayedResult(res), err
		}
		return next(ctx, method, req)
	}
}

// relay forwards one request to the upstream, asking the proxy itself only
// where there is nothing to ask: server/discover with no modern upstream.
func (l *link) relay(ctx context.Context, next mcp.MethodHandler, method string, req mcp.Request) (mcp.Result, error) {
	if method == methodDiscover {
		return l.discover(ctx, next, req)
	}
	return l.forward(ctx, next, method, req)
}

// defaultCacheScope is what the protocol takes an absent cache scope to
// mean. The field is required on the wire, so an absent one is sent as this.
const defaultCacheScope = "public"

// ownRelayedResult returns this request's own copy of a relayed result that
// carries the protocol's cache fields, with the default cache scope filled
// in where the upstream left it out, as one written against another SDK
// does. The SDK's own handlers do this before they answer; a result returned
// from the middleware skips them, and the empty value would reach a modern
// client, which rejects it. A scope the upstream set is kept.
//
// The copy is made whether or not the scope needed filling in. On a modern
// upstream leg that set a TTL, the SDK client hands one cached result to
// every request, and the SDK writes to a result after the middleware returns
// it, so the upstream's object must not be the one that goes on. A result of
// any other type, or none, is returned as it is.
func ownRelayedResult(res mcp.Result) mcp.Result {
	switch r := res.(type) {
	case *mcp.DiscoverResult:
		if r == nil {
			break
		}
		c := *r
		defaultCacheScopeIfUnset(&c.Cacheable)
		return &c
	case *mcp.ListToolsResult:
		if r == nil {
			break
		}
		c := *r
		defaultCacheScopeIfUnset(&c.Cacheable)
		return &c
	case *mcp.ListPromptsResult:
		if r == nil {
			break
		}
		c := *r
		defaultCacheScopeIfUnset(&c.Cacheable)
		return &c
	case *mcp.ListResourcesResult:
		if r == nil {
			break
		}
		c := *r
		defaultCacheScopeIfUnset(&c.Cacheable)
		return &c
	case *mcp.ListResourceTemplatesResult:
		if r == nil {
			break
		}
		c := *r
		defaultCacheScopeIfUnset(&c.Cacheable)
		return &c
	case *mcp.ReadResourceResult:
		if r == nil {
			break
		}
		c := *r
		defaultCacheScopeIfUnset(&c.Cacheable)
		return &c
	}
	return res
}

func defaultCacheScopeIfUnset(c *mcp.Cacheable) {
	if c.CacheScope == "" {
		c.CacheScope = defaultCacheScope
	}
}

// adopt binds the link to its downstream session and starts watching it, so
// the link is reclaimed whenever the session ends, whether or not initialize
// ever arrived. It takes the bridge's mutex before the link's, the order
// sharedLink takes too, so the two are never taken in opposite orders.
func (l *link) adopt(ss *mcp.ServerSession) {
	l.b.mu.Lock()
	defer l.b.mu.Unlock()
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.down != nil {
		return
	}
	l.down, l.sid = ss, ss.ID()
	l.b.links[l] = struct{}{}
	go l.awaitDownstream(ss)
}

// abandon forgets a link whose creating request ended before the SDK ever
// dispatched a message from it, as happens for a request it rejects before
// dispatch. The check and the forgetting are one step, under the same lock
// order as adopt, so a link adopted just as its request ends is not
// forgotten while live.
func (l *link) abandon() {
	l.b.mu.Lock()
	defer l.b.mu.Unlock()
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.down == nil {
		delete(l.b.links, l)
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
// waits for a teardown that is already under way. The shared link's
// downstream is every session of its proxy server rather than one, and is
// closed once the exit is logged: those sessions sit on listen streams an
// exited upstream will never speak on again, and closed, their clients can
// listen again, against the link rebuilt in its place.
func (l *link) finish() {
	l.finishOnce.Do(func() {
		// First, before anything is closed: a handler still parked on a call
		// would hold the downstream Close below, and any late starter must
		// not park on the upstream about to be closed.
		l.endCalls()
		l.mu.Lock()
		l.finished = true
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
		if l.shared {
			for ss := range l.proxy().Sessions() {
				_ = ss.Close()
			}
		}
		l.b.forget(l)
		close(l.done)
	})
}

// reclaim ends the downstream session and waits for the upstream to be
// closed. A link that never got a session has nothing to reclaim. The link's
// calls are cancelled first: the session's Close drains in-flight handlers,
// and a forwarded call parks its handler until the upstream answers.
func (l *link) reclaim() {
	l.endCalls()
	l.mu.Lock()
	down := l.down
	l.mu.Unlock()
	if down == nil {
		return
	}
	_ = down.Close()
	<-l.done
}

// release ends the shared link, which no session ever ends: its upstream is
// closed directly, and the link is awaited the way reclaim awaits a session
// link's, since finish runs from the upstream's exit. The link's calls are
// cancelled first, as an upstream Close waits for its connection to go idle,
// and a forwarded call is an outgoing request only a response retires.
func (l *link) release() {
	l.endCalls()
	l.upstream().Close()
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
	u, err := connectUpstream(l.b.ctx, l.b.cfg, clientIdentity(params), l.upstreamClientOptionsFor(params), l.relayRootsList, l.b.memo, l.b.opts.ConnectTimeout, l.b.upstreamStderr)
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
	// The session may have ended while the request ran; the upstream is
	// closed here rather than bound to a link nobody tracks any more.
	if !l.setUpstream(u) {
		u.Close()
		return nil, errSessionEnded
	}
	go l.awaitUpstream(u)
	if ir, ok := res.(*mcp.InitializeResult); ok {
		return mirrorInitialize(ir, u.session.InitializeResult()), nil
	}
	return res, nil
}

// discover answers server/discover from the proxy itself unless a modern
// upstream is connected to ask instead: with no upstream there is nothing to
// ask, and a legacy upstream rejects the method without a round trip.
func (l *link) discover(ctx context.Context, next mcp.MethodHandler, req mcp.Request) (mcp.Result, error) {
	u := l.upstream()
	if u == nil || u.Legacy() {
		return next(ctx, methodDiscover, req)
	}
	ctx, done := l.callContext(ctx)
	defer done()
	return u.session.Discover(ctx, discoverParams(req.GetParams().(*mcp.DiscoverParams)))
}

// forwardPing relays ping to a legacy upstream for its effect and returns the
// SDK's own answer, because the result type is unexported. A modern upstream
// rejects ping without a round trip, and a missing upstream has nothing to
// answer, so both fall through to next.
func (l *link) forwardPing(ctx context.Context, next mcp.MethodHandler, req mcp.Request) (mcp.Result, error) {
	if u := l.upstream(); u != nil && u.Legacy() {
		ctx, done := l.callContext(ctx)
		err := u.session.Ping(ctx, pingParams(req.GetParams().(*mcp.PingParams)))
		done()
		if err != nil {
			return nil, err
		}
	}
	return next(ctx, methodPing, req)
}

// forwardSetLoggingLevel relays logging/setLevel to a legacy upstream and
// returns the SDK's own answer, because the result type is unexported. A
// modern upstream has no logging feature, and a missing upstream has nothing
// to tell, so both fall through to next.
func (l *link) forwardSetLoggingLevel(ctx context.Context, next mcp.MethodHandler, req mcp.Request) (mcp.Result, error) {
	if u := l.upstream(); u != nil && u.Legacy() {
		ctx, done := l.callContext(ctx)
		err := u.session.SetLoggingLevel(ctx, setLoggingLevelParams(req.GetParams().(*mcp.SetLoggingLevelParams)))
		done()
		if err != nil {
			return nil, err
		}
	}
	return next(ctx, methodSetLoggingLevel, req)
}

// forward relays a request to the upstream, under a context ending with the
// link. The methods that may come back asking for input go through relayMRTR,
// so the token an upstream's progress notifications quote stays registered
// for every round, and the barrier before the response runs once, before the
// final result goes downstream.
func (l *link) forward(ctx context.Context, next mcp.MethodHandler, method string, req mcp.Request) (mcp.Result, error) {
	u := l.upstream()
	if u == nil {
		return nil, errNoUpstream(method)
	}
	// Every round, upstream and downstream alike, runs under callCtx: the
	// relayMRTR loop hands it to the calls that fulfil input requests too.
	callCtx, done := l.callContext(requestContext(ctx))
	defer done()
	ss, _ := req.GetSession().(*mcp.ServerSession)
	switch p := req.GetParams().(type) {
	case *mcp.CallToolParamsRaw:
		q := callToolParams(p)
		release := l.swapProgressToken(u, ss, ctx, q)
		defer release()
		return l.relayMRTR(callCtx, ss, q.InputResponses, q.RequestState, func(responses mcp.InputResponseMap, state string) (mcp.Result, error) {
			q.InputResponses, q.RequestState = responses, state
			return u.session.CallTool(callCtx, q)
		})
	case *mcp.ListToolsParams:
		return u.session.ListTools(callCtx, listToolsParams(p))
	case *mcp.ListPromptsParams:
		return u.session.ListPrompts(callCtx, listPromptsParams(p))
	case *mcp.GetPromptParams:
		q := getPromptParams(p)
		release := l.swapProgressToken(u, ss, ctx, q)
		defer release()
		return l.relayMRTR(callCtx, ss, q.InputResponses, q.RequestState, func(responses mcp.InputResponseMap, state string) (mcp.Result, error) {
			q.InputResponses, q.RequestState = responses, state
			return u.session.GetPrompt(callCtx, q)
		})
	case *mcp.ListResourcesParams:
		return u.session.ListResources(callCtx, listResourcesParams(p))
	case *mcp.ListResourceTemplatesParams:
		return u.session.ListResourceTemplates(callCtx, listResourceTemplatesParams(p))
	case *mcp.ReadResourceParams:
		q := readResourceParams(p)
		release := l.swapProgressToken(u, ss, ctx, q)
		defer release()
		return l.relayMRTR(callCtx, ss, q.InputResponses, q.RequestState, func(responses mcp.InputResponseMap, state string) (mcp.Result, error) {
			q.InputResponses, q.RequestState = responses, state
			return u.session.ReadResource(callCtx, q)
		})
	case *mcp.CompleteParams:
		return u.session.Complete(callCtx, completeParams(p))
	}
	return next(ctx, method, req)
}

// relayMRTR runs a multi round-trip call on behalf of a legacy downstream
// session, which cannot fulfil an input-required result itself; the SDK's
// own loop for such clients sits inside the proxy's middleware and never
// sees a forwarded result. The first round is the downstream's own request,
// carrying the inputResponses and requestState it arrived with, which is
// what a client's own retry arrives with; every later round carries what the
// one before asked for and got. A result that asks for no input is final,
// and a modern downstream gets every result as it came and retries itself.
// A result that reports input required while carrying neither requests nor
// state is the upstream shedding load, which a legacy client can only be
// told by an error, as is reaching maxInputRounds. ss is the session the
// request came from, which is what decides for a shared link.
func (l *link) relayMRTR(ctx context.Context, ss *mcp.ServerSession, responses mcp.InputResponseMap, state string, call func(responses mcp.InputResponseMap, state string) (mcp.Result, error)) (mcp.Result, error) {
	for round := 1; ; round++ {
		res, err := call(responses, state)
		if err != nil {
			return nil, err
		}
		ask, ok := inputRequired(res)
		if !ok {
			return res, nil
		}
		down, err := l.downstreamFor(ss)
		if err != nil {
			return nil, err
		}
		if downstreamIsModern(down) {
			return res, nil
		}
		if len(ask.requests) == 0 && ask.state == "" {
			return nil, errBusy
		}
		if round >= maxInputRounds {
			return nil, fmt.Errorf("multi-round-trip: exceeded maximum retries (%d)", maxInputRounds)
		}
		if responses, err = l.fulfilInputRequests(ctx, ask.requests); err != nil {
			return nil, err
		}
		state = ask.state
	}
}

// inputRequest is what an input-required result asks of the client.
type inputRequest struct {
	requests mcp.InputRequestMap
	state    string
}

// inputRequired returns what res asks of the client, and false for a result
// that is final or of a method that has no multi round trips. The three
// result types expose their requests and state only as fields, so they are
// told apart by type.
func inputRequired(res mcp.Result) (inputRequest, bool) {
	var ask inputRequest
	var needsInput bool
	switch r := res.(type) {
	case *mcp.CallToolResult:
		ask.requests, ask.state, needsInput = r.InputRequests, r.RequestState, r.NeedsInput()
	case *mcp.GetPromptResult:
		ask.requests, ask.state, needsInput = r.InputRequests, r.RequestState, r.NeedsInput()
	case *mcp.ReadResourceResult:
		ask.requests, ask.state, needsInput = r.InputRequests, r.RequestState, r.NeedsInput()
	default:
		return ask, false
	}
	if len(ask.requests) == 0 && ask.state == "" && !needsInput {
		return ask, false
	}
	return ask, true
}

// downstreamIsModern reports whether the downstream session speaks a protocol
// version whose clients fulfil input requests and retry themselves. The
// session's InitializeParams carry the version a legacy client asked for at
// initialize, or the one a modern client's requests declare in their _meta.
func downstreamIsModern(ss *mcp.ServerSession) bool {
	p := ss.InitializeParams()
	return p != nil && p.ProtocolVersion >= minProtocolVersion
}

// downstreamFor returns the session an input-required result is decided for
// when the request came from ss: a shared link serves every request under the
// session it arrived on and has adopted none, so that session is its
// downstream, while a session link's is the one it adopted.
func (l *link) downstreamFor(ss *mcp.ServerSession) (*mcp.ServerSession, error) {
	if l.shared {
		if ss == nil {
			return nil, errNoDownstream
		}
		return ss, nil
	}
	return l.downstream()
}

// fulfilInputRequests asks the downstream session to answer each of
// requests, one at a time rather than the way the SDK fulfils them,
// concurrently: a legacy session carries them all on the one stream of the
// request they complete.
func (l *link) fulfilInputRequests(ctx context.Context, requests mcp.InputRequestMap) (mcp.InputResponseMap, error) {
	down, err := l.downstream()
	if err != nil {
		return nil, err
	}
	responses := make(mcp.InputResponseMap, len(requests))
	for id, ir := range requests {
		resp, err := fulfilInputRequest(ctx, down, ir)
		if err != nil {
			return nil, fmt.Errorf("multi-round-trip: fulfilling input request %q: %w", id, err)
		}
		responses[id] = resp
	}
	return responses, nil
}

// fulfilInputRequest asks down to answer one input request with the
// server-to-client call its type names.
func fulfilInputRequest(ctx context.Context, down *mcp.ServerSession, ir mcp.InputRequest) (mcp.InputResponse, error) {
	switch p := ir.(type) {
	case *mcp.ElicitParams:
		return down.Elicit(ctx, p)
	case *mcp.CreateMessageParams:
		return down.CreateMessage(ctx, p)
	case *mcp.CreateMessageWithToolsParams:
		return down.CreateMessageWithTools(ctx, p)
	case *mcp.ListRootsParams:
		return down.ListRoots(ctx, p)
	default:
		return nil, fmt.Errorf("unknown input request type: %T", ir)
	}
}

// errNoUpstream is the answer to a request that needs the upstream before
// initialize has connected one.
func errNoUpstream(method string) error {
	return &jsonrpc.Error{
		Code:    jsonrpc.CodeInvalidRequest,
		Message: fmt.Sprintf("no upstream for this session: initialize must succeed before %s", method),
	}
}

func (l *link) logRequest(ss *mcp.ServerSession, method string, params mcp.Params) {
	attrs := []any{"component", "bridge", "bridge", l.b.cfg.Name, "method", method}
	if ss != nil {
		attrs = append(attrs, "session", ss.ID())
	}
	switch p := params.(type) {
	case *mcp.CallToolParamsRaw:
		if p != nil {
			attrs = append(attrs, "name", p.Name)
		}
	case *mcp.GetPromptParams:
		if p != nil {
			attrs = append(attrs, "name", p.Name)
		}
	case *mcp.ReadResourceParams:
		if p != nil {
			attrs = append(attrs, "name", p.URI)
		}
	case *mcp.CompleteParams:
		if p != nil && p.Ref != nil {
			attrs = append(attrs, "name", p.Ref.Name)
		}
	}
	l.b.logger.Debug("request", attrs...)
}

// tokened is the subset of request params that carries a progress token in
// its _meta.
type tokened interface {
	mcp.Params
	GetProgressToken() any
	SetProgressToken(any)
}

// swapProgressToken replaces a downstream progress token on q with one the
// proxy minted, registering the downstream side so notifications can be
// mapped back. The returned release must run once the upstream call returned
// and before its result goes downstream: it waits for the notifications the
// upstream sent before its response, so they still reach the request's
// stream, then retires the entry. It does nothing when q carries no token or
// the link has no prefix to mint one with, leaving the downstream token as
// it is.
func (l *link) swapProgressToken(u *upstream, ss *mcp.ServerSession, ctx context.Context, q tokened) func() {
	orig := q.GetProgressToken()
	if orig == nil {
		return func() {}
	}
	token, release := l.registerToken(ss, ctx, orig)
	if token == "" {
		return func() {}
	}
	q.SetProgressToken(token)
	return func() {
		if !u.settle() {
			l.b.logger.Debug("upstream notifications not settled before the response", "component", "bridge", "bridge", l.b.cfg.Name)
		}
		release()
	}
}

// registerToken mints a proxy progress token for the downstream token orig,
// recording the session and context to restore for it; the token is
// mt-<prefix>-<counter> with the link's own random prefix. The returned
// release retires the entry. Without a prefix nothing is minted or
// registered, and the token returned is "".
func (l *link) registerToken(ss *mcp.ServerSession, ctx context.Context, orig any) (string, func()) {
	if l.tokenPrefix == "" {
		return "", func() {}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.tokenSeq++
	token := fmt.Sprintf("mt-%s-%d", l.tokenPrefix, l.tokenSeq)
	if l.tokens == nil {
		l.tokens = make(map[string]tokenEntry)
	}
	l.tokens[token] = tokenEntry{orig: orig, down: ss, ctx: ctx}
	return token, func() { l.retireToken(token) }
}

// retireToken drops the request context of token's entry but keeps the entry
// for the notifications the SDK may route for it only now, keeping no more
// than retiredTokenLimit such entries.
func (l *link) retireToken(token string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	entry := l.tokens[token]
	entry.ctx = nil
	l.tokens[token] = entry
	l.retired = append(l.retired, token)
	if len(l.retired) > retiredTokenLimit {
		delete(l.tokens, l.retired[0])
		l.retired = l.retired[1:]
	}
}

// restoreToken maps a progress token carried by p back to the downstream
// request that minted it, writing the original token back wherever p carried
// the proxy's, and returning that request's session and context. A retired
// token is written back too but reports false: its request's stream is gone,
// and such a notification goes to the session's standalone stream instead.
func (l *link) restoreToken(p mcp.Params) (*mcp.ServerSession, context.Context, bool) {
	if paramsIsNil(p) {
		return nil, nil, false
	}
	var token any
	var inField, inMeta bool
	if pn, ok := p.(*mcp.ProgressNotificationParams); ok && pn.ProgressToken != nil {
		token, inField = pn.ProgressToken, true
	}
	if m := p.GetMeta(); m != nil {
		if v := m[progressTokenKey]; v != nil {
			if token == nil {
				token = v
			}
			inMeta = true
		}
	}
	key, _ := token.(string)
	l.mu.Lock()
	entry, hit := l.tokens[key]
	l.mu.Unlock()
	if !hit {
		return nil, nil, false
	}
	if inField {
		p.(*mcp.ProgressNotificationParams).ProgressToken = entry.orig
	}
	if inMeta {
		p.GetMeta()[progressTokenKey] = entry.orig
	}
	if entry.ctx == nil {
		return nil, nil, false
	}
	return entry.down, entry.ctx, true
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
// capabilities onto the upstream client's. An elicitation or sampling handler
// is set only when the downstream declared the matching capability, because
// the SDK advertises every capability that has a handler; the notification
// handlers advertise nothing and are always set.
func (l *link) upstreamClientOptionsFor(p *mcp.InitializeParams) *mcp.ClientOptions {
	caps := &mcp.ClientCapabilities{}
	if c := p.Capabilities; c != nil {
		caps.Experimental = c.Experimental
		caps.Extensions = c.Extensions
		caps.RootsV2 = c.RootsV2
		caps.Sampling = c.Sampling
		caps.Elicitation = c.Elicitation
	}
	opts := &mcp.ClientOptions{Capabilities: caps, Logger: l.b.sdkLogger()}
	if caps.Elicitation != nil {
		opts.ElicitationHandler = l.elicit
	}
	if caps.Sampling != nil {
		opts.CreateMessageHandler = l.createMessage
	}
	l.relayNotifications(opts)
	return opts
}

// sharedClientOptions is the upstream client's options for the shared link.
// The client is mt itself with no capabilities: a stateless server cannot
// relay an upstream's requests to the client, so no elicitation or sampling
// handler is set, and the downstream client's identity and capabilities
// reach the upstream in each request's _meta instead. The notification
// handlers are the link's, as for every upstream, and so is the logger the
// SDK is given.
func (l *link) sharedClientOptions() *mcp.ClientOptions {
	opts := &mcp.ClientOptions{Capabilities: &mcp.ClientCapabilities{}, Logger: l.b.sdkLogger()}
	l.relayNotifications(opts)
	return opts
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

// stripProtocolVersion replaces p's metadata in place with a copy that omits
// the protocol version key the SDK injects for the upstream leg.
func stripProtocolVersion(p mcp.Params) {
	if paramsIsNil(p) {
		return
	}
	p.SetMeta(forwardedMeta(p))
}

// paramsIsNil reports whether p is absent: a nil interface or a typed nil
// pointer, the shapes GetParams returns for a missing params member. The
// unexported isNil guard the SDK itself uses cannot be called from here.
func paramsIsNil(p mcp.Params) bool {
	return p == nil || reflect.ValueOf(p).IsNil()
}

// forwardedParams copies p and strips the protocol version from the copy's
// metadata; an absent p yields a fresh zero value, which is what the protocol
// wants for the methods that allow a missing params member.
func forwardedParams[T any, P interface {
	*T
	mcp.Params
}](p P) P {
	q := P(new(T))
	if !paramsIsNil(p) {
		*q = *p
		stripProtocolVersion(q)
	}
	return q
}

func discoverParams(p *mcp.DiscoverParams) *mcp.DiscoverParams { return forwardedParams(p) }
func pingParams(p *mcp.PingParams) *mcp.PingParams             { return forwardedParams(p) }
func setLoggingLevelParams(p *mcp.SetLoggingLevelParams) *mcp.SetLoggingLevelParams {
	return forwardedParams(p)
}
func listToolsParams(p *mcp.ListToolsParams) *mcp.ListToolsParams       { return forwardedParams(p) }
func listPromptsParams(p *mcp.ListPromptsParams) *mcp.ListPromptsParams { return forwardedParams(p) }
func getPromptParams(p *mcp.GetPromptParams) *mcp.GetPromptParams       { return forwardedParams(p) }
func listResourcesParams(p *mcp.ListResourcesParams) *mcp.ListResourcesParams {
	return forwardedParams(p)
}
func listResourceTemplatesParams(p *mcp.ListResourceTemplatesParams) *mcp.ListResourceTemplatesParams {
	return forwardedParams(p)
}
func readResourceParams(p *mcp.ReadResourceParams) *mcp.ReadResourceParams { return forwardedParams(p) }
func completeParams(p *mcp.CompleteParams) *mcp.CompleteParams             { return forwardedParams(p) }
func subscribeParams(p *mcp.SubscribeParams) *mcp.SubscribeParams          { return forwardedParams(p) }
func unsubscribeParams(p *mcp.UnsubscribeParams) *mcp.UnsubscribeParams    { return forwardedParams(p) }

// callToolParams converts the raw server-side params into the typed params
// the client sends. Absent or null arguments stay nil, which the SDK sends
// as an empty object.
func callToolParams(p *mcp.CallToolParamsRaw) *mcp.CallToolParams {
	q := &mcp.CallToolParams{}
	if !paramsIsNil(p) {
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
	if paramsIsNil(p) {
		return nil
	}
	m := p.GetMeta()
	if m == nil {
		return nil
	}
	m = maps.Clone(m)
	delete(m, mcp.MetaKeyProtocolVersion)
	return m
}
