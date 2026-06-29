package autopilot

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"moses-chat-bot/backend/internal/db"
	"moses-chat-bot/backend/internal/mosesclient"
	"moses-chat-bot/backend/internal/service/crypto"
)

// ---------------------------------------------------------------------
// Fake store
// ---------------------------------------------------------------------

type fakeStore struct {
	mu sync.Mutex

	links       map[uuid.UUID]*db.ChatRelayLink  // by link.ID
	chatState   map[string]*db.ProviderChatState // key = linkID|providerChatID
	deactivated map[uuid.UUID]string             // linkID -> reason
}

func newFakeStore() *fakeStore {
	return &fakeStore{
		links:       map[uuid.UUID]*db.ChatRelayLink{},
		chatState:   map[string]*db.ProviderChatState{},
		deactivated: map[uuid.UUID]string{},
	}
}

func (f *fakeStore) seedLink(link *db.ChatRelayLink) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := *link
	f.links[link.ID] = &cp
}

func key(linkID uuid.UUID, providerChatID string) string {
	return linkID.String() + "|" + providerChatID
}

func (f *fakeStore) GetOrCreate(_ context.Context, linkID uuid.UUID, providerChatID string) (*db.ProviderChatState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	k := key(linkID, providerChatID)
	if s, ok := f.chatState[k]; ok {
		return cloneState(s), nil
	}
	s := &db.ProviderChatState{
		ID:             uuid.New(),
		LinkID:         linkID,
		ProviderChatID: providerChatID,
		CreatedAt:      time.Now(),
		UpdatedAt:      time.Now(),
	}
	f.chatState[k] = s
	return cloneState(s), nil
}

func (f *fakeStore) UpdateConversationID(_ context.Context, linkID uuid.UUID, providerChatID string, conversationID uuid.UUID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	row, ok := f.chatState[key(linkID, providerChatID)]
	if !ok {
		return fmt.Errorf("UpdateConversationID: row not found")
	}
	v := conversationID
	row.MosesConversationID = &v
	row.UpdatedAt = time.Now()
	return nil
}

func (f *fakeStore) SetAutopilotEnabled(_ context.Context, linkID uuid.UUID, providerChatID string, enabled bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	row, ok := f.chatState[key(linkID, providerChatID)]
	if !ok {
		return fmt.Errorf("SetAutopilotEnabled: row not found")
	}
	row.AutopilotEnabled = enabled
	row.AutopilotSessionID = nil
	row.UpdatedAt = time.Now()
	return nil
}

func (f *fakeStore) DeactivateLink(_ context.Context, _ uuid.UUID, id uuid.UUID, reason string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deactivated[id] = reason
	if l, ok := f.links[id]; ok {
		l.IsActive = false
	}
	return nil
}

func (f *fakeStore) deactivationReason(id uuid.UUID) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.deactivated[id]
	return r, ok
}

func (f *fakeStore) getState(linkID uuid.UUID, providerChatID string) *db.ProviderChatState {
	f.mu.Lock()
	defer f.mu.Unlock()
	if s, ok := f.chatState[key(linkID, providerChatID)]; ok {
		return cloneState(s)
	}
	return nil
}

func cloneState(s *db.ProviderChatState) *db.ProviderChatState {
	cp := *s
	if s.MosesConversationID != nil {
		v := *s.MosesConversationID
		cp.MosesConversationID = &v
	}
	if s.AutopilotSessionID != nil {
		v := *s.AutopilotSessionID
		cp.AutopilotSessionID = &v
	}
	return &cp
}

// ---------------------------------------------------------------------
// Fake mosesclient
// ---------------------------------------------------------------------

type fakeMosesClient struct {
	mu sync.Mutex

	// CreateConversation
	createConv   *mosesclient.Conversation
	createErr    error
	createCalls  atomic.Int32

	// SetConversationAutopilot
	setErr     error
	setReturns bool // value returned (defaults to the requested value)
	setCalls   atomic.Int32
	lastSetVal bool

	// GetConversationAutopilot
	getEnabled bool
	getErr     error
	getCalls   atomic.Int32

	lastBearer string
}

