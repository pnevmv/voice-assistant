package router

import (
	"sync"
	"time"
)

// breaker is a per-target circuit breaker: closed → open after Threshold
// consecutive failures → half-open after OpenFor (one probe at a time) →
// closed on probe success, open again on probe failure.
type breaker struct {
	mu        sync.Mutex
	threshold int
	openFor   time.Duration

	failures  int
	openUntil time.Time
	state     breakerState
	probing   bool
}

type breakerState int

const (
	stateClosed breakerState = iota
	stateOpen
	stateHalfOpen
)

func (b *breaker) allow(now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch b.state {
	case stateClosed:
		return true
	case stateOpen:
		if now.Before(b.openUntil) {
			return false
		}
		b.state, b.probing = stateHalfOpen, true
		return true
	default: // half-open: a single probe at a time
		if b.probing {
			return false
		}
		b.probing = true
		return true
	}
}

// isOpen reports whether new calls are currently refused; used to stop a retry
// loop as soon as the breaker trips.
func (b *breaker) isOpen(now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.state == stateOpen && now.Before(b.openUntil)
}

func (b *breaker) success() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.failures, b.state, b.probing = 0, stateClosed, false
}

func (b *breaker) failure(now time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.probing = false
	if b.state == stateHalfOpen {
		b.state, b.openUntil = stateOpen, now.Add(b.openFor)
		return
	}
	b.failures++
	if b.failures >= b.threshold {
		b.state, b.openUntil = stateOpen, now.Add(b.openFor)
	}
}

// release frees a half-open probe slot without counting a result (the call was
// cancelled by the caller, which says nothing about the provider's health).
func (b *breaker) release() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.probing = false
}
