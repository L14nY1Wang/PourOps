package pos

import (
	"sync"
	"time"
)

// actorRateLimiter 是轻量的进程内按操作员滑动窗口限频器（无后台 goroutine，惰性清理过期键）。
type actorRateLimiter struct {
	mu     sync.Mutex
	limit  int
	window time.Duration
	nowFn  func() time.Time
	hits   map[string][]time.Time
}

func newActorRateLimiter(limit int, window time.Duration) *actorRateLimiter {
	return &actorRateLimiter{
		limit:  limit,
		window: window,
		nowFn:  time.Now,
		hits:   make(map[string][]time.Time),
	}
}

func (l *actorRateLimiter) Allow(actor string) bool {
	if l == nil || l.limit <= 0 || l.window <= 0 {
		return true
	}
	now := l.nowFn()
	cutoff := now.Add(-l.window)

	l.mu.Lock()
	defer l.mu.Unlock()

	if l.hits == nil {
		l.hits = make(map[string][]time.Time)
	}
	if len(l.hits) > 256 {
		for k, ts := range l.hits {
			kept := pruneTimes(ts, cutoff)
			if len(kept) == 0 {
				delete(l.hits, k)
			} else {
				l.hits[k] = kept
			}
		}
	}

	ts := pruneTimes(l.hits[actor], cutoff)
	if len(ts) >= l.limit {
		l.hits[actor] = ts
		return false
	}
	l.hits[actor] = append(ts, now)
	return true
}

func pruneTimes(ts []time.Time, cutoff time.Time) []time.Time {
	idx := 0
	for idx < len(ts) && !ts[idx].After(cutoff) {
		idx++
	}
	if idx == 0 {
		return ts
	}
	if idx >= len(ts) {
		return nil
	}
	return append(ts[:0], ts[idx:]...)
}