func (f *fakeMosesClient) CreateConversation(_ context.Context, _ mosesclient.CreateConversationOpts) (*mosesclient.Conversation, error) {
	f.createCalls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.createErr != nil {
		return nil, f.createErr
	}
	if f.createConv != nil {
		return f.createConv, nil
	}
	return &mosesclient.Conversation{ID: uuid.New(), CreatedAt: time.Now()}, nil
}

func (f *fakeMosesClient) SetConversationAutopilot(_ context.Context, _ uuid.UUID, enabled bool) (bool, error) {
	f.setCalls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastSetVal = enabled
	if f.setErr != nil {
		return false, f.setErr
	}
	return enabled, nil
}

func (f *fakeMosesClient) GetConversationAutopilot(_ context.Context, _ uuid.UUID) (bool, error) {
	f.getCalls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.getErr != nil {
		return false, f.getErr
	}
	return f.getEnabled, nil
}

// ---------------------------------------------------------------------
// Test fixture
// ---------------------------------------------------------------------

type fixture struct {
	store    *fakeStore
	envelope *crypto.Envelope
	moses    *fakeMosesClient
	svc      *Service
	link     *db.ChatRelayLink
}

func newEnvelope(t *testing.T) *crypto.Envelope {
	t.Helper()
	raw := make([]byte, 32)
	_, err := rand.Read(raw)
	require.NoError(t, err)
	mkJSON := map[string]interface{}{
		"keys":   map[string]string{"v1": base64.StdEncoding.EncodeToString(raw)},
		"active": "v1",
	}
	b, err := json.Marshal(mkJSON)
	require.NoError(t, err)
	t.Setenv("CHAT_BOT_MASTER_KEY", string(b))
	mk, err := crypto.LoadMasterKeysFromEnv()
	require.NoError(t, err)
	env, err := crypto.NewEnvelope(mk)
	require.NoError(t, err)
	return env
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	store := newFakeStore()
	env := newEnvelope(t)
	moses := &fakeMosesClient{}

	tenantID := uuid.New()
	mosesUserID := uuid.New()
	linkID := uuid.New()

	ct, keyID, err := env.Encrypt(tenantID, []byte("bearer-"+linkID.String()))
	require.NoError(t, err)

	link := &db.ChatRelayLink{
		ID:              linkID,
		MosesUserID:     mosesUserID,
		TenantID:        tenantID,
		Provider:        "telegram",
		ProviderUserID:  "tg-" + linkID.String()[:8],
		EncryptedAPIKey: ct,
		EncryptionKeyID: keyID,
		IsActive:        true,
	}
	store.seedLink(link)

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	svc := New(store, func(bearer string) MosesClient {
		moses.mu.Lock()
		moses.lastBearer = bearer
		moses.mu.Unlock()
		return moses
	}, env, logger)

	return &fixture{
		store:    store,
		envelope: env,
		moses:    moses,
		svc:      svc,
		link:     link,
	}
}

// seedConversation binds a conversation id to the chat-state row so a test
// can exercise the "conversation already exists" path.
func (fx *fixture) seedConversation(t *testing.T, providerChatID string, convID uuid.UUID, enabled bool) {
	t.Helper()
	ctx := context.Background()
	_, err := fx.store.GetOrCreate(ctx, fx.link.ID, providerChatID)
	require.NoError(t, err)
	require.NoError(t, fx.store.UpdateConversationID(ctx, fx.link.ID, providerChatID, convID))
	require.NoError(t, fx.store.SetAutopilotEnabled(ctx, fx.link.ID, providerChatID, enabled))
}

// apiErr builds a *mosesclient.APIError equivalent to what the real client
// returns from a 4xx/5xx response, so errors.Is(err, ErrUnauthorized) etc.
// stay honest.
func apiErr(status int) error {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
	}))
	defer srv.Close()
	c := mosesclient.NewClient(srv.URL, mosesclient.BearerAuth{Token: "tok"})
	_, err := c.GetConversationAutopilot(context.Background(), uuid.New())
	if err == nil {
		return errors.New("expected APIError but got nil")
	}
	return err
}

