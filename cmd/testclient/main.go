// Command testclient is a small interactive TCP+protobuf client for trying
// the server from a terminal. It logs in automatically (exchanging keys, after
// which everything is encrypted) and sends a heartbeat every 15 seconds.
//
//	rooms                     list rooms
//	create [name] [max]       create a room and join it
//	join <room_id>            join a room
//	start                     start the game of your room (creator only)
//	enter                     enter the game after MOVE_TO_ROOM_NOTI
//	leave                     leave the current room
//	move <dx> <dy>            set movement direction (0 0 to stop)
//	chat <text>               chat in the room
//	me                        your IAM account and service access (IAM login only)
//	token <iam token>         give the gateway a new IAM access token (IAM login only)
//	hb                        send a heartbeat now
//	raw <id> [hex payload]    send any message ID with raw protobuf bytes
//	quit
//
// Incoming packets are printed as "<- MESSAGE_NAME {json}".
package main

import (
	"bufio"
	"encoding/hex"
	"flag"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lemigeo/go-socket/internal/gateway"
	"github.com/lemigeo/go-socket/internal/packet"
	"github.com/lemigeo/go-socket/internal/pb"
	"github.com/lemigeo/go-socket/internal/secure"
	"github.com/lemigeo/go-socket/internal/wsconn"

	"google.golang.org/protobuf/encoding/protojson"
)

func main() {
	var (
		addr   = flag.String("addr", "127.0.0.1:7000", "gateway TCP address")
		player = flag.String("player", "alice", "player ID")
		secret = flag.String("secret", "", "sign a login token with this secret (for gateways without -dev)")
		iamTok = flag.String("iam-token", "", "IAM access token to log in with (for gateways with -iam-url); -org picks the organization")
		org    = flag.String("org", "", "organization ID for the IAM login (only for accounts in several)")
		ws     = flag.Bool("ws", false, "connect over WebSocket (path /ws) the way a browser does; -addr is then the gateway's -ws-listen address")
		quiet  = flag.Bool("quiet", false, "hide periodic state and heartbeat messages")
	)
	flag.Parse()

	var (
		conn net.Conn
		err  error
	)
	if *ws {
		conn, err = wsconn.Dial(*addr, "/ws", "")
	} else {
		conn, err = net.DialTimeout("tcp", *addr, 5*time.Second)
	}
	if err != nil {
		fatal(err)
	}
	defer conn.Close()

	hs, err := secure.NewHandshake()
	if err != nil {
		fatal(err)
	}

	// Once LOGIN_RES arrives both sides switch to encryption. Until then
	// writers wait on ready. The mutex keeps sealing and writing together,
	// because the counter nonce has to match the order of packets on the wire
	// (the heartbeat goroutine and the command loop both send).
	var (
		mu     sync.Mutex
		sealer *secure.Cipher
		ready  = make(chan struct{})
	)
	sendRaw := func(id uint16, payload []byte) error {
		<-ready
		mu.Lock()
		defer mu.Unlock()
		return packet.WriteSealed(conn, sealer, id, payload)
	}
	send := func(id uint16, m pb.Message) error {
		var payload []byte
		if m != nil {
			var err error
			if payload, err = pb.Marshal(m); err != nil {
				return err
			}
		}
		return sendRaw(id, payload)
	}

	token := *player
	if *secret != "" {
		token = gateway.HMACAuth{Secret: []byte(*secret)}.Issue(*player, time.Hour)
	}
	// The login is the only packet sent in plaintext; it carries our
	// ephemeral public key.
	if *iamTok != "" {
		token = *iamTok
	}
	login := &pb.LoginReq{Token: token, ClientPub: hs.PublicKey(), OrgId: *org}
	loginBytes, err := pb.Marshal(login)
	if err != nil {
		fatal(err)
	}
	if err := packet.Write(conn, pb.MsgLoginReq, loginBytes); err != nil {
		fatal(err)
	}
	fmt.Fprintf(os.Stderr, "connected to %s as %s\ncommands: rooms | create [name] [max] | join <id> | start | enter | leave | move <dx> <dy> | chat <text> | me | token <iam token> | sstart | place <x> <y> | act <x> <y> <skill 1-3> [tx ty] | sleave | hb | raw <id> [hex] | quit\n(sanctum: sstart starts the game, place chooses the start cell, act moves to x y and uses skill 1 strike, 2 diagonal, 3 smite at tx ty, sleave goes back to the lobby)\n", *addr, *player)

	go func() {
		br := bufio.NewReader(conn)
		var recv *secure.Cipher // nil until the key exchange is done
		for {
			var (
				id      uint16
				payload []byte
				err     error
			)
			if recv == nil {
				id, payload, err = packet.Read(br, 1<<20)
			} else {
				id, payload, err = packet.ReadSealed(br, recv, 1<<20)
			}
			if err != nil {
				fmt.Fprintf(os.Stderr, "connection closed: %v\n", err)
				os.Exit(0)
			}
			if recv == nil && id == pb.MsgLoginRes {
				var res pb.LoginRes
				if err := pb.Unmarshal(payload, &res); err != nil {
					fatal(err)
				}
				s, r, err := hs.Finish(res.ServerPub)
				if err != nil {
					fatal(err)
				}
				mu.Lock()
				sealer = s
				mu.Unlock()
				recv = r
				close(ready)
				fmt.Fprintln(os.Stderr, "logged in; messages are now encrypted (X25519 + AES-128-GCM)")
				continue
			}
			if *quiet && (id == pb.MsgStateNoti || id == pb.MsgHeartbeatRes) {
				continue
			}
			fmt.Printf("<- %s %s\n", pb.MsgName(id), describe(id, payload))
		}
	}()

	go func() {
		for range time.Tick(15 * time.Second) {
			if send(pb.MsgHeartbeatReq, &pb.HeartbeatReq{ClientTimeMs: time.Now().UnixMilli()}) != nil {
				return
			}
		}
	}()

	sc := bufio.NewScanner(os.Stdin)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		if line == "quit" {
			return
		}
		id, msg, raw, err := parseCommand(line)
		if err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			continue
		}
		if raw != nil {
			err = sendRaw(id, raw)
		} else {
			err = send(id, msg)
		}
		if err != nil {
			fatal(err)
		}
	}
}

