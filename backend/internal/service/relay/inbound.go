// Inbound is the message dispatch path: provider webhook → Moses Manager
// → response back through the provider. The Sender (outbound.go) handles
// the egress half; this file owns command dispatch and conversation
// resolution.
//
// Delivery model (supersedes the notifyLink-load-bearing model of commit
// 9f64861): the relay fires the streaming chat invocation
// (StreamChatMessage) to kick off a Moses Manager turn, then OBTAINS THE
// TURN REPLY ITSELF by polling the conversation's persisted messages for
// the assistant answer and delivering it via Sender.SendToLink. The
// streaming path is kept because it is what routes every AI-provider
// type, including Anthropic OAuth subscriptions, which the synchronous
// /api/v1/ai/chat path structurally cannot serve (CHAT-6j4in).
//
// Why polling works: StreamChatMessage hits /api/v1/ai/chat/stream, which
// returns immediately and runs the turn in processChatInBackground on a
// server-side background context — the turn completes regardless of the
// HTTP connection and PERSISTS the assistant message to the conversation.
// So after firing the turn the relay can poll the conversation messages
// until the new assistant reply appears.
//
// notifyLink reverts to async follow-ups ONLY (work that finishes after
// the turn ends — a deployment, an autopilot run). It is no longer in the
// critical path of the basic turn reply, so a missed notifyLink call can
// no longer leave the user silent.
//
// Concurrency model: HandleInbound is safe to invoke from many goroutines
// at once. Telegram serialises a 1:1 chat by design, so concurrent turns
// for the same link do not happen in practice.
package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"moses-chat-bot/backend/internal/db"
	"moses-chat-bot/backend/internal/mosesclient"
	"moses-chat-bot/backend/internal/provider"
	"moses-chat-bot/backend/internal/provider/commands"
	"moses-chat-bot/backend/internal/service/crypto"
	"moses-chat-bot/backend/internal/service/linker"
)

// AutopilotService is the narrow surface inbound dispatch needs from the
// autopilot package. Declared here (rather than imported) to keep the
// relay → autopilot dependency one-directional — autopilot already pulls
// relay's Sender interface, so a reverse import would form a cycle.
type AutopilotService interface {
	Start(ctx context.Context, link *db.ChatRelayLink, providerChatID string) (string, error)
	Stop(ctx context.Context, link *db.ChatRelayLink, providerChatID string) (string, error)
	Status(ctx context.Context, link *db.ChatRelayLink, providerChatID string) (string, error)
}

// InboundStore is the narrow DB interface the inbound relay depends on.
// The concrete *db.Store satisfies it (compile-time check below).
type InboundStore interface {
	IsDuplicateInbound(ctx context.Context, linkID uuid.UUID, providerMessageID string) (bool, error)
	GetActiveLinkByProviderUser(ctx context.Context, providerName, providerUserID string) (*db.ChatRelayLink, error)
	DeactivateLink(ctx context.Context, tenantID uuid.UUID, id uuid.UUID, reason string) error
	InsertMessage(
		ctx context.Context,
		linkID uuid.UUID,
		direction string,
		providerMessageID *string,
		mosesConversationID *uuid.UUID,
		text string,
		metadata []byte,
		errMsg *string,
	) (uuid.UUID, error)
	GetOrCreate(ctx context.Context, linkID uuid.UUID, providerChatID string) (*db.ProviderChatState, error)
	UpdateConversationID(ctx context.Context, linkID uuid.UUID, providerChatID string, conversationID uuid.UUID) error
	ClearConversationID(ctx context.Context, linkID uuid.UUID, providerChatID string) error
	TouchLastUsed(ctx context.Context, tenantID uuid.UUID, id uuid.UUID) error
	CountInboundSince(ctx context.Context, tenantID, mosesUserID uuid.UUID, since time.Time) (int, error)
	ListLinksAwaitingAnswer(ctx context.Context, since time.Time) ([]db.ChatRelayLink, error)
}

// Compile-time guarantee that the concrete *db.Store satisfies the
// narrow InboundStore interface — drift in either side fails the build.
var _ InboundStore = (*db.Store)(nil)

// PerKeyChatClient builds an authenticated mosesclient for a single
// user's bearer key. Different links carry different keys, so we cannot
// reuse one client across users — but we DO reuse the underlying *http.Client.
//
// The relay invokes MM via StreamChatMessage: that POST returns once the
// platform has accepted the turn (the turn then runs in a server-side
// background goroutine, decoupled from the HTTP connection — see
// ai_chat_handlers.go StreamChatMessage). The streaming path routes every
// provider type including OAuth subscriptions; the synchronous path
// cannot (CHAT-6j4in). The relay then obtains the turn reply itself via
// GetConversationMessages — see dispatchToMM.
type PerKeyChatClient interface {
	CreateConversation(ctx context.Context, opts mosesclient.CreateConversationOpts) (*mosesclient.Conversation, error)
	StreamChatMessage(ctx context.Context, opts mosesclient.ChatStreamOpts) (*mosesclient.ChatStreamAck, error)
	GetConversationMessages(ctx context.Context, conversationID uuid.UUID, limit int) ([]mosesclient.ChatMessage, error)
}

// ChatClientFactory returns a PerKeyChatClient configured to authenticate
// outbound calls as the user identified by bearer. Production wires this
// to a closure around *mosesclient.Client.NewClient + BearerAuth.
type ChatClientFactory func(bearer string) PerKeyChatClient

// Polling defaults for harvesting the Moses Manager turn reply. The relay
// fires StreamChatMessage and then polls the conversation's persisted
// messages until the assistant answer for this turn appears.
const (
	// defaultPollInterval is the gap between conversation polls. A few
	// seconds keeps backend load low (one cheap GET per interval per
	// in-flight turn) while still feeling responsive on a chat UI.
	defaultPollInterval = 3 * time.Second

	// defaultPollTimeout caps how long the relay waits for the assistant
	// reply before giving the user a "still working" message. Moses
	// Manager turns are usually well under a minute; multi-tool agentic
	// loops can run longer, so we allow a few minutes. The turn keeps
	// running server-side past this — only the relay's wait ends.
	defaultPollTimeout = 4 * time.Minute
)

