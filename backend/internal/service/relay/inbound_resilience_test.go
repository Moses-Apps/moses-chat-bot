package relay

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"moses-chat-bot/backend/internal/mosesclient"
	"moses-chat-bot/backend/internal/provider"
)

// recordingSleep replaces real waiting so the tests assert WHAT the relay
// waits for, never how long wall-clock time took.
type recordingSleep struct {
	mu sync.Mutex
	ds []time.Duration
}

func (r *recordingSleep) sleep(ctx context.Context, d time.Duration) error {
	r.mu.Lock()
	r.ds = append(r.ds, d)
	r.mu.Unlock()
	return ctx.Err()
}

func (r *recordingSleep) durations() []time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]time.Duration(nil), r.ds...)
}

func inbound(user, id, text string) provider.InboundMessage {
	return provider.InboundMessage{
		Provider: "telegram", ProviderUserID: user, ProviderChatID: user,
		Text: text, ProviderMessageID: id, ReceivedAt: time.Now(),
	}
}

// --- graceful rollout: the platform restarts and says so -------------------

func TestStart_RestartRefusal_IsRetriedWithBackoffThenDelivered(t *testing.T) {
	fx := newFixture(t)
	seedLink(fx, "telegram", "tg-r1")
	rs := &recordingSleep{}
	fx.relay.Sleep = rs.sleep
	fx.chat.streamErrs = []error{mosesclient.NewServerRestartingError(true, 5), nil}
	fx.chat.streamReply = "back again"

	require.NoError(t, fx.relay.HandleInbound(context.Background(), inbound("tg-r1", "r1", "hi")))

	assert.Equal(t, 2, fx.chat.streamCalls, "a retry-safe refusal means nothing ran: one retry")
	sent := fx.tg.Snapshot()
	require.Len(t, sent, 1)
	assert.Equal(t, "back again", sent[0].Msg.Text)
	assert.Contains(t, rs.durations(), 5*time.Second, "must wait the platform's Retry-After before retrying")
}

func TestStart_RestartRefusal_IsBoundedNeverLoops(t *testing.T) {
	fx := newFixture(t)
	seedLink(fx, "telegram", "tg-r2")
	rs := &recordingSleep{}
	fx.relay.Sleep = rs.sleep
	fx.relay.StartAttempts = 3
	fx.chat.streamErr = mosesclient.NewServerRestartingError(true, 0)

	_ = fx.relay.HandleInbound(context.Background(), inbound("tg-r2", "r2", "hi"))

	assert.Equal(t, 3, fx.chat.streamCalls, "exactly StartAttempts tries, then stop")
	ds := rs.durations()
	require.Len(t, ds, 2, "a wait between attempts, none after the last")
	assert.Greater(t, ds[1], ds[0], "backoff must grow")
	sent := fx.tg.Snapshot()
	require.Len(t, sent, 1)
	assert.Contains(t, sent[0].Msg.Text, "restarting")
}

func TestStart_OutcomeUnknown_IsNeverResentAndSaysSo(t *testing.T) {
	fx := newFixture(t)
	seedLink(fx, "telegram", "tg-r3")
	rs := &recordingSleep{}
	fx.relay.Sleep = rs.sleep
	fx.chat.streamErr = mosesclient.NewServerRestartingError(false, 5)

	_ = fx.relay.HandleInbound(context.Background(), inbound("tg-r3", "r3", "deploy it"))

	assert.Equal(t, 1, fx.chat.streamCalls, "a cut call may have happened: no blind resend")
	sent := fx.tg.Snapshot()
	require.Len(t, sent, 1)
	assert.Contains(t, sent[0].Msg.Text, "may")
	assert.NotContains(t, sent[0].Msg.Text, "wasn't delivered")
}

