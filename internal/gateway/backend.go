package gateway

import (
	"context"
	"log/slog"
	"net"
	"sync"
	"time"

	"github.com/lemigeo/go-socket/internal/link"
)

const (
	minBackoff = 200 * time.Millisecond
	maxBackoff = 5 * time.Second
)

// backend keeps one framed TCP link to a backend server (the lobby server or
// a game server) alive, reconnecting with exponential backoff. All client
// sessions share this single link.
type backend struct {
	name    string // "lobby" or "game <server name>", for logs and error messages
	addr    string
	queue   int
	log     *slog.Logger
	onFrame func(link.Frame)
	onDown  func() // called after the link is lost

	mu sync.RWMutex
	lk *link.Link
}

// waitUp waits until the link is established or ctx ends, and reports whether
// it is up.
func (b *backend) waitUp(ctx context.Context) bool {
	for !b.up() {
		if !sleep(ctx, 10*time.Millisecond) {
			return b.up()
		}
	}
	return true
}

func (b *backend) up() bool {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.lk != nil
}

// send queues a frame for the backend; false means it was not delivered.
func (b *backend) send(f link.Frame) bool {
	b.mu.RLock()
	lk := b.lk
	b.mu.RUnlock()
	return lk != nil && lk.Send(f)
}

func (b *backend) run(ctx context.Context) {
	backoff := minBackoff
	dialer := net.Dialer{Timeout: 3 * time.Second, KeepAlive: 15 * time.Second}
	for ctx.Err() == nil {
		conn, err := dialer.DialContext(ctx, "tcp", b.addr)
		if err != nil {
			b.log.Warn("backend unreachable", "backend", b.name, "addr", b.addr, "err", err, "retry_in", backoff)
			if !sleep(ctx, backoff) {
				return
			}
			if backoff *= 2; backoff > maxBackoff {
				backoff = maxBackoff
			}
			continue
		}
		backoff = minBackoff

		lk := link.New(conn, b.queue)
		b.mu.Lock()
		b.lk = lk
		b.mu.Unlock()
		b.log.Info("connected to backend", "backend", b.name, "addr", b.addr)

		// Closing the link on shutdown unblocks Run.
		stop := context.AfterFunc(ctx, lk.Close)
		err = lk.Run(b.onFrame)
		stop()

		// Stop accepting new clients before tearing down the old ones.
		b.mu.Lock()
		b.lk = nil
		b.mu.Unlock()
		if ctx.Err() == nil {
			b.log.Warn("lost backend link", "backend", b.name, "err", err)
		}
		b.onDown()
	}
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}