// InboundOpts configures the Inbound service.
type InboundOpts struct {
	// MaxConcurrent caps in-flight HandleInbound goroutines. The webhook
	// handler enforces the semaphore upstream; setting it here is
	// informational. Default 32.
	MaxConcurrent int

	// PollInterval is the gap between conversation polls while waiting
	// for the Moses Manager turn reply. Default defaultPollInterval.
	PollInterval time.Duration

	// PollTimeout caps the wait for the turn reply. On timeout the user
	// gets a brief "still working" message. Default defaultPollTimeout.
	PollTimeout time.Duration

	// Logger is required for diagnostics. main passes a configured
	// slog.Logger; tests may pass slog.New(slog.NewTextHandler(io.Discard, nil)).
	Logger *slog.Logger

	// StartAttempts bounds how often a turn start refused with a retry-safe
	// platform restart answer is repeated. Default 4.
	StartAttempts int

	// MaxPollBackoff caps the growing wait between failing conversation
	// polls. Default 30s.
	MaxPollBackoff time.Duration

	// FollowUpWindow is how long the relay keeps watching a conversation for
	// later answers (long work, hand-offs) after a turn. Default 20 minutes.
	FollowUpWindow time.Duration

	// MaxInboundPerMinute caps model turns per link (BYOK tokens are the
	// user's money; one chat must not drain them). Default 20.
	MaxInboundPerMinute int

	// MaxInboundPerDay caps model turns per Moses user per rolling 24 hours,
	// counted from the stored relay rows so a restart does not reset it. Default 300.
	MaxInboundPerDay int

	// Sleep waits d or until ctx ends. Default: a real timer. Tests inject a
	// recorder so nothing depends on wall-clock time.
	Sleep func(ctx context.Context, d time.Duration) error

	// Now is the clock for the inbound rate cap. Default time.Now.
	Now func() time.Time
}

// Inbound is the inbound dispatch service.
type Inbound struct {
	Store       InboundStore
	Sender      *Sender
	Envelope    *crypto.Envelope
	Linker      *linker.Linker
	Registry    *provider.Registry
	ChatFactory ChatClientFactory
	Logger      *slog.Logger

	// PollInterval / PollTimeout govern how the relay harvests the Moses
	// Manager turn reply from the conversation. Defaulted in NewInbound.
	PollInterval time.Duration
	PollTimeout  time.Duration

	StartAttempts       int
	MaxPollBackoff      time.Duration
	FollowUpWindow      time.Duration
	MaxInboundPerMinute int
	MaxInboundPerDay    int
	Sleep               func(ctx context.Context, d time.Duration) error
	Now                 func() time.Time

	limiter *inboundLimiter

	followMu sync.Mutex
	follows  map[string]*followUp
	bgCtx    context.Context

	// Autopilot is optional — when nil the /autopilot command surface
	// degrades to a "not configured" reply. main.go wires this; tests
	// substitute a fake.
	Autopilot AutopilotService
}

// NewInbound constructs the inbound service. ChatFactory is required for
// production; tests inject a fake to avoid network I/O.
func NewInbound(
	store InboundStore,
	sender *Sender,
	env *crypto.Envelope,
	link *linker.Linker,
	registry *provider.Registry,
	chatFactory ChatClientFactory,
	opts InboundOpts,
) *Inbound {
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	pollInterval := opts.PollInterval
	if pollInterval <= 0 {
		pollInterval = defaultPollInterval
	}
	pollTimeout := opts.PollTimeout
	if pollTimeout <= 0 {
		pollTimeout = defaultPollTimeout
	}
	in := &Inbound{
		Store:               store,
		Sender:              sender,
		Envelope:            env,
		Linker:              link,
		Registry:            registry,
		ChatFactory:         chatFactory,
		Logger:              logger,
		PollInterval:        pollInterval,
		PollTimeout:         pollTimeout,
		StartAttempts:       orDefaultInt(opts.StartAttempts, 4),
		MaxPollBackoff:      orDefaultDur(opts.MaxPollBackoff, 30*time.Second),
		FollowUpWindow:      orDefaultDur(opts.FollowUpWindow, 20*time.Minute),
		MaxInboundPerMinute: orDefaultInt(opts.MaxInboundPerMinute, 20),
		MaxInboundPerDay:    orDefaultInt(opts.MaxInboundPerDay, 300),
		Sleep:               opts.Sleep,
		Now:                 opts.Now,
		follows:             map[string]*followUp{},
		bgCtx:               context.Background(),
	}
	if in.Sleep == nil {
		in.Sleep = realSleep
	}
	if in.Now == nil {
		in.Now = time.Now
	}
	in.limiter = newInboundLimiter()
	return in
}

func orDefaultInt(v, d int) int {
	if v <= 0 {
		return d
	}
	return v
}

func orDefaultDur(v, d time.Duration) time.Duration {
	if v <= 0 {
		return d
	}
	return v
}

// realSleep waits d or until ctx ends.
func realSleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// SetBackgroundContext sets the context follow-up watchers run under (the
// app's lifetime); they must outlive the inbound call that started them.
func (i *Inbound) SetBackgroundContext(ctx context.Context) {
	i.followMu.Lock()
	i.bgCtx = ctx
	i.followMu.Unlock()
}

