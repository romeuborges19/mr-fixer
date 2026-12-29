package engine

import "time"

const (
	backoffBase = 10 * time.Second
	backoffMax  = 5 * time.Minute
)

type backoffEntry struct {
	failures  int
	retryAt   time.Time
	lastError string
}

type backoffTracker struct {
	entries map[string]*backoffEntry
}

func (b *backoffTracker) active(key string, now time.Time) bool {
	e, ok := b.entries[key]
	return ok && now.Before(e.retryAt)
}

func (b *backoffTracker) fail(key string, now time.Time, err error) (time.Duration, bool) {
	if b.entries == nil {
		b.entries = make(map[string]*backoffEntry)
	}
	e, ok := b.entries[key]
	if !ok {
		e = &backoffEntry{}
		b.entries[key] = e
	}
	e.failures++
	delay := min(time.Duration(1<<min(e.failures-1, 5))*backoffBase, backoffMax)
	e.retryAt = now.Add(delay)
	changed := e.lastError != err.Error()
	e.lastError = err.Error()
	return delay, changed
}

func (b *backoffTracker) succeed(key string) bool {
	_, ok := b.entries[key]
	delete(b.entries, key)
	return ok
}
