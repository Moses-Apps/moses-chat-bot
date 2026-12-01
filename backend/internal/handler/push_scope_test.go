package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"moses-chat-bot/backend/internal/db"
	"moses-chat-bot/backend/internal/handler/middleware"
	"moses-chat-bot/backend/internal/provider"
	"moses-chat-bot/backend/internal/service/relay"
)

// App Tools expose every operation of /api/openapi.json to every agent of the
// tenant. These tests pin that the workspace-tool surface is bound to the
// person whose agent is calling (X-Moses-User-ID set by the platform proxy):
// an agent acting for one user must not list, read or write another user's
// chat links or history.

var (
	scopeTenant = uuid.MustParse("22222222-2222-4222-8222-222222222222")
	scopeAlice  = uuid.MustParse("aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa")
	scopeBob    = uuid.MustParse("bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb")
)

type fakePushStore struct {
	links []db.ChatRelayLink
	msgs  map[uuid.UUID][]db.ChatRelayMessage
}

func (f *fakePushStore) ListActiveLinksByMosesUser(_ context.Context, tenant, user uuid.UUID) ([]db.ChatRelayLink, error) {
	var out []db.ChatRelayLink
	for _, l := range f.links {
		if l.TenantID == tenant && l.MosesUserID == user {
			out = append(out, l)
		}
	}
	return out, nil
}

func (f *fakePushStore) GetLinkByID(_ context.Context, tenant, id uuid.UUID) (*db.ChatRelayLink, error) {
	for i := range f.links {
		if f.links[i].TenantID == tenant && f.links[i].ID == id {
			return &f.links[i], nil
		}
	}
	return nil, pgx.ErrNoRows
}

func (f *fakePushStore) ListRecentByMosesUser(_ context.Context, tenant, user uuid.UUID, _ int) ([]db.ChatRelayMessage, error) {
	return f.msgs[user], nil
}

type fakePushSender struct {
	toUsers []uuid.UUID
	toLinks []uuid.UUID
}

func (f *fakePushSender) SendToMosesUser(_ context.Context, _, user uuid.UUID, _ provider.OutboundMessage, _ relay.ProviderFilter) ([]relay.LinkResult, error) {
	f.toUsers = append(f.toUsers, user)
	return nil, nil
}

func (f *fakePushSender) SendToLink(_ context.Context, l *db.ChatRelayLink, _ provider.OutboundMessage, _ *uuid.UUID) (uuid.UUID, error) {
	f.toLinks = append(f.toLinks, l.ID)
	return uuid.New(), nil
}

func scopeFixture() (*fakePushStore, *fakePushSender, http.Handler) {
	st := &fakePushStore{
		links: []db.ChatRelayLink{
			{ID: uuid.MustParse("a1111111-1111-4111-8111-111111111111"), TenantID: scopeTenant, MosesUserID: scopeAlice, Provider: "telegram", ProviderUserID: "tg-alice", CreatedAt: time.Now()},
			{ID: uuid.MustParse("b2222222-2222-4222-8222-222222222222"), TenantID: scopeTenant, MosesUserID: scopeBob, Provider: "telegram", ProviderUserID: "tg-bob", CreatedAt: time.Now()},
		},
		msgs: map[uuid.UUID][]db.ChatRelayMessage{
			scopeAlice: {{ID: uuid.New(), Text: "alice secret", Direction: "in", OccurredAt: time.Now()}},
			scopeBob:   {{ID: uuid.New(), Text: "bob secret", Direction: "in", OccurredAt: time.Now()}},
		},
	}
	sn := &fakePushSender{}
	mux := http.NewServeMux()
	h := NewPushWith(st, sn)
	h.TenantPin = scopeTenant
	h.Register(mux)
	return st, sn, middleware.MosesHeaders(mux)
}

