package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"moses-chat-bot/backend/internal/handler/middleware"
	"moses-chat-bot/backend/internal/mosesclient"
	"moses-chat-bot/backend/internal/service/linker"
	"moses-chat-bot/backend/internal/service/linker/linkertest"
)

// These tests need no database: the linker runs over linkertest.Store.
// They pin the ownership rules of the pasted key and of the two-sided link.

var (
	flowTenant   = uuid.MustParse("22222222-2222-4222-8222-222222222222")
	flowAttacker = uuid.MustParse("aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa")
	flowVictim   = uuid.MustParse("bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb")
)

type flowRig struct {
	st      *linkertest.Store
	l       *linker.Linker
	handler http.Handler
	inspect func(ctx context.Context, key string) (*mosesclient.KeyInfo, error)
}

func newFlowRig(t *testing.T) *flowRig {
	t.Helper()
	r := &flowRig{st: linkertest.New()}
	r.l = linker.New(r.st, newTestEnvelope(t))
	h := NewLinks(r.l, r.st)
	h.Inspect = func(ctx context.Context, key string) (*mosesclient.KeyInfo, error) { return r.inspect(ctx, key) }
	mux := http.NewServeMux()
	h.Register(mux)
	r.handler = middleware.RequireViewer(middleware.ViewerConfig{TenantID: flowTenant})(mux)
	return r
}

func (r *flowRig) do(user uuid.UUID, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
	req.Header.Set("X-Moses-User-ID", user.String())
	req.Header.Set("X-Moses-Tenant-ID", flowTenant.String())
	rec := httptest.NewRecorder()
	r.handler.ServeHTTP(rec, req)
	return rec
}

func ownedBy(id uuid.UUID, name string) func(context.Context, string) (*mosesclient.KeyInfo, error) {
	return func(context.Context, string) (*mosesclient.KeyInfo, error) {
		return &mosesclient.KeyInfo{OwnerID: id, TenantID: flowTenant, OwnerName: name, WorkspaceName: "Acme", ToolsChecked: true}, nil
	}
}

func decode(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &m), rec.Body.String())
	return m
}

func TestKeyAnswer(t *testing.T) {
	viewer := flowVictim
	good := &mosesclient.KeyInfo{OwnerID: viewer, TenantID: flowTenant, ToolsChecked: true}
	for _, tc := range []struct {
		name   string
		info   *mosesclient.KeyInfo
		err    error
		status int
		code   string
	}{
		{"ok", good, nil, 0, ""},
		{"someone else's key", &mosesclient.KeyInfo{OwnerID: flowAttacker, TenantID: flowTenant, ToolsChecked: true}, nil, 400, "key_owner_mismatch"},
		{"another workspace", &mosesclient.KeyInfo{OwnerID: viewer, TenantID: uuid.New(), ToolsChecked: true}, nil, 400, "key_workspace_mismatch"},
		{"too broad", &mosesclient.KeyInfo{OwnerID: viewer, TenantID: flowTenant, ToolsChecked: true, PrivilegedTools: []string{"moses_create"}}, nil, 400, "key_too_broad"},
		{"profile unverifiable is a limit, not a refusal", &mosesclient.KeyInfo{OwnerID: viewer, TenantID: flowTenant}, nil, 0, ""},
		{"owner unknown", nil, mosesclient.ErrOwnerUnknown, 400, "key_owner_unknown"},
		{"revoked", nil, mosesclient.ErrUnauthorized, 400, "key_rejected"},
		{"cannot chat", nil, mosesclient.ErrForbidden, 400, "key_cannot_chat"},
		{"restarting", nil, mosesclient.NewServerRestartingError(true, 5), 503, "moses_updating"},
		{"down", nil, mosesclient.ErrServerError, 502, "moses_unavailable"},
	} {
		status, code, msg := keyAnswer(tc.info, tc.err, viewer, flowTenant)
		assert.Equal(t, tc.status, status, tc.name)
		assert.Equal(t, tc.code, code, tc.name)
		if tc.status != 0 {
			assert.NotEmpty(t, msg, tc.name)
		}
	}
	_, _, msg := keyAnswer(&mosesclient.KeyInfo{OwnerID: viewer, TenantID: flowTenant, ToolsChecked: true, PrivilegedTools: []string{"moses_create"}}, nil, viewer, flowTenant)
	assert.Contains(t, msg, "external-minimal", "the person is told what to create")
}

