// Package liveactivity carries numeric observations between the Manager,
// local admission and semantic timing. It never holds content or callbacks.
package liveactivity

import (
	"context"
	"sync/atomic"
	"time"
)

type queueKey struct{}

// ObserveQueue is scoped to a single Acquire call. Multiple concurrent attempts
// may share the same counter.
func ObserveQueue(ctx context.Context, n *atomic.Int32) context.Context {
	return context.WithValue(ctx, queueKey{}, n)
}

// QueueCounter is resolved before the engine lock, so no Context method is
// invoked under that lock on behalf of an observer.
func QueueCounter(ctx context.Context) *atomic.Int32 {
	n, _ := ctx.Value(queueKey{}).(*atomic.Int32)
	return n
}

type timingKey struct{}

// Attempt holds only the latest upstream timing generation of one executor
// dispatch. Old response readers can finish without changing a later attempt.
type Attempt struct{ current atomic.Pointer[Timing] }

type Timing struct {
	reasoning, answer atomic.Int64
}

func (a *Attempt) WithContext(ctx context.Context) context.Context {
	return context.WithValue(ctx, timingKey{}, a)
}

func FromContext(ctx context.Context) *Attempt {
	if ctx == nil {
		return nil
	}
	a, _ := ctx.Value(timingKey{}).(*Attempt)
	return a
}

func (a *Attempt) Begin() *Timing {
	if a == nil {
		return nil
	}
	t := &Timing{}
	a.current.Store(t)
	return t
}

// Store milliseconds plus one so a measured zero survives the API round trip.
func (t *Timing) Reasoning(d time.Duration) {
	if t != nil {
		t.reasoning.Store(d.Milliseconds() + 1)
	}
}

func (t *Timing) Answer(d time.Duration) {
	if t != nil {
		t.answer.Store(d.Milliseconds() + 1)
	}
}

func (a *Attempt) Milliseconds() (reasoning, answer *int64) {
	if a == nil {
		return nil, nil
	}
	if t := a.current.Load(); t != nil {
		if n := t.reasoning.Load() - 1; n >= 0 {
			reasoning = &n
		}
		if n := t.answer.Load() - 1; n >= 0 {
			answer = &n
		}
	}
	return
}
