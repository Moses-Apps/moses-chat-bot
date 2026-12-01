package linker

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"moses-chat-bot/backend/internal/service/linker/linkertest"
)

// The link flow is confirmed on BOTH sides, so a code someone else made cannot
// silently bind a victim's Telegram to the attacker's Moses account.

var (
	tenant   = uuid.MustParse("22222222-2222-4222-8222-222222222222")
	attacker = uuid.MustParse("aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa")
	victim   = uuid.MustParse("bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb")
)

type rig struct {
	l   *Linker
	st  *linkertest.Store
	now time.Time
}

func newRig(t *testing.T) *rig {
	t.Helper()
	st := linkertest.New()
	r := &rig{st: st, now: time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)}
	r.l = New(st, newTestEnvelope(t))
	r.l.Now = func() time.Time { return r.now }
	return r
}

func (r *rig) code(t *testing.T, user uuid.UUID, name string) string {
	t.Helper()
	code, _, err := r.l.CreateCode(context.Background(), NewCode{
		TenantID: tenant, UserID: user, OwnerID: user, OwnerName: name, WorkspaceName: "Acme",
		APIKey: "fake-key-" + name, ExpiresIn: 60 * time.Second,
	})
	require.NoError(t, err)
	return code
}

func TestCreateCode_RefusesAKeyThatIsNotTheViewers(t *testing.T) {
	r := newRig(t)
	_, _, err := r.l.CreateCode(context.Background(), NewCode{
		TenantID: tenant, UserID: victim, OwnerID: attacker, OwnerName: "x", WorkspaceName: "w", APIKey: "k",
	})
	assert.True(t, errors.Is(err, ErrOwnerMismatch), "a key whose owner is not the viewer must never be stored")
	assert.Zero(t, r.st.PendingCount())
}

func TestClaim_NamesTheMosesAccountAndLinksNothing(t *testing.T) {
	r := newRig(t)
	code := r.code(t, attacker, "Mallory Attacker")
	r.l.RegisterKnown("telegram", "tg-victim")

	pl, err := r.l.ClaimCode(context.Background(), code, "telegram", "tg-victim", "Vic Tim")
	require.NoError(t, err)
	assert.Equal(t, "Mallory Attacker", *pl.MosesUserName, "the Telegram reply must be able to name whose account this is")
	assert.Equal(t, "Acme", *pl.WorkspaceName)
	_, err = r.st.GetActiveLinkByProviderUser(context.Background(), "telegram", "tg-victim")
	assert.Error(t, err, "claiming alone binds nothing")
}

func TestAttack_VictimSaysYesButAttackerNeverConfirmsOrViceVersa(t *testing.T) {
	ctx := context.Background()
	r := newRig(t)
	code := r.code(t, attacker, "Mallory")
	r.l.RegisterKnown("telegram", "tg-victim")
	_, err := r.l.ClaimCode(ctx, code, "telegram", "tg-victim", "Vic")
	require.NoError(t, err)

	// Victim confirms in Telegram only: still not linked, waiting for Moses.
	out, err := r.l.ConfirmFromProvider(ctx, "telegram", "tg-victim")
	require.NoError(t, err)
	assert.Nil(t, out.Linked)
	assert.Equal(t, WaitingForMoses, out.Waiting)
	_, err = r.st.GetActiveLinkByProviderUser(ctx, "telegram", "tg-victim")
	assert.Error(t, err)

	// A different Moses user cannot confirm someone else's code.
	_, err = r.l.ConfirmFromMoses(ctx, tenant, victim, code)
	assert.Error(t, err)
	_, err = r.st.GetActiveLinkByProviderUser(ctx, "telegram", "tg-victim")
	assert.Error(t, err)

	// The code's own Moses user confirms: now, and only now, the link exists.
	out, err = r.l.ConfirmFromMoses(ctx, tenant, attacker, code)
	require.NoError(t, err)
	require.NotNil(t, out.Linked)
	assert.Equal(t, attacker, out.Linked.MosesUserID)
	assert.Equal(t, attacker, *out.Linked.KeyOwnerID, "the verified owner is stored with the link")
}