func TestCreateCode_StoresOnlyAKeyThatIsTheViewers(t *testing.T) {
	r := newFlowRig(t)
	r.inspect = ownedBy(flowAttacker, "Mallory") // the viewer below is the victim
	rec := r.do(flowVictim, "POST", "/api/v1/links/codes", `{"apiKey":"someone-elses-key"}`)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Equal(t, "key_owner_mismatch", decode(t, rec)["code"])
	assert.Zero(t, r.st.PendingCount(), "a key that is not the viewer's must never be stored")

	r.inspect = ownedBy(flowVictim, "Vic")
	rec = r.do(flowVictim, "POST", "/api/v1/links/codes", `{"apiKey":"my-own-key"}`)
	require.Equal(t, http.StatusCreated, rec.Code)
	assert.Equal(t, 1, r.st.PendingCount())
	assert.Equal(t, true, decode(t, rec)["profileChecked"])
}

func TestCreateCode_ReportsAnUnverifiedProfile(t *testing.T) {
	r := newFlowRig(t)
	r.inspect = func(context.Context, string) (*mosesclient.KeyInfo, error) {
		return &mosesclient.KeyInfo{OwnerID: flowVictim, TenantID: flowTenant, OwnerName: "Vic", WorkspaceName: "Acme"}, nil
	}
	rec := r.do(flowVictim, "POST", "/api/v1/links/codes", `{"apiKey":"k"}`)
	require.Equal(t, http.StatusCreated, rec.Code)
	assert.Equal(t, false, decode(t, rec)["profileChecked"], "the UI must be able to say the key's rights could not be checked")
}

func TestLinkCSRF_AttackSequenceEndToEnd(t *testing.T) {
	ctx := context.Background()
	r := newFlowRig(t)
	r.inspect = ownedBy(flowAttacker, "Mallory Attacker")

	// 1. The attacker mints a code in THEIR Moses with THEIR key.
	rec := r.do(flowAttacker, "POST", "/api/v1/links/codes", `{"apiKey":"attackers-key"}`)
	require.Equal(t, http.StatusCreated, rec.Code)
	code := decode(t, rec)["code"].(string)

	// 2. The victim is tricked into sending /link <code> in Telegram.
	r.l.RegisterKnown("telegram", "tg-victim")
	pl, err := r.l.ClaimCode(ctx, code, "telegram", "tg-victim", "Vic Tim")
	require.NoError(t, err)
	assert.Equal(t, "Mallory Attacker", *pl.MosesUserName, "the victim's reply names whose account this is")

	// 3. The attacker confirms on their side straight away.
	rec = r.do(flowAttacker, "POST", "/api/v1/links/codes/"+code+"/confirm", `{}`)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "waiting", decode(t, rec)["status"])

	// 4. Without the victim's own "yes" there is no link.
	_, err = r.st.GetActiveLinkByProviderUser(ctx, "telegram", "tg-victim")
	assert.Error(t, err, "the attacker alone cannot bind the victim's Telegram")

	// 5. The attacker's page stays at "waiting": nothing completes without the victim.
	rec = r.do(flowAttacker, "GET", "/api/v1/links/codes/"+code, "")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "waiting", decode(t, rec)["status"])
}

