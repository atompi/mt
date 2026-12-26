package bridge

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	methodSubscribe   = "resources/subscribe"
	methodUnsubscribe = "resources/unsubscribe"

	notifyProgress        = "notifications/progress"
	notifyLog             = "notifications/message"
	notifyResourceUpdated = "notifications/resources/updated"
	notificationCancelled = "notifications/cancelled"

	listTools     = "tools"
	listPrompts   = "prompts"
	listResources = "resources"
)

// settleTimeout bounds how long a call that minted a progress token waits
// for the notifications the upstream sent before its response; past it the
// response goes on, and a notification still queued finds no request to
// deliver to and is dropped. A variable so tests can shorten it.
var settleTimeout = time.Second

// errNoProxy is the answer of a handler that needs the proxy server while
// sharedLink has not mounted it yet, the window between the upstream
// connecting and its identity being known.
var errNoProxy = errors.New("the proxy server is not mounted yet")

// errLegacySubscribe answers resources/subscribe and resources/unsubscribe
// from a session of the legacy generation: forwarded, the upstream would
// subscribe to a resource nobody listens to and never release it. It carries
// the code of Invalid request: the SDK sends an error without one as Internal
// error, which a client logs as a fault in the server.
var errLegacySubscribe = &jsonrpc.Error{Code: jsonrpc.CodeInvalidRequest, Message: "subscriptions cannot reach a client of protocol versions before 2026-07-28: this bridge keeps no sessions"}

// requestIsModern reports whether req came from a session that speaks the new
// protocol. A legacy resources/subscribe arrives on a temporary session that
// says an old version; a modern listen arrives on one that says 2026-07-28.
func requestIsModern(req interface{ GetSession() mcp.Session }) bool {
	ss, _ := req.GetSession().(*mcp.ServerSession)
	return ss != nil && downstreamIsModern(ss)
}

// relayNotifications sets on opts the handlers that carry the upstream's
// notifications to the client. They advertise no capability, and every
// upstream can emit notifications, so they are set on the upstream client.
// They run from the moment the upstream connects, before sharedLink mounts
// the proxy, and the ones that need the proxy drop what arrives in that
// window, since no session is on the link yet to receive it.
func (l *link) relayNotifications(opts *mcp.ClientOptions) {
	opts.ProgressNotificationHandler = l.upstreamProgress
	opts.LoggingMessageHandler = l.upstreamLog
	opts.ToolListChangedHandler = func(ctx context.Context, _ *mcp.ToolListChangedRequest) {
		l.listChanged(ctx, listTools)
	}
	opts.PromptListChangedHandler = func(ctx context.Context, _ *mcp.PromptListChangedRequest) {
		l.listChanged(ctx, listPrompts)
	}
	opts.ResourceListChangedHandler = func(ctx context.Context, _ *mcp.ResourceListChangedRequest) {
		l.listChanged(ctx, listResources)
	}
	opts.ResourceUpdatedHandler = func(ctx context.Context, req *mcp.ResourceUpdatedNotificationRequest) {
		s := l.proxy()
		if s == nil {
			l.drop(notifyResourceUpdated, "before the proxy is mounted")
			return
		}
		l.undelivered(notifyResourceUpdated, s.ResourceUpdated(ctx, req.Params))
	}
}

// route picks the downstream side for a notification of kind: the request
// whose progress token it quotes. A notification quoting no minted token,
// or one whose call has returned and dropped it, has nothing to deliver to
// and is dropped; ok is false then.
func (l *link) route(kind string, p mcp.Params) (down *mcp.ServerSession, to context.Context, ok bool) {
	if down, to, ok := l.restoreToken(p); ok {
		return down, to, true
	}
	l.drop(kind, "without a request to deliver it to")
	return nil, nil, false
}

// drop logs at Debug a notification of kind that reached the link with no
// downstream to deliver it to, saying why.
func (l *link) drop(kind, why string) {
	l.b.logger.Debug("dropping notification "+why, "component", "bridge", "bridge", l.b.cfg.Name, "notification", kind)
}

func (l *link) upstreamProgress(ctx context.Context, req *mcp.ProgressNotificationClientRequest) {
	if down, to, ok := l.route(notifyProgress, req.Params); ok {
		l.undelivered(notifyProgress, down.NotifyProgress(to, req.Params))
	}
}

