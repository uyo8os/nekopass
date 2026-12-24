package agent

import (
	"context"
	"io"
	"sync/atomic"
	"time"
)

// Every forwarded payload byte is received once and sent once, in either
// direction. Both constraints therefore apply to the same aggregate. A single
// scheduler at the tighter nonzero rate avoids charging the same transfer twice.
func nodeForwardRate(up, down uint64) uint64 {
	if up == 0 || down == 0 {
		return max(up, down)
	}
	return min(up, down)
}

// One scheduler for the lifetime of an Engine, including open connections.
type forwardLimit struct {
	current atomic.Pointer[forwardPacer]
}

type forwardPacer struct {
	bytesPerSecond uint64
	changed        chan struct{}
	turn           chan struct{}
	next           time.Time // protected by turn
}

// Called under Engine.mu. A heartbeat with unchanged settings must not grant
// fresh burst credit. Wake queued transfers when a limit changes or is removed.
func (l *forwardLimit) set(bytesPerSecond uint64) {
	old := l.current.Load()
	if old == nil && bytesPerSecond == 0 || old != nil && old.bytesPerSecond == bytesPerSecond {
		return
	}
	var p *forwardPacer
	if bytesPerSecond != 0 {
		p = &forwardPacer{
			bytesPerSecond: bytesPerSecond,
			changed:        make(chan struct{}),
			turn:           make(chan struct{}, 1),
			next:           time.Now(),
		}
	}
	l.current.Store(p)
	if old != nil {
		close(old.changed)
	}
}

// Serialize scheduling, never socket I/O. Only the head of the queue has a
// timer or consumes credit. Canceled connections leave no future reservations.
func (l *forwardLimit) wait(ctx context.Context, n int) error {
	if n <= 0 {
		return nil
	}
	for {
		p := l.current.Load()
		if p == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-p.changed:
			continue
		case p.turn <- struct{}{}:
		}
		ok := p.pace(ctx, n)
		<-p.turn
		if err := ctx.Err(); err != nil {
			return err
		}
		if ok && l.current.Load() == p {
			return nil
		}
	}
}

func (p *forwardPacer) pace(ctx context.Context, n int) bool {
	// Limit accumulated idle credit to 10 ms, shared across all connections.
	// Charge the whole datagram/chunk before permitting its write.
	now := time.Now()
	start := now.Add(-10 * time.Millisecond)
	if p.next.After(start) {
		start = p.next
	}
	cost := time.Duration(1 + (uint64(n)*uint64(time.Second)-1)/p.bytesPerSecond)
	next := start.Add(cost)
	if delay := next.Sub(now); delay > 0 {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return false
		case <-p.changed:
			return false
		case <-timer.C:
		}
	}
	p.next = next
	return true
}

// Hide ReadFrom and WriteTo so io.Copy cannot bypass the node budget.
type forwardWriter struct {
	ctx   context.Context
	dst   io.Writer
	limit *forwardLimit
}

func (w forwardWriter) Write(b []byte) (int, error) {
	if err := w.limit.wait(w.ctx, len(b)); err != nil {
		return 0, err
	}
	return w.dst.Write(b)
}

func (l *forwardLimit) copy(ctx context.Context, dst io.Writer, src io.Reader) error {
	holder := buffers.Get().(*[]byte)
	defer buffers.Put(holder)
	_, err := io.CopyBuffer(forwardWriter{ctx, dst, l}, struct{ io.Reader }{src}, *holder)
	return err
}
