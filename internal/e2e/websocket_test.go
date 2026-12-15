package e2e

import (
	"net"
	"testing"
	"time"

	"github.com/lemigeo/go-socket/internal/gateway"
	"github.com/lemigeo/go-socket/internal/pb"
	"github.com/lemigeo/go-socket/internal/wsconn"
)

// A browser connects with a WebSocket and then does everything a TCP client
// does: key exchange, login, lobby and the move into a game, here together
// with a TCP player in the same room.
func TestWebSocketClientPlaysLikeTCP(t *testing.T) {
	s := startStack(t, gateway.Config{})
	conn, err := wsconn.Dial(s.gwWSAddr, "/ws", "")
	if err != nil {
		t.Fatal(err)
	}
	web := newTestClient(t, conn)
	if w := web.login("2001"); w.PlayerId != "2001" {
		t.Fatalf("welcome: %+v", w)
	}
	tcp := s.connect(t, "2002")

	id := web.createRoom("arena")
	tcp.joinRoom(id)
	web.send(pb.MsgStartGameReq, nil)
	web.expect(pb.MsgMoveToRoomNoti)
	tcp.expect(pb.MsgMoveToRoomNoti)
	web.enterGame()
	tcp.enterGame()
	waitFor(t, "the game server to publish its room", func() bool { return s.gameRooms("game-1") == 1 })
	web.send(pb.MsgLeaveRoomReq, nil)
	web.expect(pb.MsgLeftRes)
}

// Pages from other sites are refused unless they are listed.
func TestWebSocketOrigins(t *testing.T) {
	s := startStack(t, gateway.Config{WSOrigins: []string{"https://game.example.com"}})
	if c, err := wsconn.Dial(s.gwWSAddr, "/ws", "https://evil.example.com"); err == nil {
		c.Close()
		t.Fatal("an unlisted origin connected")
	}
	c, err := wsconn.Dial(s.gwWSAddr, "/ws", "https://game.example.com")
	if err != nil {
		t.Fatalf("a listed origin was refused: %v", err)
	}
	c.Close()
}

// A plain HTTP request to the listener is not a WebSocket and gets an error.
func TestWebSocketListenerRefusesPlainHTTP(t *testing.T) {
	s := startStack(t, gateway.Config{})
	conn, err := net.DialTimeout("tcp", s.gwWSAddr, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.Write([]byte("GET /ws HTTP/1.1\r\nHost: x\r\n\r\n"))
	buf := make([]byte, 12)
	conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := conn.Read(buf); err != nil || string(buf[:12]) != "HTTP/1.1 400" {
		t.Fatalf("response %q, %v", buf, err)
	}
}