// ---------------------------------------------------------------------
// Start tests
// ---------------------------------------------------------------------

func TestStart_NoConversation_CreatesOne_EnablesFlag(t *testing.T) {
	fx := newFixture(t)
	convID := uuid.New()
	fx.moses.createConv = &mosesclient.Conversation{ID: convID, CreatedAt: time.Now()}

	reply, err := fx.svc.Start(context.Background(), fx.link, "chat-1")
	require.NoError(t, err)
	assert.Contains(t, reply, "Autopilot is ON")
	assert.NotContains(t, reply, "session", "no autonomous session in the decoupled model")

	// A conversation was created and bound, the flag was set, and the local
	// mirror reflects it.
	assert.Equal(t, int32(1), fx.moses.createCalls.Load())
	assert.Equal(t, int32(1), fx.moses.setCalls.Load())
	assert.True(t, fx.moses.lastSetVal, "Start must enable, not disable")

	state := fx.store.getState(fx.link.ID, "chat-1")
	require.NotNil(t, state)
	require.NotNil(t, state.MosesConversationID)
	assert.Equal(t, convID, *state.MosesConversationID)
	assert.True(t, state.AutopilotEnabled)
	assert.Nil(t, state.AutopilotSessionID, "the session column is retired")
}

func TestStart_ExistingConversation_ReusesIt_NoCreate(t *testing.T) {
	fx := newFixture(t)
	convID := uuid.New()
	fx.seedConversation(t, "chat-1", convID, false)

	reply, err := fx.svc.Start(context.Background(), fx.link, "chat-1")
	require.NoError(t, err)
	assert.Contains(t, reply, "Autopilot is ON")

	assert.Equal(t, int32(0), fx.moses.createCalls.Load(), "must reuse the bound conversation")
	assert.Equal(t, int32(1), fx.moses.setCalls.Load())

	state := fx.store.getState(fx.link.ID, "chat-1")
	require.NotNil(t, state)
	assert.Equal(t, convID, *state.MosesConversationID)
	assert.True(t, state.AutopilotEnabled)
}

func TestStart_PermissionDenied_403_SurfacesFriendly_NoPersist(t *testing.T) {
	fx := newFixture(t)
	fx.seedConversation(t, "chat-1", uuid.New(), false)
	fx.moses.setErr = apiErr(http.StatusForbidden)

	reply, err := fx.svc.Start(context.Background(), fx.link, "chat-1")
	require.NoError(t, err, "a 403 collapses to a friendly reply, not an error return")
	assert.Contains(t, reply, "permission")

	state := fx.store.getState(fx.link.ID, "chat-1")
	require.NotNil(t, state)
	assert.False(t, state.AutopilotEnabled, "flag must not be mirrored on when the platform refused")
}

func TestStart_Revoked_401_DeactivatesLink(t *testing.T) {
	fx := newFixture(t)
	fx.seedConversation(t, "chat-1", uuid.New(), false)
	fx.moses.setErr = apiErr(http.StatusUnauthorized)

	reply, err := fx.svc.Start(context.Background(), fx.link, "chat-1")
	require.NoError(t, err)
	assert.Contains(t, reply, "revoked")

	reason, ok := fx.store.deactivationReason(fx.link.ID)
	require.True(t, ok)
	assert.Equal(t, "platform_401", reason)
}

// ---------------------------------------------------------------------
// Stop tests
// ---------------------------------------------------------------------

func TestStop_NoConversation_FriendlyNoOp(t *testing.T) {
	fx := newFixture(t)
	reply, err := fx.svc.Stop(context.Background(), fx.link, "chat-1")
	require.NoError(t, err)
	assert.Contains(t, reply, "already off")
	assert.Equal(t, int32(0), fx.moses.setCalls.Load(), "no platform call when nothing is bound")
}