// HandleInbound is the core dispatch function. It is fire-and-forget from
// the webhook handler's perspective: errors here only flow to the
// structured log and (when meaningful to the user) to a chat reply. The
// HTTP webhook has already returned 200 to the provider.
func (i *Inbound) HandleInbound(ctx context.Context, msg provider.InboundMessage) error {
	logger := i.Logger.With(
		slog.String("provider", msg.Provider),
		slog.String("provider_user_id", msg.ProviderUserID),
		slog.String("provider_message_id", msg.ProviderMessageID),
	)

	// The bot acts only in a private chat with the linked person. A group (or
	// channel, or anything that is not the person's own 1:1 chat) gets one
	// sentence and nothing else: no link, account or state information, and the
	// message never reaches Moses under anyone's key.
	if !isPrivateChat(msg) {
		i.replyUnlinked(ctx, msg, "I only talk in a private chat. Message me directly.")
		return nil
	}

	// Parse the command up front — /start and /link are BOOTSTRAP commands
	// that must work before any link exists (/link is what creates one).
	cmd, parseErr := commands.Parse(msg.Text)

	// 1. Resolve link
	link, err := i.Store.GetActiveLinkByProviderUser(ctx, msg.Provider, msg.ProviderUserID)
	if err != nil && !db.IsNoRows(err) {
		logger.Error("resolve link", slog.String("err", err.Error()))
		return fmt.Errorf("relay: resolve link: %w", err)
	}

	// 2. No link yet — only the bootstrap commands /start and /link are
	//    actionable. /link is what CREATES the link, so it cannot itself
	//    require one to already exist.
	if link == nil {
		return i.handleUnlinked(ctx, msg, cmd, parseErr, logger)
	}
	logger = logger.With(slog.String("link_id", link.ID.String()))

	// 2. Dedup
	if msg.ProviderMessageID != "" {
		dup, err := i.Store.IsDuplicateInbound(ctx, link.ID, msg.ProviderMessageID)
		if err != nil {
			logger.Warn("dedup check failed", slog.String("err", err.Error()))
		} else if dup {
			logger.Info("inbound dedup skip")
			return nil
		}
	}

	// 3. Persist inbound row up front — audit anchor.
	inboundMeta := buildInboundMetadata(msg)
	pmid := msg.ProviderMessageID
	var pmidPtr *string
	if pmid != "" {
		pmidPtr = &pmid
	}
	if _, err := i.Store.InsertMessage(ctx, link.ID, "in", pmidPtr, nil, msg.Text, inboundMeta, nil); err != nil {
		logger.Warn("persist inbound row failed", slog.String("err", err.Error()))
		// continue anyway — losing audit must not block the user response.
	}
	_ = i.Store.TouchLastUsed(ctx, link.TenantID, link.ID)

	// 4. Slash command dispatch (cmd/parseErr were parsed at the top).
	// A clean parse (parseErr == nil) AND a recognised verb with bad args
	// (ErrInvalidArgs — e.g. "/autopilot wat") both carry a usable Verb, so
	// both are dispatched: the user gets a command reply (a usage hint for
	// bad args) instead of having a "/command ..." message silently
	// forwarded to Moses Manager.
	if parseErr == nil || errors.Is(parseErr, commands.ErrInvalidArgs) {
		handled, err := i.dispatchCommand(ctx, link, msg, cmd)
		if err != nil {
			logger.Warn("command dispatch failed", slog.String("verb", cmd.Verb), slog.String("err", err.Error()))
		}
		if handled {
			return nil
		}
		// fall through (e.g. /tickets, /status — converted to MM prompts)
	} else if errors.Is(parseErr, commands.ErrNotACommand) {
		// not a command — fall through to MM
	} else {
		// Unknown slash command (ErrUnknownCommand) — let MM interpret it.
		logger.Debug("command parse non-fatal", slog.String("err", parseErr.Error()))
	}

	// 5. MM dispatch
	return i.dispatchToMM(ctx, link, msg, logger)
}

// dispatchCommand handles slash commands. Returns (handled=true) when the
// command produced its own reply and MM should NOT be invoked; returns
// (handled=false) when the command falls through to MM (e.g. /tickets,
// /status are formatted as MM prompts).
func (i *Inbound) dispatchCommand(
	ctx context.Context,
	link *db.ChatRelayLink,
	msg provider.InboundMessage,
	cmd commands.Command,
) (bool, error) {
	switch cmd.Verb {
	case "/start":
		i.Linker.RegisterKnown(msg.Provider, msg.ProviderUserID)
		return true, i.replyText(ctx, link, "Welcome! Send `/link <code>` from your Moses UI to connect this chat to your account.")

	case "/link":
		// Already linked (we resolved link above), but support relink-by-code
		// anyway: the linker call below will error if already-linked.
		return true, i.handleLinkCommand(ctx, link, msg, cmd)

	case "/unlink":
		if err := i.Linker.Unlink(ctx, link.TenantID, link.MosesUserID, link.ID); err != nil {
			_ = i.replyText(ctx, link, "Failed to unlink. Please try again or remove the link from your Moses UI.")
			return true, err
		}
		return true, i.replyText(ctx, link, "Unlinked. Your messages will no longer reach Moses until you relink.")

	case "/help":
		return true, i.replyText(ctx, link, helpText())

	case "/clear":
		// Ensure the chat-state row exists, then null its conversation id
		// so the next inbound message opens a fresh Moses thread.
		if _, err := i.Store.GetOrCreate(ctx, link.ID, msg.ProviderChatID); err != nil {
			return true, fmt.Errorf("relay: /clear getOrCreate: %w", err)
		}
		if err := i.Store.ClearConversationID(ctx, link.ID, msg.ProviderChatID); err != nil {
			return true, fmt.Errorf("relay: /clear reset conv: %w", err)
		}
		return true, i.replyText(ctx, link, "Fresh conversation started. Your next message will open a new Moses thread.")

	case "/use":
		return true, i.replyText(ctx, link, "Multi-tenant switching is not yet supported. Re-link from the target workspace's Moses UI to switch.")

	case "/dnd":
		return true, i.replyText(ctx, link, fmt.Sprintf("Do-not-disturb wiring is pending (T-PUSH-1 / T-AUTOPILOT-1). Args were: %s", strings.Join(cmd.Args, " ")))

	case "/autopilot":
		if i.Autopilot == nil {
			return true, i.replyText(ctx, link, "Autopilot service not configured.")
		}
		if len(cmd.Args) == 0 {
			return true, i.replyText(ctx, link, "Usage: /autopilot start|stop|status")
		}
		var (
			reply string
			err   error
		)
		// Lowercase the subcommand — Parse keeps args verbatim and mobile
		// keyboards autocapitalise ("/autopilot Start").
		switch strings.ToLower(cmd.Args[0]) {
		case "start":
			reply, err = i.Autopilot.Start(ctx, link, msg.ProviderChatID)
		case "stop":
			reply, err = i.Autopilot.Stop(ctx, link, msg.ProviderChatID)
		case "status":
			reply, err = i.Autopilot.Status(ctx, link, msg.ProviderChatID)
		default:
			return true, i.replyText(ctx, link, "Usage: /autopilot start|stop|status")
		}
		if err != nil {
			return true, i.replyText(ctx, link, "Autopilot error: "+err.Error())
		}
		return true, i.replyText(ctx, link, reply)

	case "/tickets":
		// Rewrite as an MM prompt.
		msg.Text = "List my open tickets."
		return false, nil

	case "/status":
		msg.Text = "Show me my Moses workspace status (active deployments, in-flight tickets, running agents)."
		return false, nil
	}
	// Unknown / unparsed: let MM see it.
	return false, nil
}

