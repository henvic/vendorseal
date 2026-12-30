package webui

import (
	"context"
	"sync"
	"time"
)

// taskScope owns the background goroutines and cancellation lifecycle for a
// single review snapshot or session without storing a context.Context in
// long-lived structs. The zero value is ready to use.
type taskScope struct {
	mu      sync.Mutex
	stopped bool
	doneCh  chan struct{}
	nextID  uint64
	cancels map[uint64]context.CancelFunc
	wg      sync.WaitGroup
}

// stop marks the scope stopped, closes its done channel, and cancels all
// active contexts bound to it. It is safe to call more than once.
func (t *taskScope) stop() {
	t.mu.Lock()
	if t.stopped {
		t.mu.Unlock()
		return
	}
	t.stopped = true
	if t.doneCh != nil {
		close(t.doneCh)
	}
	cancels := t.cancels
	t.cancels = nil
	t.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

// stopping reports whether stop has been called on the scope.
func (t *taskScope) stopping() bool {
	t.mu.Lock()
	stopped := t.stopped
	t.mu.Unlock()
	return stopped
}

// done returns a channel that is closed when stop is called.
func (t *taskScope) done() <-chan struct{} {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.doneCh == nil {
		t.doneCh = make(chan struct{})
		if t.stopped {
			close(t.doneCh)
		}
	}
	return t.doneCh
}

// withCancel returns a context canceled when either the returned cancel
// function or stop is called.
func (t *taskScope) withCancel() (context.Context, context.CancelFunc) {
	return t.bind(context.WithCancel(context.Background()))
}

// withTimeout returns a context bounded by timeout that is also canceled when
// either the returned cancel function or stop is called.
func (t *taskScope) withTimeout(timeout time.Duration) (context.Context, context.CancelFunc) {
	return t.bind(context.WithTimeout(context.Background(), timeout))
}

// deriveCancel returns a child context of parent that is canceled when parent
// is canceled, the returned cancel function is called, or stop is called.
func (t *taskScope) deriveCancel(parent context.Context) (context.Context, context.CancelFunc) {
	return t.bind(context.WithCancel(parent))
}

// bind registers cancel with the scope so stop cancels ctx, and wraps cancel
// to unregister itself when the caller finishes.
func (t *taskScope) bind(ctx context.Context, cancel context.CancelFunc) (context.Context, context.CancelFunc) {
	t.mu.Lock()
	if t.stopped {
		t.mu.Unlock()
		cancel()
		return ctx, cancel
	}
	t.nextID++
	id := t.nextID
	if t.cancels == nil {
		t.cancels = make(map[uint64]context.CancelFunc)
	}
	t.cancels[id] = cancel
	t.mu.Unlock()
	return ctx, func() {
		t.mu.Lock()
		delete(t.cancels, id)
		t.mu.Unlock()
		cancel()
	}
}

// goFunc runs fn in a goroutine tracked by wait.
func (t *taskScope) goFunc(fn func()) {
	t.wg.Go(fn)
}

// goRun runs fn in a tracked goroutine with a context canceled when stop is
// called. It always runs fn (with an already-canceled context if already
// stopped) so caller cleanup hooks always execute.
func (t *taskScope) goRun(fn func(context.Context)) {
	ctx, cancel := t.withCancel()
	t.wg.Go(func() {
		defer cancel()
		fn(ctx)
	})
}

// wait blocks until all goroutines started with goFunc or goRun have returned.
func (t *taskScope) wait() {
	t.wg.Wait()
}