func (l *link) upstreamLog(ctx context.Context, req *mcp.LoggingMessageRequest) {
	if down, to, ok := l.route(notifyLog, req.Params); ok {
		l.undelivered(notifyLog, down.Log(to, req.Params))
	}
}

// undelivered logs at Debug a notification the downstream stream could not
// take; the session itself stays intact.
func (l *link) undelivered(kind string, err error) {
	if err != nil {
		l.b.logger.Debug("notification not delivered", "component", "bridge", "bridge", l.b.cfg.Name, "notification", kind, "error", err)
	}
}

func (l *link) listChanged(ctx context.Context, kind string) {
	if err := l.announceListChanged(ctx, kind); err != nil {
		l.b.logger.Debug("list change not announced", "component", "bridge", "bridge", l.b.cfg.Name, "list", kind, "error", err)
	}
}

// announceTimeout bounds one session's list-changed announcement.
const announceTimeout = 10 * time.Second

// announceListChanged announces a change to the list of kind: every session
// of the proxy server is told on each of its subscriptions/listen streams
// that asked for that list, which is the only way a client hears of one, as
// none has a standalone stream. The proxy's own feature set is left alone,
// and a session with no listen for the list hears nothing. Before the proxy
// is mounted there are no sessions to tell, and the change is reported
// undelivered rather than announced. Sessions are told each on its own
// goroutine and under its own deadline, so a stalled stream holds up neither
// the others nor the upstream client's handler that runs this.
func (l *link) announceListChanged(ctx context.Context, kind string) error {
	var notify func(*mcp.ServerSession, context.Context) error
	switch kind {
	case listTools:
		notify = func(ss *mcp.ServerSession, ctx context.Context) error { return ss.NotifyToolListChanged(ctx, nil) }
	case listPrompts:
		notify = func(ss *mcp.ServerSession, ctx context.Context) error { return ss.NotifyPromptListChanged(ctx, nil) }
	case listResources:
		notify = func(ss *mcp.ServerSession, ctx context.Context) error { return ss.NotifyResourceListChanged(ctx, nil) }
	default:
		return fmt.Errorf("unknown feature list %q", kind)
	}
	s := l.proxy()
	if s == nil {
		return errNoProxy
	}
	for ss := range s.Sessions() {
		go func() {
			ctx, cancel := context.WithTimeout(ctx, announceTimeout)
			defer cancel()
			if err := notify(ss, ctx); err != nil {
				l.b.logger.Debug("list change not announced", "component", "bridge", "bridge", l.b.cfg.Name, "list", kind, "session", ss.ID(), "error", err)
			}
		}()
	}
	return nil
}

// subscribe relays resources/subscribe to the upstream. The upstream call
// runs under the bridge's lifetime context, never the request's: on a modern
// upstream leg Subscribe keeps a listener alive under whatever context it is
// given. The SDK records the downstream subscription only once this returns
// nil. Every downstream listen is subscribed through the one upstream, so the
// upstream hears of a URI when its first listen arrives and the listens are
// counted, since its Unsubscribe would end them all.
func (l *link) subscribe(_ context.Context, req *mcp.SubscribeRequest) error {
	if !requestIsModern(req) {
		return errLegacySubscribe
	}
	u := l.upstream()
	if u == nil {
		return errNoUpstream(methodSubscribe)
	}
	l.subMu.Lock()
	defer l.subMu.Unlock()
	if l.subs[req.Params.URI] == 0 {
		if err := u.session.Subscribe(l.b.ctx, subscribeParams(req.Params)); err != nil {
			return err
		}
	}
	if l.subs == nil {
		l.subs = make(map[string]int)
	}
	l.subs[req.Params.URI]++
	return nil
}

func (l *link) unsubscribe(_ context.Context, req *mcp.UnsubscribeRequest) error {
	if !requestIsModern(req) {
		return errLegacySubscribe
	}
	u := l.upstream()
	if u == nil {
		return errNoUpstream(methodUnsubscribe)
	}
	l.subMu.Lock()
	defer l.subMu.Unlock()
	if n := l.subs[req.Params.URI]; n > 1 {
		l.subs[req.Params.URI] = n - 1
		return nil
	}
	delete(l.subs, req.Params.URI)
	return u.session.Unsubscribe(l.b.ctx, unsubscribeParams(req.Params))
}