// handleLinkCommand processes /link <code>. The user is already linked
// (we resolved a link before dispatch), but Telegram users may resend the
// command — return a friendly explanation rather than an error.
func (i *Inbound) handleLinkCommand(
	ctx context.Context,
	link *db.ChatRelayLink,
	_ provider.InboundMessage,
	_ commands.Command,
) error {
	return i.replyText(ctx, link, "You're already linked. Send `/unlink` first if you want to relink to a different account.")
}

// isPrivateChat reports whether the message arrived in the sender's own 1:1
// chat. Fail closed: a provider that says "private" must also address the chat
// by the sender's own id (Telegram: chat id == user id in a private chat).
func isPrivateChat(msg provider.InboundMessage) bool {
	if msg.ChatType != "" && msg.ChatType != "private" {
		return false
	}
	if msg.Provider == "telegram" && msg.ProviderChatID != msg.ProviderUserID {
		return false
	}
	return true
}

// isYes reports whether the text is the one-word confirmation.
func isYes(text string) bool {
	return strings.EqualFold(strings.TrimSpace(text), "yes")
}

// handleUnlinked processes a message from a provider user with no active
// link. Only /start, /link <code> and the confirming "yes" are actionable.
func (i *Inbound) handleUnlinked(
	ctx context.Context,
	msg provider.InboundMessage,
	cmd commands.Command,
	parseErr error,
	logger *slog.Logger,
) error {
	if parseErr == nil && cmd.Verb == "/start" {
		i.Linker.RegisterKnown(msg.Provider, msg.ProviderUserID)
		i.replyUnlinked(ctx, msg, "Welcome! Create a code in the Chat Bot Bridge app in Moses, then send `/link <code>` here. Only send a code you created yourself: anyone who gives you a code is asking you to connect your messages to THEIR Moses account.")
		return nil
	}
	if parseErr == nil && cmd.Verb == "/link" {
		if len(cmd.Args) == 0 {
			i.replyUnlinked(ctx, msg, "Usage: `/link <code>`. Create the code in the Chat Bot Bridge app in Moses first.")
			return nil
		}
		i.replyUnlinked(ctx, msg, i.claimLink(ctx, msg, cmd.Args[0], logger))
		return nil
	}
	if strings.EqualFold(strings.TrimSpace(msg.Text), "no") {
		if err := i.Linker.DiscardClaim(ctx, msg.Provider, msg.ProviderUserID); err == nil {
			i.replyUnlinked(ctx, msg, "Cancelled. Nothing was linked and the code is discarded. If someone sent you that code, do not use codes from others.")
			return nil
		}
	}
	if isYes(msg.Text) {
		if reply, ok := i.confirmLink(ctx, msg, logger); ok {
			i.replyUnlinked(ctx, msg, reply)
			return nil
		}
	}
	i.sendNoLinkReply(ctx, msg)
	return nil
}

// claimLink runs /link <code> for a not-yet-linked provider user. It binds
// NOTHING: it names the Moses account and workspace the code belongs to and asks
// the person to confirm. The link goes live only after this chat's own "YES" AND
// the code owner's confirmation in Moses.
func (i *Inbound) claimLink(
	ctx context.Context,
	msg provider.InboundMessage,
	code string,
	logger *slog.Logger,
) string {
	pl, err := i.Linker.ClaimCode(ctx, code, msg.Provider, msg.ProviderUserID, msg.ProviderUserName)
	if err != nil {
		switch {
		case errors.Is(err, linker.ErrUnknownUser):
			return "Send `/start` first, then `/link <code>`."
		case errors.Is(err, linker.ErrLockedOut):
			return "Too many failed attempts. Please wait a few minutes, then try again."
		case errors.Is(err, linker.ErrInvalidCode):
			return "That code is invalid. Create a fresh one in the Chat Bot Bridge app in Moses and send `/link <code>` again."
		case errors.Is(err, linker.ErrExpired):
			return "That code has expired (codes last 60 seconds). Create a fresh one and send `/link <code>` again."
		case errors.Is(err, linker.ErrAlreadyLinked):
			return "This Telegram account is already linked. Send `/unlink` first to link a different account."
		default:
			logger.Error("claim link", slog.String("err", err.Error()))
			return "Something went wrong. Please try again in a moment."
		}
	}
	return fmt.Sprintf(`Link this Telegram account to the Moses account "%s" in workspace "%s"?

Only say yes if you created this code yourself, in your own Moses. If someone else gave you this code, do not continue: they could read everything you write here.

Reply YES only if you created this code in Moses yourself just now. If someone sent you this code, reply NO.\n\nYou have 5 minutes; if you do nothing, the code is discarded.`, deref(pl.MosesUserName, "unnamed account"), deref(pl.WorkspaceName, "unnamed workspace"))
}

// confirmLink handles the chat's own "yes" for a code this account claimed. ok is
// false when there is nothing to confirm (the normal no-link answer follows).
func (i *Inbound) confirmLink(ctx context.Context, msg provider.InboundMessage, logger *slog.Logger) (string, bool) {
	out, err := i.Linker.ConfirmFromProvider(ctx, msg.Provider, msg.ProviderUserID)
	if err != nil {
		switch {
		case errors.Is(err, linker.ErrNothingToConfirm):
			return "", false
		case errors.Is(err, linker.ErrExpired):
			return "That code has expired. Create a fresh one in the Chat Bot Bridge app in Moses and send `/link <code>` again.", true
		default:
			logger.Error("confirm link", slog.String("err", err.Error()))
			return "Something went wrong. Please try again in a moment.", true
		}
	}
	if out.Linked != nil {
		logger.Info("link completed", slog.String("link_id", out.Linked.ID.String()))
		return fmt.Sprintf(`Linked to "%s" in workspace "%s". Send me anything to talk to Moses Manager. If this is not what you wanted, send /unlink.`,
			deref(out.Pending.MosesUserName, "your account"), deref(out.Pending.WorkspaceName, "your workspace")), true
	}
	return "Thanks. One more step: open the Chat Bot Bridge app in Moses and confirm that this Telegram account may link. Until you do, nothing is connected.", true
}

