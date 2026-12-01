package linker

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"moses-chat-bot/backend/internal/service/crypto"
)

// The link rules (claim, two-sided confirmation, ownership) are tested without a
// database in flow_test.go against fakeStore. The real SQL is exercised by
// internal/db/store_test.go (TestPendingLinkTwoSidedPromotion), which needs
// Postgres and is skipped without one.

// newTestEnvelope returns an envelope with a random single master key.
func newTestEnvelope(t *testing.T) *crypto.Envelope {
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
