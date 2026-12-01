package relay

import (
	"sync"
	"time"

	"github.com/google/uuid"
)

// inboundLimiter is a per-link sliding-window cap on model turns. Counts live
// in memory: a restart resets them, which only ever loosens the cap for one
// minute.
type inboundLimiter struct {
	mu   sync.Mutex
	seen map[uuid.UUID][]time.Time
}

func newInboundLimiter() *inboundLimiter {
	return &inboundLimiter{seen: map[uuid.UUID][]time.Time{}}
}

const inboundWindow = time.Minute

// allow records an attempt and reports whether it is within max per window.
func (l *inboundLimiter) allow(id uuid.UUID, now time.Time, max int) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	cut := now.Add(-inboundWindow)
	kept := l.seen[id][:0]
	for _, t := range l.seen[id] {
		if t.After(cut) {
			kept = append(kept, t)
		}
	}
	if len(kept) >= max {
		l.seen[id] = kept
		return false
	}
	l.seen[id] = append(kept, now)
	return true
}
