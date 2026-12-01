// Command server boots the moses-chat-bot HTTP service.
//
// Inbound relay: the Telegram adapter registers itself in the provider
// registry and inbound messages fire a Moses Manager streaming turn. The relay
// does not harvest the reply — Moses Manager delivers its answer back to the
// chat by calling the bot's `notifyLink` workspace tool.
//
// Inbound mode (moses-chat-bot-9so): by default the bot LONG-POLLS getUpdates —
// a purely outbound model that needs no public URL and works behind the Moses
// per-app auth gate. The webhook endpoint /api/v1/providers/telegram/webhook is
// still mounted (signature verified via X-Telegram-Bot-Api-Secret-Token) and
// becomes the active ingress only when BOT_WEBHOOK_PUBLIC_URL is set.
//
// Push API + workspace-tool OpenAPI (T-PUSH-1) are already wired below.
package main

import (
	"context"
	"errors"
	"log"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"

	"moses-chat-bot/backend/internal/db"
	"moses-chat-bot/backend/internal/handler"
	"moses-chat-bot/backend/internal/handler/middleware"
	"moses-chat-bot/backend/internal/mosesclient"
	"moses-chat-bot/backend/internal/provider"
	"moses-chat-bot/backend/internal/service/autopilot"
	"moses-chat-bot/backend/internal/service/botconfig"
	"moses-chat-bot/backend/internal/service/crypto"
	"moses-chat-bot/backend/internal/service/linker"
	"moses-chat-bot/backend/internal/service/relay"
	"moses-chat-bot/backend/internal/service/retention"
	"moses-chat-bot/backend/internal/version"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)

	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	masterKeys, err := crypto.LoadMasterKeysFromEnv()
	if err != nil {
		log.Fatalf("master keys: %v", err)
	}
	envelope, err := crypto.NewEnvelope(masterKeys)
	if err != nil {
		log.Fatalf("envelope: %v", err)
	}

	pool, err := db.Open(ctx, "")
	if err != nil {
		log.Fatalf("db open: %v", err)
	}
	defer db.Close(pool)

	if err := db.ApplySchema(ctx, pool); err != nil {
		log.Fatalf("schema apply: %v", err)
	}
	store := db.NewStore(pool)

	// The platform's cluster-internal API base. MOSES_INTERNAL_API_BASE is the
	// platform's own contract; MOSES_PLATFORM_API_URL is the integration's
	// envMapping name and kept as a fallback.
	mosesBase := firstNonEmpty(
		os.Getenv("MOSES_INTERNAL_API_BASE"),
		os.Getenv("MOSES_PLATFORM_API_URL"),
		"http://moses-backend.moses.svc.cluster.local:8080",
	)
	platformKey := os.Getenv("MOSES_PLATFORM_API_KEY")

	var tenantPin uuid.UUID
	if raw := os.Getenv("MOSES_TENANT_ID"); raw != "" {
		parsed, perr := uuid.Parse(raw)
		if perr != nil {
			log.Fatalf("MOSES_TENANT_ID is not a UUID")
		}
		tenantPin = parsed
	} else if os.Getenv("MOSES_DEPLOYED") == "1" {
		log.Fatalf("MOSES_DEPLOYED=1 but MOSES_TENANT_ID is unset: refusing to serve without knowing the tenant")
	}
	requireViewer := middleware.RequireViewer(middleware.ViewerConfig{
		TenantID:  tenantPin,
		AdminRole: os.Getenv("BOT_ADMIN_ROLE"),
	})

	link := linker.New(store, envelope)
	link.StartCleanupSweeper(ctx)

	// Message history expires (BOT_MESSAGE_RETENTION_DAYS, default 30; 0 keeps
	// everything). It is the most sensitive thing the bot stores.
	retentionDays := 30
	if raw := strings.TrimSpace(os.Getenv("BOT_MESSAGE_RETENTION_DAYS")); raw != "" {
		if n, perr := strconv.Atoi(raw); perr == nil && n >= 0 {
			retentionDays = n
		}
	}
	go retention.New(store, retentionDays).Run(ctx)

	// Provider registry + relay sender wire the workspace-tool push surface.
	// v1 ships Telegram only; the registry is left empty when no adapters are
	// configured so the push endpoints still respond (with sent=false errors
	// per link) — useful for staging environments without a bot token.
	providerRegistry := provider.NewRegistry()
	sender := relay.NewSender(store, providerRegistry, relay.SenderOpts{})
	go sender.Bucket().Run(ctx)

	// ChatClientFactory builds a *mosesclient.Client carrying the bearer
	// for one link's API key. Reuses the http.Client's default transport
	// pool across factory invocations.
	chatFactory := func(bearer string) relay.PerKeyChatClient {
		return mosesclient.NewClient(mosesBase, mosesclient.BearerAuth{Token: bearer})
	}

	inbound := relay.NewInbound(
		store, sender, envelope, link, providerRegistry, chatFactory,
		relay.InboundOpts{
			Logger: logger,
			// Cost control: model turns per chat per minute (BYOK tokens are
			// the person's money). 0 or unset = the relay default (20).
			MaxInboundPerMinute: envInt("BOT_MAX_INBOUND_PER_MINUTE"),
			// Daily cap per Moses user, counted from stored rows (default 300).
			MaxInboundPerDay: envInt("BOT_MAX_INBOUND_PER_DAY"),
		},
	)
	inbound.SetBackgroundContext(ctx)
	defer inbound.StopFollowUps()

	// Autopilot service: /autopilot start|stop|status flip the per-conversation
	// auto-approve flag on the platform (decoupled-autopilot model). There is no
	// session and no sweeper — completion notices arrive via the workspace push
	// surface on the event-driven finishing path.
	autopilotFactory := func(bearer string) autopilot.MosesClient {
		return mosesclient.NewClient(mosesBase, mosesclient.BearerAuth{Token: bearer})
	}
	autopilotSvc := autopilot.New(store, autopilotFactory, envelope, logger)
	inbound.Autopilot = autopilotSvc

	// Telegram bot configuration (moses-chat-bot-qcq + moses-chat-bot-9so).
	// The bot token is stored encrypted per-tenant in telegram_bot_config and
	// set via the in-app admin "Connect Telegram" wizard. LoadAtStartup
	// hydrates the live adapter from that table; the TELEGRAM_BOT_TOKEN env var
	// remains a bootstrap/legacy fallback used only when no DB row exists.
	//
	// Inbound mode: by default the bot LONG-POLLS getUpdates — a purely
	// outbound model that works behind the Moses per-app auth gate with no
	// public URL or tunnel. botconfig owns the poll loop; it feeds the relay's
	// Inbound.HandleInbound, the exact same path the webhook handler uses, so
	// the relay stays mode-agnostic and its provider_message_id dedup covers
	// the at-startup re-fetch (the offset is in-memory only).
	//
	// Webhook is the OPT-IN alternative, enabled only when BOT_WEBHOOK_PUBLIC_URL
	// is set. The webhook route is mounted unconditionally below regardless; in
	// long-polling mode it simply never receives traffic (Telegram is not told
	// the URL), and it returns 503 when no bot is connected.
	//
	// getUpdates is single-consumer: exactly one poll loop may run per bot
	// token, which is why the deployment keeps replicas: 1. Scaling out would
	// require webhook mode or a leader-elected single poller (a future bead).
	botConfigSvc := botconfig.New(store, envelope, providerRegistry, logger)
	botConfigSvc.SetInboundDispatcher(inbound)
	botConfigSvc.SetLoopContext(ctx)
	botConfigSvc.SetWebhookPublicURL(os.Getenv("BOT_WEBHOOK_PUBLIC_URL"))
	if _, err := botConfigSvc.LoadAtStartup(ctx, os.Getenv("TELEGRAM_BOT_TOKEN"), os.Getenv("TELEGRAM_WEBHOOK_SECRET")); err != nil {
		log.Fatalf("telegram bot config load: %v", err)
	}
	// In-flight waits and follow-up watchers do not survive a restart: tell the
	// people whose last message may have gone unanswered.
	if botConfigSvc.ActiveAdapter() != nil {
		go func() {
			if n := inbound.ResumeNotice(ctx); n > 0 {
				logger.Info("told people their last answer may have been lost in the restart", slog.Int("count", n))
			}
		}()
	}
	if botConfigSvc.ActiveAdapter() == nil {
		logger.Warn("no telegram bot connected; a tenant admin can connect one via the in-app wizard")
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/health", handleHealth)
	mux.HandleFunc("/api/openapi.json", handler.OpenAPIHandler)

	// Webhook endpoint — the OPT-IN inbound path (active only when
	// BOT_WEBHOOK_PUBLIC_URL is set; otherwise the bot long-polls and this
	// route never receives traffic). Publicly accessible (no RequireUser): the
	// active adapter's VerifyWebhookSignature is the authenticator;
	// ResolveProvider fetches whatever bot the tenant admin has connected (or
	// nil → 503). The route is mounted unconditionally so it survives a
	// connect/disconnect — and a mode switch — without a redeploy.
	webhook := handler.NewWebhookHandler(handler.WebhookConfig{
		ResolveProvider: func() provider.Provider {
			a := botConfigSvc.ActiveAdapter()
			if a == nil {
				return nil
			}
			return a
		},
		Inbound:           inbound,
		MaxConcurrent:     32,
		Logger:            logger,
		BackgroundContext: ctx,
	})
	mux.Handle("/api/v1/providers/telegram/webhook", webhook)

	protected := http.NewServeMux()
	linksHandler := handler.NewLinks(link, store)
	linksHandler.Inspect = func(ctx context.Context, key string) (*mosesclient.KeyInfo, error) {
		return mosesclient.NewClient(mosesBase, mosesclient.BearerAuth{Token: key}).InspectKey(ctx)
	}
	linksHandler.Register(protected)
	mux.Handle("/api/v1/links/", requireViewer(protected))
	mux.Handle("/api/v1/links", requireViewer(protected))
	mux.Handle("GET /api/v1/session", requireViewer(http.HandlerFunc(handler.HandleSession)))

	// Global cross-link message list/search for the in-app Messages page.
	// Separate mux + mount because /api/v1/messages is outside the
	// /api/v1/links prefix the protected mux is bound to.
	messagesMux := http.NewServeMux()
	linksHandler.RegisterMessages(messagesMux)
	mux.Handle("/api/v1/messages", requireViewer(messagesMux))

	// Telegram bot configuration (moses-chat-bot-qcq): GET /info is a tenant
	// read for any member; POST/DELETE /connect are tenant-admin gated.
	// RequireUser stamps the role; RequireTenantAdmin enforces it. All three
	// routes live on a single mux (the handler registers them); the outer mux
	// dispatches each method-scoped pattern through the right middleware chain.
	tgConfigHandler := handler.NewTelegramConfig(botConfigSvc, os.Getenv("MOSES_BASE_PATH"))
	tgConfigMux := http.NewServeMux()
	tgConfigHandler.Register(tgConfigMux)
	mux.Handle("GET /api/v1/provider/telegram/info",
		requireViewer(tgConfigMux))
	tgAdminGated := requireViewer(middleware.RequireAdmin(tgConfigMux))
	mux.Handle("POST /api/v1/provider/telegram/connect", tgAdminGated)
	mux.Handle("DELETE /api/v1/provider/telegram/connect", tgAdminGated)

	// Workspace-tool surface (T-PUSH-1 + CHAT-y3u bearer gate): the ingress
	// routes /api/ to the backend, so these endpoints are externally reachable.
	// RequirePlatformAPIKey runs FIRST and constant-time-checks the inbound
	// Authorization bearer against MOSES_PLATFORM_API_KEY. Only after that
	// passes does MosesHeaders extract X-Moses-Tenant-ID — i.e. the tenant
	// header is meaningful only because we've already proved the caller is
	// the platform proxy.
	//
	// Local-dev escape hatch: set BOT_PLATFORM_AUTH_DISABLED=true to bypass
	// the bearer (the middleware logs a warn on every request when set).
	pushMux := http.NewServeMux()
	push := handler.NewPush(store, sender)
	push.TenantPin = tenantPin
	push.Register(pushMux)
	pushWrapped := middleware.RequirePlatformAPIKey(platformKey)(middleware.MosesHeaders(pushMux))
	mux.Handle("/api/v1/push/", pushWrapped)
	mux.Handle("/api/v1/workspace/", pushWrapped)

	srv := &http.Server{
		Addr:              ":" + port,
		Handler:           middleware.RejectCrossSite(middleware.LimitRequestBody(mux)),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	go func() {
		<-ctx.Done()
		shutdownCtx, scancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer scancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			log.Printf("graceful shutdown failed: %v", err)
		}
	}()

	log.Printf("moses-chat-bot listening on :%s", port)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("server failed: %v", err)
	}
}

func handleHealth(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"ok":true,"version":"` + version.Version + `"}`))
}

// envInt reads a positive integer from the environment; 0 when unset or invalid.
func envInt(name string) int {
	n, err := strconv.Atoi(strings.TrimSpace(os.Getenv(name)))
	if err != nil || n < 0 {
		return 0
	}
	return n
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
