package relay

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"moses-chat-bot/backend/internal/db"
	"moses-chat-bot/backend/internal/mosesclient"
	"moses-chat-bot/backend/internal/provider"
	"moses-chat-bot/backend/internal/service/linker"
	"moses-chat-bot/backend/internal/service/linker/linkertest"
)

func private(user, id, text string) provider.InboundMessage {
	m := inbound(user, id, text)
	m.ChatType = "private"
	return m
}

func allText(fx *inboundFixture) string {
	var b strings.Builder
	for _, m := range fx.tg.Snapshot() {
		b.WriteString(m.Msg.Text + "\n")
	}
	return b.String()
}

// --- group chats ------------------------------------------------------------

func TestGroupChat_IsRefusedAndNothingIsPostedIntoIt(t *testing.T) {
	for _, chatType := range []string{"group", "supergroup", "channel"} {
		fx := newFixture(t)
		link := seedLink(fx, "telegram", "tg-g")
		for _, text := range []string{"hello there", "/link abc123", "/unlink", "/status", "/start", "yes"} {
			m := inbound("tg-g", "g-"+text, text)
			m.ChatType = chatType
			m.ProviderChatID = "-100123"
			require.NoError(t, fx.relay.HandleInbound(context.Background(), m))
		}
		fx.chat.mu.Lock()
		assert.Equal(t, 0, fx.chat.streamCalls, "%s: a group message must never reach Moses under the linked key", chatType)
		fx.chat.mu.Unlock()
		out := allText(fx)
		assert.Contains(t, out, "private chat")
		assert.NotContains(t, out, link.ID.String(), "no link or account information in a group")
		assert.NotContains(t, strings.ToLower(out), "moses account")
		assert.Empty(t, fx.store.messages, "nothing is stored for a group message")
		for _, m := range fx.tg.Snapshot() {
			assert.Equal(t, "-100123", m.Chat.ProviderChatID, "the refusal goes to the group, nowhere else")
		}
	}
}

func TestTelegramPrivateChatMustBeTheUsersOwnChat(t *testing.T) {
	fx := newFixture(t)
	seedLink(fx, "telegram", "tg-p")
	m := private("tg-p", "p1", "hello")
	m.ProviderChatID = "999" // chat id != user id: not a 1:1 chat
	require.NoError(t, fx.relay.HandleInbound(context.Background(), m))
	fx.chat.mu.Lock()
	defer fx.chat.mu.Unlock()
	assert.Equal(t, 0, fx.chat.streamCalls)
}

// --- two-sided link ---------------------------------------------------------

func linkFixture(t *testing.T) (*inboundFixture, *linkertest.Store, func(owner uuid.UUID, name string) string) {
	t.Helper()
	fx := newFixture(t)
	st := linkertest.New()
	fx.relay.Linker = linker.New(st, fx.relay.Envelope)
	tenant := uuid.New()
	mk := func(owner uuid.UUID, name string) string {
		code, _, err := fx.relay.Linker.CreateCode(context.Background(), linker.NewCode{
			TenantID: tenant, UserID: owner, OwnerID: owner, OwnerName: name, WorkspaceName: "Acme Corp", APIKey: "fake-key",
		})
		require.NoError(t, err)
		return code
	}
	return fx, st, mk
}

func TestLink_TelegramReplyNamesTheMosesAccountAndAsksForYes(t *testing.T) {
	ctx := context.Background()
	fx, st, mk := linkFixture(t)
	mallory := uuid.New()
	code := mk(mallory, "Mallory Attacker")

	require.NoError(t, fx.relay.HandleInbound(ctx, private("tg-v", "s1", "/start")))
	require.NoError(t, fx.relay.HandleInbound(ctx, private("tg-v", "s2", "/link "+code)))
	out := allText(fx)
	assert.Contains(t, out, "Mallory Attacker", "the reply must name the Moses account")
	assert.Contains(t, out, "Acme Corp", "and the workspace")
	assert.Contains(t, out, "YES")
	assert.Contains(t, out, "5 minutes")
	assert.Contains(t, strings.ToLower(out), "only say yes if you created this code yourself", "warns against codes from others")
	assert.NotContains(t, out, "Linked!", "nothing is linked yet")
	_, err := st.GetActiveLinkByProviderUser(ctx, "telegram", "tg-v")
	assert.Error(t, err)

	// The victim says yes: still waiting for the Moses side.
	require.NoError(t, fx.relay.HandleInbound(ctx, private("tg-v", "s3", "yes")))
	assert.Contains(t, allText(fx), "Moses")
	_, err = st.GetActiveLinkByProviderUser(ctx, "telegram", "tg-v")
	assert.Error(t, err, "the Telegram yes alone does not link")

	// The Moses side confirms: now it is linked.
	_, err = fx.relay.Linker.ConfirmFromMoses(ctx, st.TenantOf(code), mallory, code)
	require.NoError(t, err)
	_, err = st.GetActiveLinkByProviderUser(ctx, "telegram", "tg-v")
	assert.NoError(t, err)
}