func TestAttack_MosesSideConfirmsFirstButTheVictimNeverAnswers(t *testing.T) {
	ctx := context.Background()
	r := newRig(t)
	code := r.code(t, attacker, "Mallory")
	r.l.RegisterKnown("telegram", "tg-victim")
	_, err := r.l.ClaimCode(ctx, code, "telegram", "tg-victim", "Vic")
	require.NoError(t, err)

	out, err := r.l.ConfirmFromMoses(ctx, tenant, attacker, code)
	require.NoError(t, err)
	assert.Nil(t, out.Linked)
	assert.Equal(t, WaitingForProvider, out.Waiting)
	_, err = r.st.GetActiveLinkByProviderUser(ctx, "telegram", "tg-victim")
	assert.Error(t, err, "without the Telegram owner's own yes there is no link")

	// The victim's yes completes it (they were shown whose account it is).
	out, err = r.l.ConfirmFromProvider(ctx, "telegram", "tg-victim")
	require.NoError(t, err)
	assert.NotNil(t, out.Linked)
}

func TestConfirmFromMoses_BeforeAnyClaimIsRefused(t *testing.T) {
	r := newRig(t)
	code := r.code(t, attacker, "Mallory")
	_, err := r.l.ConfirmFromMoses(context.Background(), tenant, attacker, code)
	assert.True(t, errors.Is(err, ErrNotClaimed))
}

func TestCodeIsSingleUseAndHasOneClaimant(t *testing.T) {
	ctx := context.Background()
	r := newRig(t)
	code := r.code(t, attacker, "Mallory")
	r.l.RegisterKnown("telegram", "tg-a")
	r.l.RegisterKnown("telegram", "tg-b")

	_, err := r.l.ClaimCode(ctx, code, "telegram", "tg-a", "A")
	require.NoError(t, err)
	_, err = r.l.ClaimCode(ctx, code, "telegram", "tg-b", "B")
	assert.True(t, errors.Is(err, ErrInvalidCode), "a second claimant must not be able to take a claimed code")

	_, err = r.l.ConfirmFromProvider(ctx, "telegram", "tg-a")
	require.NoError(t, err)
	_, err = r.l.ConfirmFromMoses(ctx, tenant, attacker, code)
	require.NoError(t, err)
	_, err = r.l.ClaimCode(ctx, code, "telegram", "tg-b", "B")
	assert.True(t, errors.Is(err, ErrInvalidCode), "a used code is gone")
}

func TestConfirmationWindowIsFiveMinutesAfterTheClaim(t *testing.T) {
	ctx := context.Background()
	r := newRig(t)
	code := r.code(t, attacker, "Mallory")
	r.l.RegisterKnown("telegram", "tg-v")
	_, err := r.l.ClaimCode(ctx, code, "telegram", "tg-v", "V")
	require.NoError(t, err)

	r.now = r.now.Add(5*time.Minute + time.Second)
	_, err = r.l.ConfirmFromProvider(ctx, "telegram", "tg-v")
	assert.True(t, errors.Is(err, ErrExpired))
	_, err = r.l.ConfirmFromMoses(ctx, tenant, attacker, code)
	assert.Error(t, err)
}

func TestClaimAfterTheCodeLifetimeIsRefused(t *testing.T) {
	r := newRig(t)
	code := r.code(t, attacker, "Mallory")
	r.l.RegisterKnown("telegram", "tg-v")
	r.now = r.now.Add(61 * time.Second)
	_, err := r.l.ClaimCode(context.Background(), code, "telegram", "tg-v", "V")
	assert.True(t, errors.Is(err, ErrExpired))
}

func TestClaim_GatesStillApply(t *testing.T) {
	ctx := context.Background()
	r := newRig(t)
	code := r.code(t, attacker, "Mallory")
	_, err := r.l.ClaimCode(ctx, code, "telegram", "tg-unknown", "U")
	assert.True(t, errors.Is(err, ErrUnknownUser), "must /start first")

	r.l.RegisterKnown("telegram", "tg-v")
	for i := 0; i < 3; i++ {
		_, err = r.l.ClaimCode(ctx, "ffffff", "telegram", "tg-v", "V")
		assert.True(t, errors.Is(err, ErrInvalidCode))
	}
	_, err = r.l.ClaimCode(ctx, code, "telegram", "tg-v", "V")
	assert.True(t, errors.Is(err, ErrLockedOut), "three failures lock the account out even for a good code")
}