// inbound tracks how far the SDK has got with the requests and notifications
// arriving on an upstream connection: read counts what its read loop has
// taken off the connection, handled what its handler goroutine has finished
// with. The two run apart, because the read loop retires a response inline
// while queueing the notifications before it for the handler goroutine.
// notifications/cancelled is in neither count: the SDK's preempter deals
// with it before the queue and drops it there when it is malformed.
type inbound struct {
	mu      sync.Mutex
	read    int
	handled int
	// forgiven counts the messages read through forgivenThrough that settle
	// gave up on and that have not been handled since. Completions arrive in
	// read order, so one that arrives while nothing has been read beyond
	// forgivenThrough is known to consume a forgiveness rather than to be a
	// newer message; one that cannot be told apart counts as handled, and the
	// totals then overcount by one until the newer message completes too, at
	// which point the forgiveness is withdrawn. All guarded by mu.
	forgiven        int
	forgivenThrough int
	// stepped is closed and replaced whenever a count changes; guarded by mu.
	stepped chan struct{}
}

func newInbound() *inbound {
	return &inbound{stepped: make(chan struct{})}
}

func (in *inbound) wake() {
	close(in.stepped)
	in.stepped = make(chan struct{})
}

// readOne records a request or notification taken off the connection.
func (in *inbound) readOne() {
	in.mu.Lock()
	in.read++
	in.mu.Unlock()
}

// handledOne records a message the SDK has handled.
func (in *inbound) handledOne() {
	in.mu.Lock()
	in.handled++
	if in.forgiven > 0 && in.read == in.forgivenThrough {
		in.forgiven--
	} else if in.handled+in.forgiven > in.read {
		in.forgiven = in.read - in.handled
	}
	in.wake()
	in.mu.Unlock()
}

// middleware is a receiving middleware for the upstream client that counts
// each message once the SDK has handled it.
func (in *inbound) middleware(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		res, err := next(ctx, method, req)
		if method != notificationCancelled {
			in.handledOne()
		}
		return res, err
	}
}

// settle waits until every message read off the connection before now has
// been handled or given up on, and reports whether the handler caught up. On
// giving up it forgives exactly the messages read before the wait, so one
// the SDK dropped before the middleware costs one call one wait, not every
// later call the whole settleTimeout, while one that was merely slow and
// completes later is taken back out of the forgiveness by handledOne.
func (in *inbound) settle() bool {
	in.mu.Lock()
	target := in.read
	in.mu.Unlock()
	timer := time.NewTimer(settleTimeout)
	defer timer.Stop()
	for {
		in.mu.Lock()
		caughtUp, stepped := in.handled+in.forgiven >= target, in.stepped
		in.mu.Unlock()
		if caughtUp {
			return true
		}
		select {
		case <-stepped:
		case <-timer.C:
			return in.giveUp(target)
		}
	}
}

// giveUp forgives the messages read before target that have not been handled,
// and wakes the other waiters either way. It reports whether the counters
// already reach target instead, as when a completion lands between a waiter's
// last check and its timer; then nothing is forgiven, and the forgiveness
// granted otherwise is the shortfall, which is positive.
func (in *inbound) giveUp(target int) bool {
	in.mu.Lock()
	defer in.mu.Unlock()
	if in.handled+in.forgiven >= target {
		in.wake()
		return true
	}
	in.forgiven, in.forgivenThrough = target-in.handled, target
	in.wake()
	return false
}

// countingConn hands inbound every request and notification the SDK's read
// loop takes off an upstream connection. The SDK looks up optional interfaces
// on a connection by type assertion, which cannot be forwarded from outside
// it; of the ones the stdio connection implements, SessionID comes through
// the embedded Connection and DropResponse forwards by shape.
type countingConn struct {
	mcp.Connection
	inbound *inbound
}

func (c *countingConn) Read(ctx context.Context) (jsonrpc.Message, error) {
	msg, err := c.Connection.Read(ctx)
	if req, ok := msg.(*jsonrpc.Request); ok && err == nil && req.Method != notificationCancelled {
		c.inbound.readOne()
	}
	return msg, err
}

func (c *countingConn) DropResponse(id jsonrpc.ID) {
	if d, ok := c.Connection.(interface{ DropResponse(jsonrpc.ID) }); ok {
		d.DropResponse(id)
	}
}