// describe renders a payload as JSON when the message ID is known.
func describe(id uint16, payload []byte) string {
	m, known := pb.NewMessage(id)
	if !known {
		return fmt.Sprintf("(unknown id, %d bytes: %x)", len(payload), payload)
	}
	if m == nil {
		return "" // message without a body
	}
	if err := pb.Unmarshal(payload, m); err != nil {
		return fmt.Sprintf("(undecodable: %v)", err)
	}
	return protojson.MarshalOptions{}.Format(m)
}

// parseCommand returns the message ID and either a typed message or, for the
// raw command, the exact bytes to send.
func parseCommand(line string) (id uint16, msg pb.Message, raw []byte, err error) {
	cmd, rest, _ := strings.Cut(line, " ")
	rest = strings.TrimSpace(rest)
	switch cmd {
	case "rooms":
		return pb.MsgListRoomsReq, nil, nil, nil
	case "create":
		req := &pb.CreateRoomReq{Name: rest}
		// A trailing number is the capacity.
		if i := strings.LastIndex(rest, " "); i >= 0 {
			if n, e := strconv.Atoi(rest[i+1:]); e == nil {
				req.Name, req.MaxPlayers = strings.TrimSpace(rest[:i]), int32(n)
			}
		} else if n, e := strconv.Atoi(rest); e == nil {
			req.Name, req.MaxPlayers = "", int32(n)
		}
		return pb.MsgCreateRoomReq, req, nil, nil
	case "join":
		if rest == "" {
			return 0, nil, nil, fmt.Errorf("usage: join <room_id>")
		}
		return pb.MsgJoinRoomReq, &pb.JoinRoomReq{RoomId: rest}, nil, nil
	case "start":
		return pb.MsgStartGameReq, nil, nil, nil
	case "enter":
		return pb.MsgEnterGameReq, nil, nil, nil
	case "leave":
		return pb.MsgLeaveRoomReq, nil, nil, nil
	case "move":
		var dx, dy float32
		if _, e := fmt.Sscanf(rest, "%g %g", &dx, &dy); e != nil {
			return 0, nil, nil, fmt.Errorf("usage: move <dx> <dy>")
		}
		return pb.MsgMoveReq, &pb.MoveReq{Dx: dx, Dy: dy}, nil, nil
	case "chat":
		return pb.MsgChatReq, &pb.ChatReq{Text: rest}, nil, nil
	case "sstart":
		return pb.MsgSanctumStartReq, nil, nil, nil
	case "sleave":
		return pb.MsgSanctumLeaveReq, nil, nil, nil
	case "place":
		var x, y int32
		if _, e := fmt.Sscanf(rest, "%d %d", &x, &y); e != nil {
			return 0, nil, nil, fmt.Errorf("usage: place <x> <y>")
		}
		return pb.MsgSanctumPlaceReq, &pb.Cell{X: x, Y: y}, nil, nil
	case "act":
		var x, y, skill, tx, ty int32 = 0, 0, 0, -1, -1
		if n, _ := fmt.Sscanf(rest, "%d %d %d %d %d", &x, &y, &skill, &tx, &ty); n < 3 {
			return 0, nil, nil, fmt.Errorf("usage: act <x> <y> <skill 1-3> [tx ty]")
		}
		return pb.MsgSanctumActReq, &pb.SanctumActReq{
			Move: &pb.Cell{X: x, Y: y}, Skill: pb.SanctumSkill(skill), Target: &pb.Cell{X: tx, Y: ty},
		}, nil, nil
	case "me":
		return pb.MsgUserInfoReq, nil, nil, nil
	case "token":
		if rest == "" {
			return 0, nil, nil, fmt.Errorf("usage: token <iam access token>")
		}
		return pb.MsgTokenUpdateReq, &pb.TokenUpdateReq{Token: rest}, nil, nil
	case "hb":
		return pb.MsgHeartbeatReq, &pb.HeartbeatReq{ClientTimeMs: time.Now().UnixMilli()}, nil, nil
	case "raw":
		idStr, hexStr, _ := strings.Cut(rest, " ")
		n, e := strconv.ParseUint(idStr, 10, 16)
		if e != nil {
			return 0, nil, nil, fmt.Errorf("usage: raw <id> [hex payload]")
		}
		b, e := hex.DecodeString(strings.ReplaceAll(hexStr, " ", ""))
		if e != nil {
			return 0, nil, nil, fmt.Errorf("payload must be hex: %v", e)
		}
		return uint16(n), nil, append([]byte{}, b...), nil
	}
	return 0, nil, nil, fmt.Errorf("unknown command %q", cmd)
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "error:", err)
	os.Exit(1)
}