func TestClaim_AlreadyLinkedTelegramUserIsRefused(t *testing.T) {
	ctx := context.Background()
	r := newRig(t)
	r.l.RegisterKnown("telegram", "tg-v")
	c1 := r.code(t, attacker, "Mallory")
	_, _ = r.l.ClaimCode(ctx, c1, "telegram", "tg-v", "V")
	_, _ = r.l.ConfirmFromProvider(ctx, "telegram", "tg-v")
	_, err := r.l.ConfirmFromMoses(ctx, tenant, attacker, c1)
	require.NoError(t, err)

	c2 := r.code(t, victim, "Vic")
	_, err = r.l.ClaimCode(ctx, c2, "telegram", "tg-v", "V")
	assert.True(t, errors.Is(err, ErrAlreadyLinked))
}

func TestPoll_ShowsTheClaimantOnlyToTheCodesOwner(t *testing.T) {
	ctx := context.Background()
	r := newRig(t)
	code := r.code(t, attacker, "Mallory")
	r.l.RegisterKnown("telegram", "tg-v")

	res, err := r.l.Poll(ctx, tenant, attacker, code)
	require.NoError(t, err)
	assert.Equal(t, StatusPending, res.Status)

	_, err = r.l.ClaimCode(ctx, code, "telegram", "tg-v", "Vic Tim")
	require.NoError(t, err)
	res, err = r.l.Poll(ctx, tenant, attacker, code)
	require.NoError(t, err)
	assert.Equal(t, StatusClaimed, res.Status)
	require.NotNil(t, res.Claim)
	assert.Equal(t, "Vic Tim", res.Claim.ProviderName)

	res, err = r.l.Poll(ctx, tenant, victim, code)
	require.NoError(t, err)
	assert.Equal(t, StatusUnknown, res.Status, "another Moses user learns nothing about the code")
	assert.Nil(t, res.Claim)
}

func TestRejectFromMoses_DropsTheCode(t *testing.T) {
	ctx := context.Background()
	r := newRig(t)
	code := r.code(t, attacker, "Mallory")
	r.l.RegisterKnown("telegram", "tg-v")
	_, _ = r.l.ClaimCode(ctx, code, "telegram", "tg-v", "V")
	require.NoError(t, r.l.RejectFromMoses(ctx, tenant, attacker, code))
	_, err := r.l.ConfirmFromProvider(ctx, "telegram", "tg-v")
	assert.Error(t, err)
}

func TestUnlink_OnlyTheOwnerCan(t *testing.T) {
	ctx := context.Background()
	r := newRig(t)
	r.l.RegisterKnown("telegram", "tg-v")
	code := r.code(t, attacker, "Mallory")
	_, _ = r.l.ClaimCode(ctx, code, "telegram", "tg-v", "V")
	_, _ = r.l.ConfirmFromProvider(ctx, "telegram", "tg-v")
	out, err := r.l.ConfirmFromMoses(ctx, tenant, attacker, code)
	require.NoError(t, err)

	assert.True(t, errors.Is(r.l.Unlink(ctx, tenant, victim, out.Linked.ID), ErrLinkNotFound), "another user cannot unlink it")
	require.NoError(t, r.l.Unlink(ctx, tenant, attacker, out.Linked.ID))
}

func TestDiscardClaim_RemovesTheCodeAndNothingElseOfTheClaimant(t *testing.T) {
	ctx := context.Background()
	r := newRig(t)
	code := r.code(t, attacker, "Mallory")
	r.l.RegisterKnown("telegram", "tg-v")
	_, err := r.l.ClaimCode(ctx, code, "telegram", "tg-v", "V")
	require.NoError(t, err)

	require.NoError(t, r.l.DiscardClaim(ctx, "telegram", "tg-v"))
	assert.Zero(t, r.st.PendingCount())
	assert.True(t, errors.Is(r.l.DiscardClaim(ctx, "telegram", "tg-v"), ErrNothingToConfirm), "nothing left to discard")
	_, err = r.l.ConfirmFromMoses(ctx, tenant, attacker, code)
	assert.Error(t, err)
}
