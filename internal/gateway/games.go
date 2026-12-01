package gateway

import (
	"context"
	"net"
	"strconv"
	"time"

	"github.com/lemigeo/go-socket/internal/registry"
)

const (
	lookupTimeout = 3 * time.Second
	// gameConnectTimeout is how long a client waits for the gateway to reach a
	// game server it has not talked to yet.
	gameConnectTimeout = 1500 * time.Millisecond
)

// gameLink is the link to one game server, found through the registry.
type gameLink struct {
	addr   string
	b      *backend
	cancel context.CancelFunc
}

// gameBackend returns the link to the named game server, starting it on first
// use, and waits until it is connected. It returns nil when the server is not
// registered or cannot be reached within ctx.
//
// A server that was restarted with another address gets a new link; the old
// one is stopped, which ends the sessions that were attached to it.
func (s *Server) gameBackend(ctx context.Context, name string) *backend {
	info, ok, err := s.cfg.Registry.GetServer(ctx, registry.TypeGame, name)
	if err != nil || !ok {
		if err != nil {
			s.log.Warn("cannot look up the game server", "server", name, "err", err)
		}
		return nil
	}
	addr := net.JoinHostPort(info.IP, strconv.Itoa(info.Port))

	s.gmu.Lock()
	g := s.games[name]
	if g != nil && g.addr != addr {
		g.cancel() // the server moved
		delete(s.games, name)
		g = nil
	}
	if g == nil {
		runCtx, cancel := context.WithCancel(s.ctx)
		b := &backend{
			name:  "game " + name,
			addr:  addr,
			queue: s.cfg.LinkQueue,
			log:   s.log,
		}
		b.onFrame = s.dispatchGame(b)
		b.onDown = func() { s.closeGameClients(b) }
		g = &gameLink{addr: addr, b: b, cancel: cancel}
		s.games[name] = g
		go b.run(runCtx)
	}
	s.gmu.Unlock()

	waitCtx, cancel := context.WithTimeout(ctx, gameConnectTimeout)
	defer cancel()
	if !g.b.waitUp(waitCtx) {
		return nil
	}
	return g.b
}