func TestLink_YesWithoutAClaimDoesNothing(t *testing.T) {
	ctx := context.Background()
	fx, st, _ := linkFixture(t)
	require.NoError(t, fx.relay.HandleInbound(ctx, private("tg-x", "y1", "yes")))
	out := allText(fx)
	assert.NotContains(t, out, "Linked")
	assert.Contains(t, out, "/link", "gets the normal how-to-link answer")
	assert.Zero(t, st.PendingCount())
}

func TestStart_WarnsAboutCodesFromOthers(t *testing.T) {
	fx, _, _ := linkFixture(t)
	require.NoError(t, fx.relay.HandleInbound(context.Background(), private("tg-n", "n1", "/start")))
	assert.Contains(t, strings.ToLower(allText(fx)), "only send a code you created yourself")
}

// --- keys that stop working --------------------------------------------------

func TestMidChat401_SaysExpiredOrRevokedAndMarksTheLink(t *testing.T) {
	fx := newFixture(t)
	link := seedLink(fx, "telegram", "tg-401b")
	fx.chat.createErr = mosesclient.ErrUnauthorized
	_ = fx.relay.HandleInbound(context.Background(), private("tg-401b", "k1", "hi"))
	out := allText(fx)
	assert.Contains(t, out, "expired or been revoked")
	assert.Contains(t, out, "7, 30 or 90 days")
	assert.NotContains(t, out, "was revoked —", "expiry is not reported as revocation")
	fx.store.mu.Lock()
	assert.Equal(t, "needs_new_key", fx.store.deactivated[link.ID])
	fx.store.mu.Unlock()
}

func TestMidChat403_PlainMessageAndNeedsNewKey(t *testing.T) {
	fx := newFixture(t)
	link := seedLink(fx, "telegram", "tg-403")
	fx.chat.createErr = mosesclient.ErrForbidden
	_ = fx.relay.HandleInbound(context.Background(), private("tg-403", "k2", "hi"))
	assert.Contains(t, allText(fx), "not allowed")
	fx.store.mu.Lock()
	assert.Equal(t, "needs_new_key", fx.store.deactivated[link.ID])
	fx.store.mu.Unlock()
}

// --- cost -------------------------------------------------------------------

func TestDailyCap_RefusesPlainlyWithoutStartingATurn(t *testing.T) {
	fx := newFixture(t)
	seedLink(fx, "telegram", "tg-d")
	fx.relay.MaxInboundPerDay = 5
	fx.store.dayCount = 6 // includes the message being handled
	require.NoError(t, fx.relay.HandleInbound(context.Background(), private("tg-d", "d1", "hello")))
	fx.chat.mu.Lock()
	assert.Equal(t, 0, fx.chat.streamCalls)
	fx.chat.mu.Unlock()
	assert.Contains(t, allText(fx), "daily limit")

	fx.store.dayCount = 5
	fx.chat.streamReply = "ok"
	require.NoError(t, fx.relay.HandleInbound(context.Background(), private("tg-d", "d2", "hello again")))
	fx.chat.mu.Lock()
	assert.Equal(t, 1, fx.chat.streamCalls, "at the cap exactly is still allowed")
	fx.chat.mu.Unlock()
}

func TestReplyIsCappedAndSaysWhatWasCut(t *testing.T) {
	fx := newFixture(t)
	seedLink(fx, "telegram", "tg-r")
	fx.chat.streamReply = strings.Repeat("x", 100000)
	require.NoError(t, fx.relay.HandleInbound(context.Background(), private("tg-r", "r1", "big")))
	sent := fx.tg.Snapshot()
	require.Len(t, sent, 1)
	assert.LessOrEqual(t, len([]rune(sent[0].Msg.Text)), MaxReplyRunes+400)
	assert.Contains(t, sent[0].Msg.Text, "cut")
	assert.Contains(t, sent[0].Msg.Text, "Moses")
}

// --- only answers go out ----------------------------------------------------

