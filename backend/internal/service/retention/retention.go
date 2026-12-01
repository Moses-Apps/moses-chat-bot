// Package retention deletes relay history that has outlived its purpose.
// Message text is the most sensitive thing the bot stores (people's chats with
// their assistant), so it expires instead of accumulating forever.
package retention

import (
	"context"
	"log/slog"
	"time"
)

// Store is the one operation the sweeper needs.
type Store interface {
	DeleteMessagesOlderThan(ctx context.Context, cutoff time.Time) (int64, error)
}

// Sweeper periodically deletes chat_relay_messages older than Days.
type Sweeper struct {
	Store    Store
	Days     int
	Interval time.Duration
	Now      func() time.Time
	Sleep    func(ctx context.Context, d time.Duration) error
	Logger   *slog.Logger
}

// New builds a sweeper. days <= 0 disables it (history is kept).
func New(store Store, days int) *Sweeper {
	return &Sweeper{
		Store:    store,
		Days:     days,
		Interval: 6 * time.Hour,
		Now:      time.Now,
		Sleep:    sleep,
		Logger:   slog.Default(),
	}
}

// Enabled reports whether the sweeper deletes anything.
func (s *Sweeper) Enabled() bool { return s.Days > 0 }

// SweepOnce deletes messages older than the retention and returns the count.
func (s *Sweeper) SweepOnce(ctx context.Context) (int64, error) {
	if !s.Enabled() {
		return 0, nil
	}
	return s.Store.DeleteMessagesOlderThan(ctx, s.Now().AddDate(0, 0, -s.Days))
}

// Run sweeps now and then every Interval until ctx ends.
func (s *Sweeper) Run(ctx context.Context) {
	if !s.Enabled() {
		return
	}
	for {
		if n, err := s.SweepOnce(ctx); err != nil {
			s.Logger.Warn("retention sweep failed", slog.String("err", err.Error()))
		} else if n > 0 {
			s.Logger.Info("retention sweep", slog.Int64("deleted", n), slog.Int("days", s.Days))
		}
		if err := s.Sleep(ctx, s.Interval); err != nil {
			return
		}
	}
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