func deref(s *string, fallback string) string {
	if s == nil || strings.TrimSpace(*s) == "" {
		return fallback
	}
	return *s
}

// replyText is the shared helper every command branch funnels through to
// send a plain-text response. Centralising the OutboundMessage construction
// keeps the dispatch loop terse and ensures any future cross-cutting
// concern (markdown rendering, reply-threading) has one call site to
// touch.
func (i *Inbound) replyText(ctx context.Context, link *db.ChatRelayLink, text string) error {
	_, err := i.Sender.SendToLink(ctx, link, provider.OutboundMessage{Text: text}, nil)
	return err
}

// buildRelayPrompt wraps the person's chat message with relay context for
// Moses Manager. The relay delivers every answer in the conversation back to
// the chat itself (the first one and any later ones), so Manager just answers.
//
// It deliberately does NOT point Manager at the bot's own notifyLink App Tool:
// a conversation the bot creates starts with no App Tools scope (the person
// switches apps on in Moses), so the tool is not reachable from it, and a
// promise the chat cannot keep helps nobody.
func buildRelayPrompt(msg provider.InboundMessage) string {
	return fmt.Sprintf(`[moses-chat-bot relay context]
This message was relayed from a %s chat on a phone by the Moses chat-bot app.
Your answers in this conversation, now and later, are delivered back to that
chat automatically: just answer normally, in short plain text, and do NOT call
a tool to message the chat. The person cannot approve held actions from the
chat: if something needs approval, say so and tell them to approve it in Moses.

User's message:
%s`, capitalize(msg.Provider), msg.Text)
}

// dispatchToMM resolves the per-chat conversation, fires a streaming Moses
// Manager turn, then OBTAINS THE TURN REPLY ITSELF by polling the
// conversation's persisted messages and delivers it via Sender.SendToLink.
//
// The streaming invocation (StreamChatMessage) is mandatory: it routes
// every AI-provider type, whereas the synchronous /api/v1/ai/chat path
// 500s for Anthropic OAuth subscriptions (CHAT-6j4in), the primary case
// the relay must serve. The platform acknowledges the POST immediately
// and runs the agentic loop in a server-side background goroutine,
// persisting the assistant turn to the conversation when it completes.
//
// Restarts: a refusal the platform marks retry-safe (nothing ran) is retried
// a few times with backoff; a call a restart cut (outcome unknown) is NEVER
// resent: the person is told it may or may not have arrived.
func (i *Inbound) dispatchToMM(
	ctx context.Context,
	link *db.ChatRelayLink,
	msg provider.InboundMessage,
	logger *slog.Logger,
) error {
	if !i.limiter.allow(link.ID, i.Now(), i.MaxInboundPerMinute) {
		logger.Warn("inbound rate cap reached", slog.Int("per_minute", i.MaxInboundPerMinute))
		_, _ = i.Sender.SendToLink(ctx, link, provider.OutboundMessage{
			Text: fmt.Sprintf("You're sending messages faster than I relay them (limit %d per minute). Wait a moment, then send it again.", i.MaxInboundPerMinute),
		}, nil)
		return nil
	}

	if i.MaxInboundPerDay > 0 {
		n, cerr := i.Store.CountInboundSince(ctx, link.TenantID, link.MosesUserID, i.Now().Add(-24*time.Hour))
		if cerr != nil {
			logger.Warn("daily count failed; allowing this turn", slog.String("err", cerr.Error()))
		} else if n > i.MaxInboundPerDay { // the message being handled is already stored
			logger.Warn("daily cap reached", slog.Int("per_day", i.MaxInboundPerDay))
			_, _ = i.Sender.SendToLink(ctx, link, provider.OutboundMessage{
				Text: fmt.Sprintf("You have reached the daily limit of %d messages to Moses through this chat. It resets as older messages age past 24 hours; you can keep working in Moses itself.", i.MaxInboundPerDay),
			}, nil)
			return nil
		}
	}

	// A new message ends any follow-up watcher on this chat: this turn's own
	// wait delivers its answer.
	i.cancelFollowUp(link.ID, msg.ProviderChatID)

	// Decrypt the user's API key.
	plaintext, err := i.Envelope.Decrypt(link.TenantID, link.EncryptedAPIKey, link.EncryptionKeyID)
	if err != nil {
		logger.Error("decrypt api key", slog.String("err", err.Error()))
		_, _ = i.Sender.SendToLink(ctx, link, provider.OutboundMessage{
			Text: "Internal error decrypting your stored credentials. Please re-link from the Moses UI.",
		}, nil)
		return err
	}
	bearer := string(plaintext)

	chatClient := i.ChatFactory(bearer)

	// Resolve or create conversation.
	state, err := i.Store.GetOrCreate(ctx, link.ID, msg.ProviderChatID)
	if err != nil {
		return fmt.Errorf("relay: get/create chat state: %w", err)
	}

	var conversationID uuid.UUID
	if state.MosesConversationID != nil {
		conversationID = *state.MosesConversationID
	} else {
		title := fmt.Sprintf("%s: %s", capitalize(msg.Provider), msg.ProviderUserID)
		conv, err := chatClient.CreateConversation(ctx, mosesclient.CreateConversationOpts{
			Title:  &title,
			Source: "chat-bot-bridge",
		})
		if err != nil {
			if isKeyFailure(err) {
				i.handleKeyFailure(ctx, link, err, logger)
				return err
			}
			return fmt.Errorf("relay: create conversation: %w", err)
		}
		conversationID = conv.ID
		if err := i.Store.UpdateConversationID(ctx, link.ID, msg.ProviderChatID, conversationID); err != nil {
			logger.Warn("persist conversation id", slog.String("err", err.Error()))
		}
	}
	logger = logger.With(slog.String("conversation_id", conversationID.String()))

	// Record a baseline BEFORE firing the turn: the newest message already
	// in the conversation. The turn reply is the first assistant message
	// that appears after this baseline. For a fresh conversation the
	// baseline is the zero time, so any assistant message qualifies.
	baseline, err := i.latestMessageTime(ctx, chatClient, conversationID)
	if err != nil {
		if isKeyFailure(err) {
			i.handleKeyFailure(ctx, link, err, logger)
			return err
		}
		// A non-fatal baseline read failure (transient 5xx, fresh
		// conversation 404) must not block the turn: fall back to the
		// zero time and let the poller pick the first assistant message.
		logger.Warn("baseline read failed; using zero baseline", slog.String("err", err.Error()))
		baseline = time.Time{}
	}

	err = i.startTurn(ctx, chatClient, mosesclient.ChatStreamOpts{
		Message:        buildRelayPrompt(msg),
		ConversationID: conversationID.String(),
	}, logger)
	if err != nil {
		if isKeyFailure(err) {
			i.handleKeyFailure(ctx, link, err, logger)
			return err
		}
		logger.Error("start MM turn failed", slog.String("err", err.Error()))
		_, _ = i.Sender.SendToLink(ctx, link, provider.OutboundMessage{Text: startFailureText(err)}, &conversationID)
		return err
	}
	logger.Info("MM turn started; polling conversation for reply")

	reply, repliedAt, err := i.pollForReply(ctx, chatClient, link, conversationID, baseline, logger)
	if err != nil {
		if isKeyFailure(err) {
			i.handleKeyFailure(ctx, link, err, logger)
			return err
		}
		if errors.Is(err, errPollTimeout) {
			logger.Warn("MM reply poll timed out; following up in the background")
			_, _ = i.Sender.SendToLink(ctx, link, provider.OutboundMessage{
				Text: "Moses is still working on this. I'll send the answer here when it's ready.",
			}, &conversationID)
			i.startFollowUp(link, msg.ProviderChatID, chatClient, conversationID, baseline, logger)
			return nil
		}
		// Context cancellation or a persistent poll error.
		logger.Error("poll for MM reply failed", slog.String("err", err.Error()))
		return err
	}

	if _, err := i.Sender.SendToLink(ctx, link, provider.OutboundMessage{Text: capReply(reply)}, &conversationID); err != nil {
		logger.Error("deliver MM reply failed", slog.String("err", err.Error()))
		return err
	}
	logger.Info("MM reply delivered")
	// Later answers (a hand-off report, work that finishes after the reply)
	// arrive as further assistant rows; keep watching for them for a while.
	i.startFollowUp(link, msg.ProviderChatID, chatClient, conversationID, repliedAt, logger)
	return nil
}

