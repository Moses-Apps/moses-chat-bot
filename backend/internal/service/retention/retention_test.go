package retention

import (
	"context"
	"sync"
	"testing"
	"time"
)

type fakeStore struct {
	mu      sync.Mutex
	cutoffs []time.Time
}

func (f *fakeStore) DeleteMessagesOlderThan(_ context.Context, cutoff time.Time) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cutoffs = append(f.cutoffs, cutoff)
	return 3, nil
}

func TestSweepOnce_DeletesOlderThanRetentionDays(t *testing.T) {
	st := &fakeStore{}
	now := time.Date(2026, 6, 30, 12, 0, 0, 0, time.UTC)
	s := New(st, 30)
	s.Now = func() time.Time { return now }

	n, err := s.SweepOnce(context.Background())
	if err != nil || n != 3 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	want := now.AddDate(0, 0, -30)
	if len(st.cutoffs) != 1 || !st.cutoffs[0].Equal(want) {
		t.Fatalf("cutoff %v, want %v", st.cutoffs, want)
	}
}

func TestZeroDaysKeepsEverything(t *testing.T) {
	st := &fakeStore{}
	s := New(st, 0)
	n, err := s.SweepOnce(context.Background())
	if err != nil || n != 0 || len(st.cutoffs) != 0 {
		t.Fatalf("retention 0 must delete nothing: n=%d err=%v calls=%d", n, err, len(st.cutoffs))
	}
	if s.Enabled() {
		t.Fatal("retention 0 is disabled")
	}
}

func TestRunStopsWithContext(t *testing.T) {
	st := &fakeStore{}
	s := New(st, 7)
	ctx, cancel := context.WithCancel(context.Background())
	sleeps := 0
	s.Sleep = func(ctx context.Context, _ time.Duration) error {
		sleeps++
		if sleeps == 2 {
			cancel()
		}
		return ctx.Err()
	}
	s.Run(ctx) // must return, not hang
	if len(st.cutoffs) < 1 {
		t.Fatal("expected a sweep before stopping")
	}
}
