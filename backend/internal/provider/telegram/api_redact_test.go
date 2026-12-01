package telegram

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"moses-chat-bot/backend/internal/provider"
)

// A failed request puts the request URL into the Go error, and the Bot API URL
// carries the bot token (/bot<token>/method). Errors are logged by the poll
// loop, so the token must never survive in the error text.
func TestAPIClient_TransportErrorsDoNotLeakTheBotToken(t *testing.T) {
	const token = "123456:FAKE-TOKEN-FOR-TEST"
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	url := srv.URL
	srv.Close() // connection refused

	c := NewAPIClient(token, nil)
	c.baseURL = url

	_, err := c.GetMe(context.Background())
	if err == nil {
		t.Fatal("expected a transport error")
	}
	if strings.Contains(err.Error(), token) || strings.Contains(err.Error(), "FAKE-TOKEN") {
		t.Fatalf("bot token leaked into error text: %v", err)
	}
	if !strings.Contains(err.Error(), "getMe") {
		t.Fatalf("error should still name the method: %v", err)
	}
}

// Redaction must not hide the cause: callers use errors.Is on timeouts and
// cancellations to decide whether to retry or stop.
func TestAPIClient_RedactedErrorsStillUnwrapToTheirCause(t *testing.T) {
	const token = "123456:FAKE-TOKEN-FOR-TEST"
	c := NewAPIClient(token, nil)
	c.baseURL = "http://127.0.0.1:1" // never reached: the context is already cancelled

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := c.GetMe(ctx)
	if err == nil {
		t.Fatal("expected an error")
	}
	if strings.Contains(err.Error(), "FAKE-TOKEN") {
		t.Fatalf("token leaked: %v", err)
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("the cancellation cause must survive redaction: %v", err)
	}
	if !errors.Is(err, provider.ErrProviderUnavailable) {
		t.Fatalf("and so must the provider sentinel: %v", err)
	}
}