// startTurn fires the streaming turn. A retry-safe restart refusal (the
// platform says nothing ran) is retried with backoff up to StartAttempts; any
// other failure is returned at once, in particular a cut call (outcome
// unknown) is never repeated.
func (i *Inbound) startTurn(ctx context.Context, c PerKeyChatClient, opts mosesclient.ChatStreamOpts, logger *slog.Logger) error {
	var err error
	for attempt := 1; attempt <= i.StartAttempts; attempt++ {
		if _, err = c.StreamChatMessage(ctx, opts); err == nil {
			return nil
		}
		if !mosesclient.IsRetrySafe(err) || attempt == i.StartAttempts {
			return err
		}
		wait := startBackoff(attempt, mosesclient.RetryAfterSeconds(err))
		logger.Warn("platform restarting; retrying turn start",
			slog.Int("attempt", attempt), slog.Duration("wait", wait))
		if serr := i.Sleep(ctx, wait); serr != nil {
			return serr
		}
	}
	return err
}

// startBackoff is the platform's Retry-After when it gave one, else
// 1s, 2s, 4s ... capped at 20s.
func startBackoff(attempt, retryAfterSeconds int) time.Duration {
	if retryAfterSeconds > 0 {
		return time.Duration(retryAfterSeconds) * time.Second
	}
	d := time.Second << (attempt - 1)
	if d > 20*time.Second {
		d = 20 * time.Second
	}
	return d
}

// startFailureText is what the person is told when the turn could not be
// started. It never claims "not delivered" unless the platform said nothing ran.
func startFailureText(err error) string {
	switch {
	case mosesclient.OutcomeUnknown(err):
		return "Moses restarted for an update while it was taking your message, so it may or may not have arrived. Check in Moses before sending it again."
	case errors.Is(err, mosesclient.ErrServerRestarting):
		return "Moses is restarting for an update and did not take your message. Please send it again in a minute."
	default:
		return "I couldn't reach Moses just now. Your message may not have arrived; check in Moses before sending it again."
	}
}

// errPollTimeout is the sentinel pollForReply returns when the assistant
// reply does not appear before PollTimeout. dispatchToMM maps it to a
// brief "still working" message rather than treating it as an error.
var errPollTimeout = errors.New("relay: timed out waiting for MM reply")

// latestMessageTime returns the CreatedAt of the newest message currently
// in the conversation, or the zero time when the conversation is empty or
// does not exist yet (404). It is the pre-turn baseline: the assistant
// reply is the first message newer than this.
func (i *Inbound) latestMessageTime(
	ctx context.Context,
	chatClient PerKeyChatClient,
	conversationID uuid.UUID,
) (time.Time, error) {
	// limit=1 is enough: the platform returns the most recent rows in
	// chronological order, so a 1-row page is the single newest message.
	msgs, err := chatClient.GetConversationMessages(ctx, conversationID, 1)
	if err != nil {
		if errors.Is(err, mosesclient.ErrNotFound) {
			return time.Time{}, nil
		}
		return time.Time{}, err
	}
	if len(msgs) == 0 {
		return time.Time{}, nil
	}
	return msgs[len(msgs)-1].CreatedAt, nil
}

// nextPollWait is the wait after a poll: the normal interval after a good
// one; after a failing one it doubles up to max, and never undercuts the
// platform's Retry-After.
func nextPollWait(prev, interval, max time.Duration, err error) time.Duration {
	if err == nil {
		return interval
	}
	next := prev * 2
	if next < interval {
		next = interval
	}
	if next > max {
		next = max
	}
	if ra := time.Duration(mosesclient.RetryAfterSeconds(err)) * time.Second; ra > next {
		next = ra
	}
	return next
}