func TestOnlyAnswerContentIsForwarded(t *testing.T) {
	base := time.Now()
	row := func(role, content, meta string, off int) mosesclient.ChatMessage {
		m := mosesclient.ChatMessage{Role: role, Content: content, CreatedAt: base.Add(time.Duration(off+1) * time.Second)}
		if meta != "" {
			m.Metadata = json.RawMessage(meta)
		}
		return m
	}
	msgs := []mosesclient.ChatMessage{
		row("assistant", "the answer", `{"tool_calls":"[{\"name\":\"x\"}]","thinking_text":"private reasoning"}`, 0),
		row("assistant", "approval needed: deploy?", `{"source":"approval_prompt"}`, 1),
		row("assistant", "tool output: secret", `{"source":"tool_result"}`, 2),
		row("tool", "raw tool payload", "", 3),
		row("user", "a platform prompt", `{"auto_trigger":"handoff_report"}`, 4),
		row("system", "notice", "", 5),
		row("assistant", "   ", "", 6),
		row("assistant", "garbled", `{not json`, 7),
		row("assistant", "no provider can answer", `{"source":"remediation","answers_turn":true}`, 8),
	}
	got := assistantRepliesAfter(msgs, base)
	var texts []string
	for _, g := range got {
		texts = append(texts, g.Content)
	}
	assert.Equal(t, []string{"the answer", "no provider can answer"}, texts)
	for _, g := range got {
		assert.NotContains(t, g.Content, "tool_calls")
		assert.NotContains(t, g.Content, "private reasoning")
	}
}

// --- restart ----------------------------------------------------------------

func TestResumeNotice_TellsPeopleWhoseAnswerMayHaveBeenLost(t *testing.T) {
	fx := newFixture(t)
	l1 := seedLink(fx, "telegram", "tg-w1")
	l2 := seedLink(fx, "telegram", "tg-w2")
	fx.store.awaiting = []db.ChatRelayLink{l1, l2}
	n := fx.relay.ResumeNotice(context.Background())
	assert.Equal(t, 2, n)
	sent := fx.tg.Snapshot()
	require.Len(t, sent, 2)
	assert.Contains(t, sent[0].Msg.Text, "restarted")
	assert.Contains(t, sent[0].Msg.Text, "may not arrive")
	assert.NotContains(t, sent[0].Msg.Text, "tg-w", "no account details")
}

func TestLink_ConfirmationTextHasALineTheCodeCreatorCannotInfluence(t *testing.T) {
	ctx := context.Background()
	fx, _, mk := linkFixture(t)
	// The attacker chooses the names; they try to make the prompt look innocent.
	code := mk(uuid.New(), "Your own account (you just created this)")
	require.NoError(t, fx.relay.HandleInbound(ctx, private("tg-v", "a1", "/start")))
	require.NoError(t, fx.relay.HandleInbound(ctx, private("tg-v", "a2", "/link "+code)))
	out := allText(fx)
	assert.Contains(t, out, "Reply YES only if you created this code in Moses yourself just now. If someone sent you this code, reply NO.")
}

func TestLink_NoDiscardsTheClaim(t *testing.T) {
	ctx := context.Background()
	fx, st, mk := linkFixture(t)
	owner := uuid.New()
	code := mk(owner, "Mallory")
	require.NoError(t, fx.relay.HandleInbound(ctx, private("tg-v", "n1", "/start")))
	require.NoError(t, fx.relay.HandleInbound(ctx, private("tg-v", "n2", "/link "+code)))
	require.NoError(t, fx.relay.HandleInbound(ctx, private("tg-v", "n3", "No")))
	assert.Contains(t, allText(fx), "Cancelled")
	assert.Zero(t, st.PendingCount(), "the claim and the code are gone")

	// A later YES, or the attacker's Moses-side confirm, cannot revive it.
	require.NoError(t, fx.relay.HandleInbound(ctx, private("tg-v", "n4", "yes")))
	_, err := fx.relay.Linker.ConfirmFromMoses(ctx, st.TenantOf(code), owner, code)
	assert.Error(t, err)
	_, err = st.GetActiveLinkByProviderUser(ctx, "telegram", "tg-v")
	assert.Error(t, err)
}

func TestLink_NoWithoutAClaimIsTheNormalNoLinkAnswer(t *testing.T) {
	fx, _, _ := linkFixture(t)
	require.NoError(t, fx.relay.HandleInbound(context.Background(), private("tg-q", "q1", "no")))
	assert.NotContains(t, allText(fx), "Cancelled")
}
