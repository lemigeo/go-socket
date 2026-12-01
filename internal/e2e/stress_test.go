package e2e

import (
	"fmt"
	"testing"
	"time"

	"github.com/lemigeo/go-socket/internal/gateway"
	"github.com/lemigeo/go-socket/internal/pb"
)

// Many clients log in at the same moment. The switch to encryption happens at
// an exact point in each connection's packet order (LOGIN_RES in plaintext,
// WELCOME_RES from the lobby server encrypted), and this is what would break
// first if the two paths could race.
func TestManyClientsLoginConcurrently(t *testing.T) {
	const clients, requests = 100, 20
	s := startStack(t, gateway.Config{RateLimit: 1000, RateBurst: 1000})

	cs := make([]*testClient, clients)
	for i := range cs {
		cs[i] = s.dial(t)
	}
	// Send every login before reading any answer, so the server handles them in parallel.
	for i, c := range cs {
		c.write(c.beginLogin(fmt.Sprintf("player-%d", i)))
	}
	for i, c := range cs {
		c.expect(pb.MsgLoginRes)
		if w := recv[pb.WelcomeRes](c, pb.MsgWelcomeRes); w.PlayerId != fmt.Sprintf("player-%d", i) {
			t.Fatalf("client %d got welcome for %q", i, w.PlayerId)
		}
	}

	// Then keep all of them busy: gateway-handled and lobby-server-handled
	// requests interleaved, in both directions at once.
	for r := 0; r < requests; r++ {
		for _, c := range cs {
			c.send(pb.MsgHeartbeatReq, &pb.HeartbeatReq{ClientTimeMs: int64(r)})
			c.send(pb.MsgListRoomsReq, nil)
		}
	}
	// Gateway-handled and lobby-server-handled replies take different paths,
	// so only the order within each kind is guaranteed, not across kinds.
	for i, c := range cs {
		heartbeats, lists := 0, 0
		for heartbeats+lists < 2*requests {
			select {
			case m, ok := <-c.msgs:
				if !ok {
					t.Fatalf("client %d: connection closed: %v", i, <-c.err)
				}
				switch m.id {
				case pb.MsgHeartbeatRes:
					var res pb.HeartbeatRes
					if err := pb.Unmarshal(m.payload, &res); err != nil {
						t.Fatalf("client %d: %v", i, err)
					}
					if res.ClientTimeMs != int64(heartbeats) {
						t.Fatalf("client %d: heartbeat %d echoed %d", i, heartbeats, res.ClientTimeMs)
					}
					heartbeats++
				case pb.MsgListRoomsRes:
					lists++
				default:
					t.Fatalf("client %d: unexpected %s", i, pb.MsgName(m.id))
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("client %d: got %d heartbeats, %d room lists; want %d each", i, heartbeats, lists, requests)
			}
		}
	}
}