// pollForReply polls the conversation until a real assistant message strictly
// newer than baseline appears, then returns its text and time. It returns
// errPollTimeout when PollTimeout elapses first, ErrUnauthorized when the key
// is revoked mid-poll, or a context error on cancellation.
//
// Transient poll errors (5xx, a restarting platform, network blips) are
// logged and retried with growing, capped waits: a single bad GET must not
// abandon a turn whose reply may already be on the way, and a restarting
// platform must not be hammered. Only a revoked key or cancellation stops the
// loop early.
func (i *Inbound) pollForReply(
	ctx context.Context,
	chatClient PerKeyChatClient,
	link *db.ChatRelayLink,
	conversationID uuid.UUID,
	baseline time.Time,
	logger *slog.Logger,
) (string, time.Time, error) {
	pollCtx, cancel := context.WithTimeout(ctx, i.PollTimeout)
	defer cancel()

	wait := i.PollInterval
	for {
		msgs, err := chatClient.GetConversationMessages(pollCtx, conversationID, 50)
		if err != nil {
			if isKeyFailure(err) {
				return "", time.Time{}, err
			}
			if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
				if ctx.Err() == nil {
					return "", time.Time{}, errPollTimeout
				}
				return "", time.Time{}, ctx.Err()
			}
			logger.Warn("conversation poll error; backing off", slog.String("err", err.Error()))
		} else if replies := assistantRepliesAfter(msgs, baseline); len(replies) > 0 {
			last := replies[len(replies)-1]
			return last.Content, last.CreatedAt, nil
		}

		wait = nextPollWait(wait, i.PollInterval, i.MaxPollBackoff, err)
		if serr := i.Sleep(pollCtx, wait); serr != nil {
			if ctx.Err() != nil {
				return "", time.Time{}, ctx.Err()
			}
			return "", time.Time{}, errPollTimeout
		}
	}
}

// MaxReplyRunes caps one answer sent to the chat (about five Telegram messages).
// What is cut is said, with a pointer to Moses.
const MaxReplyRunes = 20000

func capReply(text string) string {
	r := []rune(text)
	if len(r) <= MaxReplyRunes {
		return text
	}
	return string(r[:MaxReplyRunes]) + fmt.Sprintf("\n\n[Answer cut after %d of %d characters. Open the conversation in Moses for the rest.]", MaxReplyRunes, len(r))
}

// isAnswer is an ALLOW-list: only the assistant's own answer text goes to the
// chat. Everything else is dropped: system and tool rows, platform-written rows
// (approval prompts, status and hand-off notices carry metadata.source), prompts
// the platform injected as user rows, empty or unreadable rows. Tool-call
// payloads and thinking text live in metadata and are never read. The one
// platform-written row that IS an answer is marked answers_turn (the platform's
// own IsPlatformNotice makes the same exception).
func isAnswer(m mosesclient.ChatMessage) bool {
	if m.Role != "assistant" || strings.TrimSpace(m.Content) == "" {
		return false
	}
	if len(m.Metadata) == 0 {
		return true
	}
	var meta struct {
		Source      string `json:"source"`
		AnswersTurn bool   `json:"answers_turn"`
	}
	if json.Unmarshal(m.Metadata, &meta) != nil {
		return false
	}
	return strings.TrimSpace(meta.Source) == "" || meta.AnswersTurn
}

// assistantRepliesAfter returns, in order, the real assistant answers strictly
// newer than baseline.
func assistantRepliesAfter(msgs []mosesclient.ChatMessage, baseline time.Time) []mosesclient.ChatMessage {
	var out []mosesclient.ChatMessage
	for _, m := range msgs {
		if !isAnswer(m) || !m.CreatedAt.After(baseline) {
			continue
		}
		out = append(out, m)
	}
	return out
}

// newestAssistantAfter returns the text of the newest real assistant answer
// strictly newer than baseline. ok is false when there is none.
func newestAssistantAfter(msgs []mosesclient.ChatMessage, baseline time.Time) (string, bool) {
	replies := assistantRepliesAfter(msgs, baseline)
	if len(replies) == 0 {
		return "", false
	}
	return replies[len(replies)-1].Content, true
}

// followUp is one running watcher; the pointer identifies it in the map.
type followUp struct{ cancel context.CancelFunc }

func followKey(linkID uuid.UUID, chatID string) string { return linkID.String() + "|" + chatID }

func (i *Inbound) cancelFollowUp(linkID uuid.UUID, chatID string) {
	i.followMu.Lock()
	defer i.followMu.Unlock()
	if f, ok := i.follows[followKey(linkID, chatID)]; ok {
		f.cancel()
		delete(i.follows, followKey(linkID, chatID))
	}
}

// StopFollowUps ends every follow-up watcher (shutdown, tests).
func (i *Inbound) StopFollowUps() {
	i.followMu.Lock()
	defer i.followMu.Unlock()
	for k, f := range i.follows {
		f.cancel()
		delete(i.follows, k)
	}
}

