package bridge

import (
	"context"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/atompi/mt/internal/config"
	"github.com/atompi/mt/internal/testutil"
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

func TestStateful_ForwardsProgressNotifications(t *testing.T) {
	env := startBridge(t, testutil.Legacy, false, nil)
	copts, updates := collectProgress()
	_, cs, err := testutil.ConnectLegacy(context.Background(), env.URL, env.Token, copts)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	ctx := context.Background()
	for _, tt := range []struct {
		token any
		want  string
	}{{"tok-1", "tok-1"}, {7, "7"}} {
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "progress", Meta: mcp.Meta{"progressToken": tt.token}})
		if err != nil || testutil.Text(t, res) != "done" {
			t.Fatalf("progress with token %v = %+v, %v", tt.token, res, err)
		}
		for _, want := range []float64{1, 2} {
			got := recv(t, updates, "a progress notification")
			if fmt.Sprint(got.token) != tt.want || got.progress != want {
				t.Errorf("notification = %+v, want token %s progress %v", got, tt.want, want)
			}
		}
	}
}

func TestStateful_ForwardsLogMessages(t *testing.T) {
	env := startBridge(t, testutil.Legacy, false, nil)
	logged := make(chan string, 4)
	copts := &mcp.ClientOptions{LoggingMessageHandler: func(_ context.Context, req *mcp.LoggingMessageRequest) {
		logged <- fmt.Sprint(req.Params.Data)
	}}
	_, cs, err := testutil.ConnectLegacy(context.Background(), env.URL, env.Token, copts)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	// A Go SDK server sends no log message until the client sets a level, so
	// the test client must ask for them the way any client would.
	if err := cs.SetLoggingLevel(context.Background(), &mcp.SetLoggingLevelParams{Level: "info"}); err != nil {
		t.Fatal(err)
	}
	if got := testutil.Call(t, context.Background(), cs, "log", nil); got != "logged" {
		t.Fatalf("log = %q", got)
	}
	if got := recv(t, logged, "a log message"); got != "log line" {
		t.Errorf("log message = %q", got)
	}
}

func TestStateful_ForwardsListChanged(t *testing.T) {
	env := startBridge(t, testutil.Legacy, false, nil)
	changed := make(chan struct{}, 4)
	copts := &mcp.ClientOptions{ToolListChangedHandler: func(context.Context, *mcp.ToolListChangedRequest) { changed <- struct{}{} }}
	_, cs, err := testutil.ConnectLegacy(context.Background(), env.URL, env.Token, copts)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	ctx := context.Background()
	if hasTool(t, ctx, cs, "added_tool") {
		t.Fatal("added_tool is visible before it was added")
	}
	if got := testutil.Call(t, ctx, cs, "add_tool", nil); got != "added" {
		t.Fatalf("add_tool = %q", got)
	}
	recv(t, changed, "a tools/list_changed notification")
	// The sentinel's addition and removal must be announced as one change;
	// the SDK debounces for 10 ms, so a second announcement would land well
	// inside this window.
	select {
	case <-changed:
		t.Error("the tool list change was announced twice")
	case <-time.After(100 * time.Millisecond):
	}
	if !hasTool(t, ctx, cs, "added_tool") {
		t.Error("added_tool is not visible after the change notification")
	}
}

func TestStateful_ForwardsResourceUpdates(t *testing.T) {
	env := startBridge(t, testutil.Legacy, false, nil)
	updated := make(chan string, 4)
	copts := &mcp.ClientOptions{ResourceUpdatedHandler: func(_ context.Context, req *mcp.ResourceUpdatedNotificationRequest) {
		updated <- req.Params.URI
	}}
	_, cs, err := testutil.ConnectLegacy(context.Background(), env.URL, env.Token, copts)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	ctx := context.Background()
	if err := cs.Subscribe(ctx, &mcp.SubscribeParams{URI: testutil.ResourceURI}); err != nil {
		t.Fatal(err)
	}
	testutil.Call(t, ctx, cs, "touch", nil)
	if got := recv(t, updated, "a resources/updated notification"); got != testutil.ResourceURI {
		t.Errorf("updated URI = %q", got)
	}
}

func TestStateful_UntokenedNotificationsStillReachTheClient(t *testing.T) {
	env := startBridge(t, testutil.Legacy, false, nil)
	copts, updates := collectProgress()
	_, cs, err := testutil.ConnectLegacy(context.Background(), env.URL, env.Token, copts)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	if got := testutil.Call(t, context.Background(), cs, "progress", nil); got != "done" {
		t.Fatalf("progress = %q", got)
	}
	for range 2 {
		recv(t, updates, "an untokened progress notification")
	}
}

func TestRestoreTokenWritesBackARetiredToken(t *testing.T) {
	b := &Bridge{cfg: config.Bridge{Name: "abc"}, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	l := newLink(b, nil)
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

func TestNotifyListChangedBuildsASentinelForEveryKind(t *testing.T) {
	l := newLink(&Bridge{cfg: config.Bridge{Name: "abc"}, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}, nil)
	for _, kind := range []string{listTools, listPrompts, listResources} {
		if err := l.notifyListChanged(context.Background(), kind); err != nil {
			t.Errorf("notifyListChanged(%q): %v", kind, err)
		}
	}
	if err := l.notifyListChanged(context.Background(), "widgets"); err == nil {
		t.Error("notifyListChanged accepted an unknown kind")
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
		l := newLink(b, nil)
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
	l := newLink(b, nil)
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

// The prompts and resources kinds of list change reach a legacy client too,
// each announced exactly once, and the feature is visible afterwards.
func TestStateful_ForwardsPromptAndResourceListChanged(t *testing.T) {
	env := startBridge(t, testutil.Legacy, false, nil)
	promptsChanged, resourcesChanged := make(chan struct{}, 4), make(chan struct{}, 4)
	copts := &mcp.ClientOptions{
		PromptListChangedHandler:   func(context.Context, *mcp.PromptListChangedRequest) { promptsChanged <- struct{}{} },
		ResourceListChangedHandler: func(context.Context, *mcp.ResourceListChangedRequest) { resourcesChanged <- struct{}{} },
	}
	_, cs, err := testutil.ConnectLegacy(context.Background(), env.URL, env.Token, copts)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	ctx := context.Background()
	announcedOnce := func(ch <-chan struct{}, what string) {
		t.Helper()
		recv(t, ch, what)
		select {
		case <-ch:
			t.Errorf("%s was announced twice", what)
		case <-time.After(100 * time.Millisecond):
		}
	}

	if got := testutil.Call(t, ctx, cs, "add_prompt", nil); got != "added" {
		t.Fatalf("add_prompt = %q", got)
	}
	announcedOnce(promptsChanged, "a prompts/list_changed notification")
	prompts, err := cs.ListPrompts(ctx, nil)
	if err != nil || len(prompts.Prompts) != 2 {
		t.Errorf("prompts after the change = %+v, %v, want the added one listed", prompts, err)
	}

	if got := testutil.Call(t, ctx, cs, "add_resource", nil); got != "added" {
		t.Fatalf("add_resource = %q", got)
	}
	announcedOnce(resourcesChanged, "a resources/list_changed notification")
	resources, err := cs.ListResources(ctx, nil)
	if err != nil || len(resources.Resources) != 2 {
		t.Errorf("resources after the change = %+v, %v, want the added one listed", resources, err)
	}
	doc, err := cs.ReadResource(ctx, &mcp.ReadResourceParams{URI: testutil.AddedURI})
	if err != nil || doc.Contents[0].Text != "added resource" {
		t.Errorf("added resource = %+v, %v", doc, err)
	}
}