func TestStop_HappyPath_DisablesFlag(t *testing.T) {
	fx := newFixture(t)
	convID := uuid.New()
	fx.seedConversation(t, "chat-1", convID, true)

	reply, err := fx.svc.Stop(context.Background(), fx.link, "chat-1")
	require.NoError(t, err)
	assert.Contains(t, reply, "Autopilot is OFF")
	assert.Equal(t, int32(1), fx.moses.setCalls.Load())
	assert.False(t, fx.moses.lastSetVal, "Stop must disable")

	state := fx.store.getState(fx.link.ID, "chat-1")
	require.NotNil(t, state)
	assert.False(t, state.AutopilotEnabled)
}

func TestStop_Backend404_ClearsLocalMirror(t *testing.T) {
	fx := newFixture(t)
	fx.seedConversation(t, "chat-1", uuid.New(), true)
	fx.moses.setErr = apiErr(http.StatusNotFound)

	reply, err := fx.svc.Stop(context.Background(), fx.link, "chat-1")
	require.NoError(t, err)
	assert.Contains(t, reply, "off")

	state := fx.store.getState(fx.link.ID, "chat-1")
	require.NotNil(t, state)
	assert.False(t, state.AutopilotEnabled)
}

// ---------------------------------------------------------------------
// Status tests
// ---------------------------------------------------------------------

func TestStatus_NoConversation_ReportsOff(t *testing.T) {
	fx := newFixture(t)
	reply, err := fx.svc.Status(context.Background(), fx.link, "chat-1")
	require.NoError(t, err)
	assert.Contains(t, reply, "off")
	assert.Equal(t, int32(0), fx.moses.getCalls.Load())
}

func TestStatus_EnabledOnPlatform_ReportsOn(t *testing.T) {
	fx := newFixture(t)
	fx.seedConversation(t, "chat-1", uuid.New(), false)
	fx.moses.getEnabled = true

	reply, err := fx.svc.Status(context.Background(), fx.link, "chat-1")
	require.NoError(t, err)
	assert.Contains(t, reply, "Autopilot is ON")
	assert.Equal(t, int32(1), fx.moses.getCalls.Load())

	// Local mirror reconciled to the platform's authoritative value.
	state := fx.store.getState(fx.link.ID, "chat-1")
	require.NotNil(t, state)
	assert.True(t, state.AutopilotEnabled)
}

func TestStatus_DisabledOnPlatform_ReportsOff(t *testing.T) {
	fx := newFixture(t)
	fx.seedConversation(t, "chat-1", uuid.New(), true)
	fx.moses.getEnabled = false

	reply, err := fx.svc.Status(context.Background(), fx.link, "chat-1")
	require.NoError(t, err)
	assert.Contains(t, reply, "Autopilot is OFF")

	state := fx.store.getState(fx.link.ID, "chat-1")
	require.NotNil(t, state)
	assert.False(t, state.AutopilotEnabled, "mirror reconciled down to the platform value")
}

func TestStatus_Backend404_ClearsAndReportsOff(t *testing.T) {
	fx := newFixture(t)
	fx.seedConversation(t, "chat-1", uuid.New(), true)
	fx.moses.getErr = apiErr(http.StatusNotFound)

	reply, err := fx.svc.Status(context.Background(), fx.link, "chat-1")
	require.NoError(t, err)
	assert.Contains(t, reply, "off")

	state := fx.store.getState(fx.link.ID, "chat-1")
	require.NotNil(t, state)
	assert.False(t, state.AutopilotEnabled)
}

func TestStatus_Revoked_401_DeactivatesLink(t *testing.T) {
	fx := newFixture(t)
	fx.seedConversation(t, "chat-1", uuid.New(), true)
	fx.moses.getErr = apiErr(http.StatusUnauthorized)

	reply, err := fx.svc.Status(context.Background(), fx.link, "chat-1")
	require.NoError(t, err)
	assert.Contains(t, reply, "revoked")

	reason, ok := fx.store.deactivationReason(fx.link.ID)
	require.True(t, ok)
	assert.Equal(t, "platform_401", reason)
}

// Sanity check: compile-time wiring is sound.
func TestNew_DefaultLogger(t *testing.T) {
	svc := New(newFakeStore(), func(string) MosesClient { return &fakeMosesClient{} }, nil, nil)
	assert.NotNil(t, svc.Logger)
}
