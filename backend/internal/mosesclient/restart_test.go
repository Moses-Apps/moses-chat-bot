package mosesclient

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func serveRestart(t *testing.T, status int, body string, hdr map[string]string) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		for k, v := range hdr {
			w.Header().Set(k, v)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return NewClient(srv.URL, BearerAuth{Token: "t"})
}

func TestRestart_RefusalIsRetrySafe(t *testing.T) {
	c := serveRestart(t, 503,
		`{"success":false,"code":"server_restarting","retry_safe":true,"outcome":"not_started","error":"restarting"}`,
		map[string]string{"X-Moses-Phase": "draining", "Retry-After": "5"})
	_, err := c.StreamChatMessage(context.Background(), ChatStreamOpts{Message: "hi"})
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrServerRestarting))
	assert.True(t, errors.Is(err, ErrServerError), "still a 5xx for callers that only know that")
	assert.True(t, IsRetrySafe(err))
	assert.False(t, OutcomeUnknown(err))
	assert.Equal(t, 5, RetryAfterSeconds(err))
}

func TestRestart_InterruptionIsOutcomeUnknown(t *testing.T) {
	c := serveRestart(t, 503,
		`{"success":false,"code":"server_restarting","retry_safe":false,"outcome":"unknown"}`,
		map[string]string{"X-Moses-Phase": "draining"})
	_, err := c.StreamChatMessage(context.Background(), ChatStreamOpts{Message: "hi"})
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrServerRestarting))
	assert.False(t, IsRetrySafe(err))
	assert.True(t, OutcomeUnknown(err))
}

func TestRestart_PlainOverloadIsNotCalledAnUpdate(t *testing.T) {
	c := serveRestart(t, 503, `upstream busy`, nil)
	_, err := c.StreamChatMessage(context.Background(), ChatStreamOpts{Message: "hi"})
	require.Error(t, err)
	assert.False(t, errors.Is(err, ErrServerRestarting), "only the platform's explicit signal means restart")
	assert.False(t, IsRetrySafe(err), "an unexplained 5xx on a send is not known to be retry-safe")
	assert.False(t, OutcomeUnknown(err))
}

func TestRestart_RetryAfterIsReadOn503AndBounded(t *testing.T) {
	c := serveRestart(t, 503, `{}`, map[string]string{"Retry-After": "999999"})
	_, err := c.StreamChatMessage(context.Background(), ChatStreamOpts{Message: "hi"})
	assert.LessOrEqual(t, RetryAfterSeconds(err), 120, "a hostile or buggy header cannot park the relay")
}

func TestNewServerRestartingError_RoundTripsThroughHelpers(t *testing.T) {
	e := NewServerRestartingError(true, 7)
	assert.True(t, errors.Is(e, ErrServerRestarting))
	assert.True(t, IsRetrySafe(e))
	assert.Equal(t, 7, RetryAfterSeconds(e))
	u := NewServerRestartingError(false, 0)
	assert.True(t, OutcomeUnknown(u))
}

func TestProbeChatAccess(t *testing.T) {
	for _, tc := range []struct {
		status int
		want   error
	}{{200, nil}, {401, ErrUnauthorized}, {403, ErrForbidden}} {
		var gotPath, gotAuth string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPath, gotAuth = r.URL.Path, r.Header.Get("Authorization")
			w.WriteHeader(tc.status)
			_, _ = w.Write([]byte(`{"conversations":[]}`))
		}))
		c := NewClient(srv.URL, BearerAuth{Token: "fake-key"})
		err := c.ProbeChatAccess(context.Background())
		srv.Close()
		if tc.want == nil {
			assert.NoError(t, err)
		} else {
			assert.True(t, errors.Is(err, tc.want), "status %d", tc.status)
		}
		assert.Equal(t, "/api/v1/chat/conversations", gotPath)
		assert.Equal(t, "Bearer fake-key", gotAuth)
	}
}
