package mosesclient

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	owner  = uuid.MustParse("11111111-1111-4111-8111-111111111111")
	wspace = uuid.MustParse("22222222-2222-4222-8222-222222222222")
)

// platform answers keyed by route, as api/routes_chat.go, routes_mcp.go.
type fakeMoses struct {
	chat, keys, tools func(w http.ResponseWriter)
	seen              []string
}

func (f *fakeMoses) server(t *testing.T) *Client {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.seen = append(f.seen, r.Method+" "+r.URL.Path+"?"+r.URL.RawQuery)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/chat/conversations":
			f.chat(w)
		case "/api/v1/mcp/keys":
			f.keys(w)
		case "/api/v1/mcp/tools":
			f.tools(w)
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(srv.Close)
	return NewClient(srv.URL, BearerAuth{Token: "fake-key"})
}

func ok(body string) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) { _, _ = w.Write([]byte(body)) }
}
func status(code int) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) { w.WriteHeader(code); _, _ = w.Write([]byte(`{"error":"x"}`)) }
}

const keysBody = `{"keys":[{"id":"k1","userId":"11111111-1111-4111-8111-111111111111","userName":"Ada Lovelace","tenantId":"22222222-2222-4222-8222-222222222222","tenantName":"Acme","profile":"external-minimal","status":"active"}],"total":1}`

func TestInspectKey_ResolvesOwnerNamesAndStaysReadOnly(t *testing.T) {
	f := &fakeMoses{chat: ok(`{"conversations":[]}`), keys: ok(keysBody),
		tools: ok(`{"tools":[{"name":"moses_discover_tools"},{"name":"moses_global_search"}],"count":2}`)}
	info, err := f.server(t).InspectKey(context.Background())
	require.NoError(t, err)
	assert.Equal(t, owner, info.OwnerID)
	assert.Equal(t, wspace, info.TenantID)
	assert.Equal(t, "Ada Lovelace", info.OwnerName)
	assert.Equal(t, "Acme", info.WorkspaceName)
	assert.True(t, info.ToolsChecked)
	assert.Empty(t, info.PrivilegedTools)
	for _, s := range f.seen {
		assert.True(t, strings.HasPrefix(s, "GET "), "the inspection must never write: %s", s)
	}
	assert.Contains(t, f.seen, "GET /api/v1/mcp/keys?view=personal", "only the key owner's own keys are asked for")
}

func TestInspectKey_FlagsAKeyThatCanDoMoreThanChat(t *testing.T) {
	f := &fakeMoses{chat: ok(`{}`), keys: ok(keysBody),
		tools: ok(`{"tools":[{"name":"moses_discover_tools"},{"name":"moses_create"},{"name":"moses_execute_ticket"}],"count":3}`)}
	info, err := f.server(t).InspectKey(context.Background())
	require.NoError(t, err)
	assert.True(t, info.ToolsChecked)
	assert.ElementsMatch(t, []string{"moses_create", "moses_execute_ticket"}, info.PrivilegedTools)
}

func TestInspectKey_OnlyADefinite403OnTheToolListIsALimit(t *testing.T) {
	f := &fakeMoses{chat: ok(`{}`), keys: ok(keysBody), tools: status(403)}
	info, err := f.server(t).InspectKey(context.Background())
	require.NoError(t, err)
	assert.False(t, info.ToolsChecked, "a definite 403: a narrow key may not list tools; reported as unchecked")
}

func TestInspectKey_TransientFaultsOnTheToolListFailClosed(t *testing.T) {
	restart := func(w http.ResponseWriter) {
		w.Header().Set("X-Moses-Phase", "draining")
		w.WriteHeader(503)
		_, _ = w.Write([]byte(`{"code":"server_restarting","retry_safe":true,"outcome":"not_started"}`))
	}
	for name, tools := range map[string]func(http.ResponseWriter){"500": status(500), "502": status(502), "404": status(404), "restarting": restart} {
		f := &fakeMoses{chat: ok(`{}`), keys: ok(keysBody), tools: tools}
		info, err := f.server(t).InspectKey(context.Background())
		assert.Error(t, err, name)
		assert.Nil(t, info, name)
	}
	// A network error mid-inspection (server gone after the owner call).
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/mcp/tools":
			hj, _ := w.(http.Hijacker)
			conn, _, _ := hj.Hijack()
			_ = conn.Close()
		case "/api/v1/mcp/keys":
			_, _ = w.Write([]byte(keysBody))
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer srv.Close()
	_, err := NewClient(srv.URL, BearerAuth{Token: "k"}).InspectKey(context.Background())
	assert.Error(t, err, "network error")
}

func TestInspectKey_RefusalsAndOwnerUnknown(t *testing.T) {
	_, err := (&fakeMoses{chat: status(401), keys: ok(keysBody), tools: ok(`{}`)}).server(t).InspectKey(context.Background())
	assert.True(t, errors.Is(err, ErrUnauthorized))
	_, err = (&fakeMoses{chat: status(403), keys: ok(keysBody), tools: ok(`{}`)}).server(t).InspectKey(context.Background())
	assert.True(t, errors.Is(err, ErrForbidden))
	// No personal key rows: the owner cannot be established -> refuse.
	_, err = (&fakeMoses{chat: ok(`{}`), keys: ok(`{"keys":[],"total":0}`), tools: ok(`{}`)}).server(t).InspectKey(context.Background())
	assert.True(t, errors.Is(err, ErrOwnerUnknown))
	// Rows that disagree about the owner: refuse.
	two := `{"keys":[{"userId":"11111111-1111-4111-8111-111111111111","tenantId":"22222222-2222-4222-8222-222222222222"},{"userId":"33333333-3333-4333-8333-333333333333","tenantId":"22222222-2222-4222-8222-222222222222"}]}`
	_, err = (&fakeMoses{chat: ok(`{}`), keys: ok(two), tools: ok(`{}`)}).server(t).InspectKey(context.Background())
	assert.True(t, errors.Is(err, ErrOwnerUnknown))
	// The keys route unavailable: cannot establish the owner -> refuse, never accept blind.
	_, err = (&fakeMoses{chat: ok(`{}`), keys: status(403), tools: ok(`{}`)}).server(t).InspectKey(context.Background())
	assert.Error(t, err)
}
