package bridge

import (
	"context"
	"encoding/hex"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/atompi/mt/internal/config"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type progressUpdate struct {
	token    any
	progress float64
}

// collectProgress returns client options that send progress updates to a channel.
func collectProgress() (*mcp.ClientOptions, <-chan progressUpdate) {
	ch := make(chan progressUpdate, 16)
	return &mcp.ClientOptions{ProgressNotificationHandler: func(_ context.Context, req *mcp.ProgressNotificationClientRequest) {
		ch <- progressUpdate{req.Params.ProgressToken, req.Params.Progress}
	}}, ch
}

func recv[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		var zero T
		return zero
	}
}

func TestRestoreTokenWritesBackARetiredToken(t *testing.T) {
	b := &Bridge{cfg: config.Bridge{Name: "abc"}, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	l := &link{b: b, done: make(chan struct{}), tokenPrefix: randomTokenPrefix()}
	first, release := l.registerToken(nil, context.Background(), "down")
	release()
	// A notification the SDK routes once its call's entry is retired, because
	// settle gave up or the upstream sent it after its response: the client's
	// token must still be written back, and it goes to the session rather than
	// the request.
	pn := &mcp.ProgressNotificationParams{ProgressToken: first}
	pn.SetMeta(map[string]any{progressTokenKey: first})
	if _, _, ok := l.restoreToken(pn); ok {
		t.Error("a retired token still routes to its request")
	}
	if pn.ProgressToken != "down" || pn.GetMeta()[progressTokenKey] != "down" {
		t.Errorf("a retired token was not written back: field %v, meta %v", pn.ProgressToken, pn.GetMeta()[progressTokenKey])
	}

	// Only the most recent retiredTokenLimit tokens linger.
	var recent string
	for i := range retiredTokenLimit {
		recent, release = l.registerToken(nil, context.Background(), i)
		release()
	}
	pn = &mcp.ProgressNotificationParams{ProgressToken: first}
	if _, _, ok := l.restoreToken(pn); ok || pn.ProgressToken == "down" {
		t.Error("a token retired retiredTokenLimit calls ago still lingers")
	}
	pn = &mcp.ProgressNotificationParams{ProgressToken: recent}
	if _, _, ok := l.restoreToken(pn); ok || pn.ProgressToken != any(retiredTokenLimit-1) {
		t.Errorf("the most recently retired token = %v, %v", pn.ProgressToken, ok)
	}
}

// settleWaitsForHandling runs settle and fails the test if it returns before
// a message is handled, which it then arranges; it reports whether settle
// caught up.
func settleWaitsForHandling(t *testing.T, in *inbound) bool {
	t.Helper()
	release, handled := make(chan struct{}), make(chan struct{})
	go func() {
		<-release
		in.handledOne()
		close(handled)
	}()
	done := make(chan bool, 1)
	go func() { done <- in.settle() }()
	select {
	case <-done:
		t.Fatal("settle returned before the notification was handled")
	case <-time.After(settleTimeout / 4):
	}
	close(release)
	<-handled
	return <-done
}

func TestInboundSettleToleratesAMessageTheSDKDrops(t *testing.T) {
	wait := settleTimeout
	settleTimeout = 200 * time.Millisecond
	t.Cleanup(func() { settleTimeout = wait })

	in := newInbound()
	// Read, never handled: the SDK drops a message it rejects before the
	// receiving middleware, such as a notification whose method it does not
	// know.
	in.readOne()
	in.readOne()
	if in.settle() {
		t.Fatal("settle caught up with two messages read and none handled")
	}
	if !in.settle() {
		t.Error("a second settle waited again for the messages the SDK dropped")
	}

	// A message read and handled after that is still waited for.
	in.readOne()
	if !settleWaitsForHandling(t, in) {
		t.Error("settle gave up on a notification that was handled")
	}

	// A given-up message that was only slow completes later. With nothing
	// read since the give-up, the completion is known to be its own: it
	// consumes the forgiveness instead of counting twice, so a notification
	// read after it is waited for again.
	in.readOne()
	if in.settle() {
		t.Fatal("settle caught up with a message read and not handled")
	}
	in.handledOne()
	in.readOne()
	if !settleWaitsForHandling(t, in) {
		t.Error("settle gave up on a notification that was handled")
	}
	if in.handled != 3 {
		t.Errorf("handled = %d, want the 3 messages actually handled", in.handled)
	}
}

func TestInboundSettleWithdrawsForgivenessACountCannotJustify(t *testing.T) {
	wait := settleTimeout
	settleTimeout = 200 * time.Millisecond
	t.Cleanup(func() { settleTimeout = wait })

	in := newInbound()
	// A slow message is given up on, then another is read before the slow
	// one completes: that completion cannot be told from the new message's,
	// so it counts as handled and the forgiveness stands for now.
	in.readOne()
	if in.settle() {
		t.Fatal("settle caught up with a message read and not handled")
	}
	in.readOne()
	in.handledOne()
	// Once the new message completes too, the totals overcount by one: the
	// forgiveness is withdrawn, and the next notification is waited for.
	in.handledOne()
	in.readOne()
	if !settleWaitsForHandling(t, in) {
		t.Error("settle gave up on a notification that was handled")
	}
	if in.handled != 3 {
		t.Errorf("handled = %d, want the 3 messages actually handled", in.handled)
	}
}

func TestInboundGiveUpRechecksBeforeForgiving(t *testing.T) {
	in := newInbound()
	// The counters already reach the target, as when a completion lands
	// between a waiter's last check and its timer: the waiter is told it
	// caught up and nothing is forgiven.
	in.readOne()
	in.readOne()
	in.handledOne()
	in.handledOne()
	if caughtUp := in.giveUp(2); !caughtUp || in.forgiven != 0 {
		t.Errorf("giveUp(2) = %v, forgiven %d; want true, 0", caughtUp, in.forgiven)
	}
	// Past the target, as when a message read during the wait completed too;
	// without the re-check the shortfall would be negative.
	in.readOne()
	in.handledOne()
	if caughtUp := in.giveUp(2); !caughtUp || in.forgiven != 0 {
		t.Errorf("giveUp(2) with handled past it = %v, forgiven %d; want true, 0", caughtUp, in.forgiven)
	}
	// Short of the target: exactly the shortfall is forgiven.
	in.readOne()
	if in.giveUp(4) || in.forgiven != 1 || in.forgivenThrough != 4 {
		t.Errorf("giveUp(4) = forgiven %d through %d, want 1 through 4", in.forgiven, in.forgivenThrough)
	}
}

func TestRegisterTokenMintsUnguessableTokens(t *testing.T) {
	b := &Bridge{cfg: config.Bridge{Name: "abc"}, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	prefixes := map[string]bool{}
	for range 2 {
		l := &link{b: b, done: make(chan struct{}), tokenPrefix: randomTokenPrefix()}
		token, release := l.registerToken(nil, context.Background(), "down")
		parts := strings.Split(token, "-")
		if len(parts) != 3 || parts[0] != "mt" {
			t.Errorf("token %q is not mt-<prefix>-<counter>", token)
		} else {
			if raw, err := hex.DecodeString(parts[1]); err != nil || len(raw) < 16 {
				t.Errorf("prefix %q is not at least 16 random bytes in hex", parts[1])
			}
			if _, err := strconv.Atoi(parts[2]); err != nil {
				t.Errorf("counter %q is not a number", parts[2])
			}
			prefixes[parts[1]] = true
		}
		if _, err := strconv.Atoi(strings.TrimPrefix(token, "mt-")); err == nil {
			t.Errorf("token %q has the guessable mt-<number> shape", token)
		}
		release()
	}
	if len(prefixes) != 2 {
		t.Errorf("two links minted %d distinct prefixes, want 2", len(prefixes))
	}
}

func TestRegisterTokenMintsNothingWithoutAPrefix(t *testing.T) {
	b := &Bridge{cfg: config.Bridge{Name: "abc"}, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	l := &link{b: b, done: make(chan struct{}), tokenPrefix: randomTokenPrefix()}
	l.tokenPrefix = ""
	token, release := l.registerToken(nil, context.Background(), "down")
	if token != "" || len(l.tokens) != 0 {
		t.Errorf("without a prefix: token %q, %d entries registered", token, len(l.tokens))
	}
	release()
	q := &mcp.CallToolParams{Name: "x"}
	q.SetProgressToken("down")
	release = l.swapProgressToken(nil, nil, context.Background(), q)
	defer release()
	if q.GetProgressToken() != "down" {
		t.Errorf("the downstream token was replaced without a prefix: %v", q.GetProgressToken())
	}
}

// giveUp's caught-up path must wake the waiters too: one blocked on the
// counters would otherwise sit out its own timer for a change that already
// happened.
func TestInboundGiveUpWakesItsWaiters(t *testing.T) {
	in := newInbound()
	in.readOne()
	in.readOne()
	in.handledOne()
	in.handledOne() // caught up by now
	// The channel a waiter arriving now would block on.
	in.mu.Lock()
	stepped := in.stepped
	in.mu.Unlock()
	if !in.giveUp(2) {
		t.Fatal("giveUp reported the counters short of the target")
	}
	select {
	case <-stepped:
	default:
		t.Error("a waiter on the counters was not woken by giveUp's caught-up path")
	}
}