func TestMosesSide_SeesTheClaimantAndOnlyTheOwnerCanConfirm(t *testing.T) {
	ctx := context.Background()
	r := newFlowRig(t)
	r.inspect = ownedBy(flowVictim, "Vic")
	rec := r.do(flowVictim, "POST", "/api/v1/links/codes", `{"apiKey":"k"}`)
	code := decode(t, rec)["code"].(string)

	// Confirming before any claim is a conflict.
	assert.Equal(t, http.StatusConflict, r.do(flowVictim, "POST", "/api/v1/links/codes/"+code+"/confirm", `{}`).Code)

	r.l.RegisterKnown("telegram", "tg-1")
	_, err := r.l.ClaimCode(ctx, code, "telegram", "tg-1", "Some Stranger")
	require.NoError(t, err)

	rec = r.do(flowVictim, "GET", "/api/v1/links/codes/"+code, "")
	body := decode(t, rec)
	assert.Equal(t, "claimed", body["status"])
	claim := body["claim"].(map[string]any)
	assert.Equal(t, "Some Stranger", claim["providerName"])
	assert.Equal(t, "tg-1", claim["providerUserId"])

	// Another Moses user learns nothing and cannot confirm or reject.
	assert.Equal(t, http.StatusNotFound, r.do(flowAttacker, "GET", "/api/v1/links/codes/"+code, "").Code)
	assert.Equal(t, http.StatusNotFound, r.do(flowAttacker, "POST", "/api/v1/links/codes/"+code+"/confirm", `{}`).Code)
	assert.Equal(t, http.StatusNotFound, r.do(flowAttacker, "POST", "/api/v1/links/codes/"+code+"/reject", `{}`).Code)

	// The owner rejects: the claimant can no longer finish.
	assert.Equal(t, http.StatusNoContent, r.do(flowVictim, "POST", "/api/v1/links/codes/"+code+"/reject", `{}`).Code)
	_, err = r.l.ConfirmFromProvider(ctx, "telegram", "tg-1")
	assert.Error(t, err)
}

func TestLinkOwnership_ForeignLinksAreInvisibleAndUntouchable(t *testing.T) {
	r := newFlowRig(t)
	mine := r.st.SeedLink(flowTenant, flowVictim, "telegram", "tg-mine")
	theirs := r.st.SeedLink(flowTenant, flowAttacker, "telegram", "tg-theirs")
	r.st.AddMessage(mine.ID, "my private words")
	r.st.AddMessage(theirs.ID, "their private words")

	// Reading another person's history by link id looks like a missing link.
	assert.Equal(t, http.StatusNotFound, r.doMessages(flowVictim, "?link_id="+theirs.ID.String()).Code)
	own := r.doMessages(flowVictim, "?link_id="+mine.ID.String())
	require.Equal(t, http.StatusOK, own.Code)
	assert.Contains(t, own.Body.String(), "my private words")

	// The global history is only the caller's.
	all := r.doMessages(flowVictim, "")
	assert.Contains(t, all.Body.String(), "my private words")
	assert.NotContains(t, all.Body.String(), "their private words")

	// The link list is only the caller's.
	list := r.do(flowVictim, "GET", "/api/v1/links", "")
	assert.Contains(t, list.Body.String(), "tg-mine")
	assert.NotContains(t, list.Body.String(), "tg-theirs")

	// Unlinking someone else's link is refused and changes nothing.
	assert.Equal(t, http.StatusNotFound, r.do(flowVictim, "DELETE", "/api/v1/links/"+theirs.ID.String(), "").Code)
	got, err := r.st.GetLinkByID(context.Background(), flowTenant, theirs.ID)
	require.NoError(t, err)
	assert.True(t, got.IsActive)
	assert.Equal(t, http.StatusNoContent, r.do(flowVictim, "DELETE", "/api/v1/links/"+mine.ID.String(), "").Code)
}

// doMessages serves the global messages route (its own mux, as in main.go).
func (r *flowRig) doMessages(user uuid.UUID, query string) *httptest.ResponseRecorder {
	h := NewLinks(r.l, r.st)
	mux := http.NewServeMux()
	h.RegisterMessages(mux)
	wrapped := middleware.RequireViewer(middleware.ViewerConfig{TenantID: flowTenant})(mux)
	req := httptest.NewRequest("GET", "/api/v1/messages"+query, nil)
	req.Header.Set("X-Moses-User-ID", user.String())
	req.Header.Set("X-Moses-Tenant-ID", flowTenant.String())
	rec := httptest.NewRecorder()
	wrapped.ServeHTTP(rec, req)
	return rec
}