func TestPoll_TransientErrorsBackOffAndAreCapped(t *testing.T) {
	fx := newFixture(t)
	seedLink(fx, "telegram", "tg-p1")
	rs := &recordingSleep{}
	fx.relay.Sleep = rs.sleep
	fx.relay.PollInterval = time.Second
	fx.relay.MaxPollBackoff = 8 * time.Second
	fx.relay.PollTimeout = time.Hour // bounded by the context in this test
	fx.chat.streamReply = "later"
	fx.chat.getMsgErr = mosesclient.NewServerRestartingError(true, 0)
	fx.chat.getMsgErrUntil = 6

	require.NoError(t, fx.relay.HandleInbound(context.Background(), inbound("tg-p1", "p1", "hi")))

	ds := rs.durations()
	require.NotEmpty(t, ds)
	var max time.Duration
	for _, d := range ds {
		if d > max {
			max = d
		}
	}
	assert.LessOrEqual(t, max, 8*time.Second, "backoff is capped")
	assert.Greater(t, max, time.Second, "backoff grew on repeated errors")
	require.Len(t, fx.tg.Snapshot(), 1)
}

// --- which assistant rows are "the reply" ----------------------------------

func TestNewestAssistantAfter_IgnoresPlatformNotices(t *testing.T) {
	base := time.Now()
	msgs := []mosesclient.ChatMessage{
		{Role: "assistant", Content: "real answer", CreatedAt: base.Add(1 * time.Second)},
		{Role: "assistant", Content: "Deployment finished", Metadata: json.RawMessage(`{"source":"deployment_status"}`), CreatedAt: base.Add(2 * time.Second)},
		{Role: "system", Content: "notice", CreatedAt: base.Add(3 * time.Second)},
	}
	got, ok := newestAssistantAfter(msgs, base)
	require.True(t, ok)
	assert.Equal(t, "real answer", got)
}

// --- the "still working" promise is kept -----------------------------------

func TestPollTimeout_LateReplyIsStillDelivered(t *testing.T) {
	fx := newFixture(t)
	seedLink(fx, "telegram", "tg-f1")
	rs := &recordingSleep{}
	fx.relay.Sleep = rs.sleep
	fx.relay.PollTimeout = 20 * time.Millisecond // real clock bounds the first wait
	fx.relay.FollowUpWindow = time.Hour
	fx.relay.Sleep = func(ctx context.Context, d time.Duration) error {
		time.Sleep(2 * time.Millisecond)
		return ctx.Err()
	}
	fx.chat.lateReply = "finished much later"
	fx.chat.lateAfterPolls = 30

	require.NoError(t, fx.relay.HandleInbound(context.Background(), inbound("tg-f1", "f1", "long job")))

	require.Eventually(t, func() bool {
		for _, m := range fx.tg.Snapshot() {
			if m.Msg.Text == "finished much later" {
				return true
			}
		}
		return false
	}, 5*time.Second, 5*time.Millisecond, "the promised answer must arrive after the first wait ended")
	fx.relay.StopFollowUps()
}

// --- cost control ----------------------------------------------------------

func TestInbound_PerLinkRateCapShortCircuitsBeforeTheModel(t *testing.T) {
	fx := newFixture(t)
	seedLink(fx, "telegram", "tg-c1")
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	fx.relay.Now = func() time.Time { return now }
	fx.relay.MaxInboundPerMinute = 2
	fx.chat.streamReply = "ok"

	for i, id := range []string{"c1", "c2", "c3"} {
		require.NoError(t, fx.relay.HandleInbound(context.Background(), inbound("tg-c1", id, "hello "+id)), "msg %d", i)
	}
	assert.Equal(t, 2, fx.chat.streamCalls, "the third message in a minute must not start a model turn")
	var slow bool
	for _, m := range fx.tg.Snapshot() {
		if m.Msg.Text != "ok" {
			slow = true
		}
	}
	assert.True(t, slow, "the person is told to slow down")

	now = now.Add(61 * time.Second)
	require.NoError(t, fx.relay.HandleInbound(context.Background(), inbound("tg-c1", "c4", "again")))
	assert.Equal(t, 3, fx.chat.streamCalls, "the window slides")
}

func TestBuildRelayPrompt_DoesNotPromiseAToolTheChatCannotUse(t *testing.T) {
	got := buildRelayPrompt(provider.InboundMessage{Provider: "telegram", Text: "x"})
	assert.NotContains(t, got, "notifyLink", "new chats have no App Tools scope; later answers are relayed by the bot itself")
	assert.Contains(t, got, "x")
}

var _ = slog.New
var _ = io.Discard