// startFollowUp watches the conversation for later assistant answers for
// FollowUpWindow and delivers each once. One watcher per chat; it ends when
// the window closes, a newer message arrives, or the key is revoked.
func (i *Inbound) startFollowUp(
	link *db.ChatRelayLink,
	chatID string,
	chatClient PerKeyChatClient,
	conversationID uuid.UUID,
	after time.Time,
	logger *slog.Logger,
) {
	i.followMu.Lock()
	base := i.bgCtx
	ctx, cancel := context.WithTimeout(base, i.FollowUpWindow)
	key := followKey(link.ID, chatID)
	if prev, ok := i.follows[key]; ok {
		prev.cancel()
	}
	me := &followUp{cancel: cancel}
	i.follows[key] = me
	i.followMu.Unlock()

	linkCopy := *link
	go func() {
		defer func() {
			cancel()
			i.followMu.Lock()
			// Only forget the entry if it is still ours.
			if cur, ok := i.follows[key]; ok && cur == me {
				delete(i.follows, key)
			}
			i.followMu.Unlock()
		}()
		baseline := after
		wait := followUpInterval(i.PollInterval)
		for {
			msgs, err := chatClient.GetConversationMessages(ctx, conversationID, 50)
			if err != nil {
				if isKeyFailure(err) {
					i.handleKeyFailure(ctx, &linkCopy, err, logger)
					return
				}
				if ctx.Err() != nil {
					return
				}
				logger.Warn("follow-up poll error; backing off", slog.String("err", err.Error()))
			} else {
				for _, m := range assistantRepliesAfter(msgs, baseline) {
					if _, serr := i.Sender.SendToLink(ctx, &linkCopy, provider.OutboundMessage{Text: capReply(m.Content)}, &conversationID); serr != nil {
						logger.Warn("follow-up delivery failed", slog.String("err", serr.Error()))
					}
					baseline = m.CreatedAt
				}
			}
			wait = nextPollWait(wait, followUpInterval(i.PollInterval), i.MaxPollBackoff, err)
			if serr := i.Sleep(ctx, wait); serr != nil {
				return
			}
		}
	}()
}

// followUpInterval is slower than the live poll: nobody is waiting on it.
func followUpInterval(poll time.Duration) time.Duration {
	if d := poll * 5; d > poll {
		return d
	}
	return poll
}

// isKeyFailure: the platform refused the person's key (401: expired, revoked or
// never valid) or the key's owner may no longer use chat (403).
func isKeyFailure(err error) bool {
	return errors.Is(err, mosesclient.ErrUnauthorized) || errors.Is(err, mosesclient.ErrForbidden)
}

// handleKeyFailure marks the link "needs a new key" (the stored key is wiped by
// the deactivation) and tells the person plainly. A 401 is reported as expired
// OR revoked: the bot cannot tell them apart and keys do expire (7, 30 or 90 days).
func (i *Inbound) handleKeyFailure(ctx context.Context, link *db.ChatRelayLink, err error, logger *slog.Logger) {
	if derr := i.Store.DeactivateLink(ctx, link.TenantID, link.ID, "needs_new_key"); derr != nil {
		logger.Warn("deactivate link", slog.String("err", derr.Error()))
	}
	text := "Your Moses key has expired or been revoked (keys last 7, 30 or 90 days). Create a new one in Moses, Settings, API keys, then link this chat again."
	if errors.Is(err, mosesclient.ErrForbidden) {
		text = "Moses says you are not allowed to chat with this key (your AI permission may have changed). Check with your workspace admin, then create a new key in Moses and link this chat again."
	}
	_, _ = i.Sender.SendToLink(ctx, link, provider.OutboundMessage{Text: text}, nil)
}

// replyUnlinked sends a plain-text reply to a provider user who has no link
// row to anchor to. NOT persisted — there is no link to attach the audit
// row to. Goes straight to the provider adapter.
func (i *Inbound) replyUnlinked(ctx context.Context, msg provider.InboundMessage, text string) {
	p, ok := i.Registry.Get(msg.Provider)
	if !ok {
		i.Logger.Warn("unlinked reply but provider not registered", slog.String("provider", msg.Provider))
		return
	}
	chat := provider.ChatRef{Provider: msg.Provider, ProviderChatID: msg.ProviderChatID}
	if err := p.SendMessage(ctx, chat, provider.OutboundMessage{Text: text}); err != nil {
		i.Logger.Warn("unlinked reply failed", slog.String("err", err.Error()))
	}
}

// sendNoLinkReply replies to an unrecognised provider user with the linking
// instructions: register with /start, then claim a code with /link.
func (i *Inbound) sendNoLinkReply(ctx context.Context, msg provider.InboundMessage) {
	i.replyUnlinked(ctx, msg, "I don't recognise this chat yet. Send `/start`, then generate a 6-digit code in your Moses chat-bot app and send `/link <code>` here to connect.")
}

// buildInboundMetadata captures provider context that may be useful for
// later audit/debugging. Attachments and the raw JSON go here.
func buildInboundMetadata(msg provider.InboundMessage) []byte {
	m := map[string]interface{}{
		"received_at":      msg.ReceivedAt.UTC().Format(time.RFC3339Nano),
		"provider_chat_id": msg.ProviderChatID,
	}
	if len(msg.Attachments) > 0 {
		m["attachments"] = msg.Attachments
	}
	b, err := json.Marshal(m)
	if err != nil {
		return []byte("{}")
	}
	return b
}

// capitalize uppercases the first ASCII letter of s. Sufficient for the
// short provider names we have today; we avoid golang.org/x/text/cases to
// keep the dependency surface minimal.
func capitalize(s string) string {
	if s == "" {
		return s
	}
	if s[0] >= 'a' && s[0] <= 'z' {
		return string(s[0]-32) + s[1:]
	}
	return s
}

func helpText() string {
	return strings.Join([]string{
		"Commands:",
		"/start — greeting + linking instructions",
		"/link <code> — link this chat to your Moses account",
		"/unlink — disconnect this chat from Moses",
		"/clear — start a fresh Moses conversation",
		"/autopilot status — whether autopilot is on (it is switched in Moses)",
		"/tickets — list your open tickets (via Moses Manager)",
		"/status — show workspace status",
		"/help — show this list",
		"Anything else: forwarded to Moses Manager.",
	}, "\n")
}

// ResumeNotice tells people whose last message went unanswered when this process
// started that an answer may not arrive here. In-flight waits and the follow-up
// watchers live in memory and do not survive a restart; this is the honest
// substitute. It returns how many people were told.
func (i *Inbound) ResumeNotice(ctx context.Context) int {
	links, err := i.Store.ListLinksAwaitingAnswer(ctx, i.Now().Add(-i.FollowUpWindow))
	if err != nil {
		i.Logger.Warn("resume notice: listing failed", slog.String("err", err.Error()))
		return 0
	}
	n := 0
	for idx := range links {
		l := links[idx]
		if _, serr := i.Sender.SendToLink(ctx, &l, provider.OutboundMessage{
			Text: "I restarted while working on your last message, so its answer may not arrive here. Check the conversation in Moses, or send your message again.",
		}, nil); serr == nil {
			n++
		}
	}
	return n
}