func scopeDo(h http.Handler, method, path, body string, hdr map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
	req.Header.Set("X-Moses-Tenant-ID", scopeTenant.String())
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func asAlice() map[string]string { return map[string]string{"X-Moses-User-ID": scopeAlice.String()} }

func TestPush_NoCallingUser_401(t *testing.T) {
	_, sn, h := scopeFixture()
	for _, tc := range []struct{ m, p, b string }{
		{"POST", "/api/v1/push/message", `{"text":"hi"}`},
		{"GET", "/api/v1/workspace/links", ""},
		{"GET", "/api/v1/workspace/messages", ""},
		{"POST", "/api/v1/workspace/links/a1111111-1111-4111-8111-111111111111/notify", `{"text":"hi"}`},
	} {
		rec := scopeDo(h, tc.m, tc.p, tc.b, nil)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s: want 401 without a calling user, got %d", tc.m, tc.p, rec.Code)
		}
	}
	if len(sn.toUsers)+len(sn.toLinks) != 0 {
		t.Fatal("nothing may be sent without a calling user")
	}
}

func TestPush_ForeignTenantHeader_403(t *testing.T) {
	_, _, h := scopeFixture()
	rec := scopeDo(h, "GET", "/api/v1/workspace/links", "", map[string]string{
		"X-Moses-User-ID": scopeAlice.String(), "X-Moses-Tenant-ID": uuid.NewString(),
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("want 403 for a tenant that is not this pod's, got %d", rec.Code)
	}
}

func TestPush_MessageDefaultsToCallerAndRefusesOthers(t *testing.T) {
	_, sn, h := scopeFixture()
	rec := scopeDo(h, "POST", "/api/v1/push/message", `{"text":"hi"}`, asAlice())
	if rec.Code != http.StatusOK || len(sn.toUsers) != 1 || sn.toUsers[0] != scopeAlice {
		t.Fatalf("default recipient must be the caller: code=%d to=%v", rec.Code, sn.toUsers)
	}
	sn.toUsers = nil
	rec = scopeDo(h, "POST", "/api/v1/push/message", `{"text":"hi","moses_user_id":"`+scopeBob.String()+`"}`, asAlice())
	if rec.Code != http.StatusForbidden || len(sn.toUsers) != 0 {
		t.Fatalf("pushing to another user must be refused: code=%d to=%v", rec.Code, sn.toUsers)
	}
}

func TestPush_LinksOnlyOwn(t *testing.T) {
	_, _, h := scopeFixture()
	rec := scopeDo(h, "GET", "/api/v1/workspace/links", "", asAlice())
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "tg-bob") || !strings.Contains(rec.Body.String(), "tg-alice") {
		t.Fatalf("links must be the caller's only: %d %s", rec.Code, rec.Body.String())
	}
	rec = scopeDo(h, "GET", "/api/v1/workspace/links?moses_user_id="+scopeBob.String(), "", asAlice())
	if rec.Code != http.StatusForbidden {
		t.Fatalf("listing another user's links must be refused, got %d", rec.Code)
	}
}

func TestPush_NotifyOnlyOwnLink(t *testing.T) {
	_, sn, h := scopeFixture()
	rec := scopeDo(h, "POST", "/api/v1/workspace/links/b2222222-2222-4222-8222-222222222222/notify", `{"text":"hi"}`, asAlice())
	if rec.Code != http.StatusNotFound || len(sn.toLinks) != 0 {
		t.Fatalf("another user's link must look absent: code=%d sent=%v", rec.Code, sn.toLinks)
	}
	rec = scopeDo(h, "POST", "/api/v1/workspace/links/a1111111-1111-4111-8111-111111111111/notify", `{"text":"hi"}`, asAlice())
	if rec.Code != http.StatusOK || len(sn.toLinks) != 1 {
		t.Fatalf("own link must work: %d", rec.Code)
	}
}

func TestPush_MessagesOnlyOwn(t *testing.T) {
	_, _, h := scopeFixture()
	rec := scopeDo(h, "GET", "/api/v1/workspace/messages", "", asAlice())
	var out struct {
		Messages []struct{ Text string } `json:"messages"`
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &out) != nil || len(out.Messages) != 1 || out.Messages[0].Text != "alice secret" {
		t.Fatalf("messages must default to the caller's: %d %s", rec.Code, rec.Body.String())
	}
	rec = scopeDo(h, "GET", "/api/v1/workspace/messages?moses_user_id="+scopeBob.String(), "", asAlice())
	if rec.Code != http.StatusForbidden || strings.Contains(rec.Body.String(), "bob secret") {
		t.Fatalf("another user's history must be refused: %d", rec.Code)
	}
}
