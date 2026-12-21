// Package registry keeps the game's shared runtime data in Redis: where each
// user currently is (lobby or game server, and which one) and which game
// servers exist.
//
// Keys:
//
//	user:<userID>                hash  type=lobby|game, server=<server name>,
//	                                   lobby=<name of the lobby server the user logged in to>
//	server:<type>:<name>         hash  type, name, game, ip, port, max_rooms, rooms
//	servers:<type>               set   names of the registered servers of a type
//	room:<roomID>:members        set   player IDs waiting in a lobby room
//	lobby:<name>:inbox           list  notices for the players of one lobby server
//
// The lobby and game servers write through Async, so Redis latency never
// stalls their message loops.
package registry

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"sync"

	"github.com/lemigeo/go-socket/internal/redis"
)

// Server types.
const (
	TypeLobby = "lobby"
	TypeGame  = "game"
)

// ServerInfo describes a registered server.
type ServerInfo struct {
	Type     string
	Name     string
	Game     string // the game the server runs (see gamehost.Game); empty for other types
	IP       string
	Port     int
	MaxRooms int // how many rooms the server can host
	Rooms    int // how many rooms it hosts now (kept up to date by the game server)
}

// Notice kinds. A move notice is the default.
const (
	NoticeMove   = "move"   // the game of the room started: go to the game server
	NoticeUpdate = "update" // somebody entered or left the waiting room
	NoticeClosed = "closed" // the room's creator left: the room is gone
)

// Notice tells a lobby server something about the room one of its players is
// in: the game started, somebody came or went, or the room closed. It travels through the lobby's inbox, because the player may
// be connected to a different lobby server than the one that started the game.
type Notice struct {
	// Kind is NoticeMove (or empty), NoticeUpdate or NoticeClosed.
	Kind     string `json:"kind,omitempty"`
	Player   string `json:"player"`
	RoomID   string `json:"room"`
	RoomName string `json:"name"`
	Players  int    `json:"players"`
	Max      int    `json:"max"`
	// Remaining is the waiting room's time left in ms when the notice was made
	// (0: none).
	Remaining int64 `json:"remaining,omitempty"`
}

// Location is where a user is. Lobby is the lobby server the user logged in
// to; it is kept while the user is in a game, so the user can be sent back.
type Location struct {
	Type, Server, Lobby string
	// Room is the game room the user was moved to (empty in the lobby, or
	// when the location was set without a room).
	Room string
	// Paid is the room the gateway charged the user's plan for. A user who
	// comes back to the same room after a lost connection is not charged again.
	Paid string
}

// Registry is the shared data store.
type Registry interface {
	// SetUserLocation records where a user is. Recording the lobby also
	// records it as the user's own lobby server.
	SetUserLocation(ctx context.Context, userID, serverType, serverName string) error
	// EnterLobby records that a user logged in to a lobby server. A user who
	// is in a game room (a player whose connection was lost and who logs in
	// again) stays in it, and only the lobby server to return to is updated,
	// so the player can still ENTER_GAME_REQ the same room.
	EnterLobby(ctx context.Context, userID, lobbyName string) error
	// SetUserGame records that a user was moved to a game room on a game server.
	SetUserGame(ctx context.Context, userID, serverName, roomID string) error
	// SetUserPaid records that the user's plan was charged for entering room roomID.
	SetUserPaid(ctx context.Context, userID, roomID string) error
	// GetUserLocation returns where a user is; ok is false for an unknown user.
	GetUserLocation(ctx context.Context, userID string) (loc Location, ok bool, err error)
	// ReturnToLobby moves a user back to the lobby server it logged in to. It
	// does nothing for a user that is unknown or has no lobby recorded.
	ReturnToLobby(ctx context.Context, userID string) error
	// RemoveUser forgets a user's location.
	RemoveUser(ctx context.Context, userID string) error

	// GetServer returns a registered server; ok is false if there is none.
	GetServer(ctx context.Context, serverType, name string) (info ServerInfo, ok bool, err error)
	// ListServers returns the registered servers of a type, sorted by name.
	ListServers(ctx context.Context, serverType string) ([]ServerInfo, error)
	// SetServerRooms records how many rooms a server hosts.
	SetServerRooms(ctx context.Context, serverType, name string, rooms int) error

	// AddRoomMember and RemoveRoomMember keep the list of players waiting in
	// a lobby room; RoomMembers returns it, sorted.
	AddRoomMember(ctx context.Context, roomID, playerID string) error
	RemoveRoomMember(ctx context.Context, roomID, playerID string) error
	RoomMembers(ctx context.Context, roomID string) ([]string, error)

	// PushNotice queues a notice for a lobby server; PopNotice takes the
	// oldest one (ok is false when the inbox is empty).
	PushNotice(ctx context.Context, lobbyName string, n Notice) error
	PopNotice(ctx context.Context, lobbyName string) (n Notice, ok bool, err error)

	// RegisterServer announces a server. Registering the same name again
	// replaces the entry.
	RegisterServer(ctx context.Context, info ServerInfo) error
	// DeregisterServer removes a server's entry.
	DeregisterServer(ctx context.Context, serverType, name string) error
	Close() error
}

// ---- Redis ----

type Redis struct{ c *redis.Client }

// NewRedis wraps a client. It takes ownership: Close closes the client.
func NewRedis(c *redis.Client) *Redis { return &Redis{c: c} }

// OpenRedis connects and checks that the server answers.
func OpenRedis(ctx context.Context, cfg redis.Config) (*Redis, error) {
	c := redis.New(cfg)
	if err := c.Ping(ctx); err != nil {
		c.Close()
		return nil, errors.New("registry: cannot reach Redis at " + cfg.Addr + ": " + err.Error())
	}
	return &Redis{c: c}, nil
}

func userKey(id string) string        { return "user:" + id }
func serverKey(t, name string) string { return "server:" + t + ":" + name }
func serverSetKey(t string) string    { return "servers:" + t }
func membersKey(room string) string   { return "room:" + room + ":members" }
func inboxKey(lobby string) string    { return "lobby:" + lobby + ":inbox" }

func (r *Redis) SetUserLocation(ctx context.Context, userID, serverType, serverName string) error {
	args := []string{"HSET", userKey(userID), "type", serverType, "server", serverName}
	if serverType == TypeLobby {
		args = append(args, "lobby", serverName)
	}
	if _, err := r.c.Do(ctx, args...); err != nil {
		return err
	}
	if serverType == TypeLobby {
		return r.forgetRoom(ctx, userID)
	}
	return nil
}

func (r *Redis) EnterLobby(ctx context.Context, userID, lobbyName string) error {
	v, err := r.c.Do(ctx, "HGET", userKey(userID), "type")
	if err != nil {
		return err
	}
	if t, _ := v.(string); t == TypeGame {
		_, err = r.c.Do(ctx, "HSET", userKey(userID), "lobby", lobbyName)
		return err
	}
	return r.SetUserLocation(ctx, userID, TypeLobby, lobbyName)
}

func (r *Redis) SetUserGame(ctx context.Context, userID, serverName, roomID string) error {
	_, err := r.c.Do(ctx, "HSET", userKey(userID), "type", TypeGame, "server", serverName, "room", roomID)
	return err
}

func (r *Redis) SetUserPaid(ctx context.Context, userID, roomID string) error {
	_, err := r.c.Do(ctx, "HSET", userKey(userID), "paid", roomID)
	return err
}

func (r *Redis) GetUserLocation(ctx context.Context, userID string) (Location, bool, error) {
	h, err := r.hash(ctx, userKey(userID))
	if err != nil || len(h) == 0 {
		return Location{}, false, err
	}
	return Location{Type: h["type"], Server: h["server"], Lobby: h["lobby"], Room: h["room"], Paid: h["paid"]}, true, nil
}

func (r *Redis) ReturnToLobby(ctx context.Context, userID string) error {
	v, err := r.c.Do(ctx, "HGET", userKey(userID), "lobby")
	if err != nil {
		return err
	}
	lobby, _ := v.(string)
	if lobby == "" {
		return nil
	}
	if _, err = r.c.Do(ctx, "HSET", userKey(userID), "type", TypeLobby, "server", lobby); err != nil {
		return err
	}
	return r.forgetRoom(ctx, userID)
}

// forgetRoom drops the game room (and its charge) of a user who is in the lobby.
func (r *Redis) forgetRoom(ctx context.Context, userID string) error {
	_, err := r.c.Do(ctx, "HDEL", userKey(userID), "room", "paid")
	return err
}

func (r *Redis) RemoveUser(ctx context.Context, userID string) error {
	_, err := r.c.Do(ctx, "DEL", userKey(userID))
	return err
}

// hash runs HGETALL and returns the fields as a map.
func (r *Redis) hash(ctx context.Context, key string) (map[string]string, error) {
	v, err := r.c.Do(ctx, "HGETALL", key)
	if err != nil {
		return nil, err
	}
	list, _ := v.([]any)
	m := make(map[string]string, len(list)/2)
	for i := 0; i+1 < len(list); i += 2 {
		k, _ := list[i].(string)
		val, _ := list[i+1].(string)
		m[k] = val
	}
	return m, nil
}

func serverFromHash(t string, h map[string]string) (ServerInfo, bool) {
	port, err1 := strconv.Atoi(h["port"])
	if h["name"] == "" || h["ip"] == "" || err1 != nil {
		return ServerInfo{}, false // a partial entry, for example one that was just deregistered
	}
	max, _ := strconv.Atoi(h["max_rooms"])
	rooms, _ := strconv.Atoi(h["rooms"])
	return ServerInfo{Type: t, Name: h["name"], Game: h["game"], IP: h["ip"], Port: port, MaxRooms: max, Rooms: rooms}, true
}

func (r *Redis) GetServer(ctx context.Context, t, name string) (ServerInfo, bool, error) {
	h, err := r.hash(ctx, serverKey(t, name))
	if err != nil {
		return ServerInfo{}, false, err
	}
	info, ok := serverFromHash(t, h)
	return info, ok, nil
}

func (r *Redis) ListServers(ctx context.Context, t string) ([]ServerInfo, error) {
	v, err := r.c.Do(ctx, "SMEMBERS", serverSetKey(t))
	if err != nil {
		return nil, err
	}
	names, _ := v.([]any)
	out := make([]ServerInfo, 0, len(names))
	for _, n := range names {
		name, _ := n.(string)
		info, ok, err := r.GetServer(ctx, t, name)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, info)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (r *Redis) SetServerRooms(ctx context.Context, t, name string, rooms int) error {
	_, err := r.c.Do(ctx, "HSET", serverKey(t, name), "rooms", strconv.Itoa(rooms))
	return err
}

func (r *Redis) AddRoomMember(ctx context.Context, roomID, playerID string) error {
	_, err := r.c.Do(ctx, "SADD", membersKey(roomID), playerID)
	return err
}

func (r *Redis) RemoveRoomMember(ctx context.Context, roomID, playerID string) error {
	_, err := r.c.Do(ctx, "SREM", membersKey(roomID), playerID)
	return err
}

func (r *Redis) RoomMembers(ctx context.Context, roomID string) ([]string, error) {
	v, err := r.c.Do(ctx, "SMEMBERS", membersKey(roomID))
	if err != nil {
		return nil, err
	}
	list, _ := v.([]any)
	out := make([]string, 0, len(list))
	for _, m := range list {
		if s, ok := m.(string); ok {
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out, nil
}

func (r *Redis) PushNotice(ctx context.Context, lobbyName string, n Notice) error {
	b, err := json.Marshal(n)
	if err != nil {
		return err
	}
	_, err = r.c.Do(ctx, "RPUSH", inboxKey(lobbyName), string(b))
	return err
}

func (r *Redis) PopNotice(ctx context.Context, lobbyName string) (Notice, bool, error) {
	v, err := r.c.Do(ctx, "LPOP", inboxKey(lobbyName))
	if err != nil {
		return Notice{}, false, err
	}
	str, ok := v.(string)
	if !ok {
		return Notice{}, false, nil
	}
	var n Notice
	if err := json.Unmarshal([]byte(str), &n); err != nil {
		return Notice{}, false, nil // a corrupt notice is dropped, not retried forever
	}
	return n, true, nil
}

func (r *Redis) RegisterServer(ctx context.Context, i ServerInfo) error {
	if _, err := r.c.Do(ctx, "HSET", serverKey(i.Type, i.Name),
		"type", i.Type, "name", i.Name, "game", i.Game, "ip", i.IP,
		"port", strconv.Itoa(i.Port), "max_rooms", strconv.Itoa(i.MaxRooms),
		"rooms", strconv.Itoa(i.Rooms)); err != nil {
		return err
	}
	_, err := r.c.Do(ctx, "SADD", serverSetKey(i.Type), i.Name)
	return err
}

func (r *Redis) DeregisterServer(ctx context.Context, serverType, name string) error {
	if _, err := r.c.Do(ctx, "SREM", serverSetKey(serverType), name); err != nil {
		return err
	}
	_, err := r.c.Do(ctx, "DEL", serverKey(serverType, name))
	return err
}

func (r *Redis) Close() error { return r.c.Close() }

// ---- Memory ----

// Memory is a Registry that keeps everything in process memory. Tests use it,
// and the servers fall back to it (shared by nobody) when no Redis is configured.
type Memory struct {
	mu      sync.Mutex
	users   map[string]Location
	servers map[string]ServerInfo // key: type + "/" + name
	members map[string]map[string]struct{}
	inbox   map[string][]Notice
}

func NewMemory() *Memory {
	return &Memory{
		users:   map[string]Location{},
		servers: map[string]ServerInfo{},
		members: map[string]map[string]struct{}{},
		inbox:   map[string][]Notice{},
	}
}

func (m *Memory) SetUserLocation(_ context.Context, userID, serverType, serverName string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	loc := m.users[userID]
	loc.Type, loc.Server = serverType, serverName
	if serverType == TypeLobby {
		loc.Lobby = serverName
		loc.Room, loc.Paid = "", ""
	}
	m.users[userID] = loc
	return nil
}

func (m *Memory) EnterLobby(ctx context.Context, userID, lobbyName string) error {
	m.mu.Lock()
	loc, ok := m.users[userID]
	if ok && loc.Type == TypeGame {
		loc.Lobby = lobbyName
		m.users[userID] = loc
		m.mu.Unlock()
		return nil
	}
	m.mu.Unlock()
	return m.SetUserLocation(ctx, userID, TypeLobby, lobbyName)
}

func (m *Memory) SetUserGame(_ context.Context, userID, serverName, roomID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	loc := m.users[userID]
	loc.Type, loc.Server, loc.Room = TypeGame, serverName, roomID
	m.users[userID] = loc
	return nil
}

func (m *Memory) SetUserPaid(_ context.Context, userID, roomID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	loc := m.users[userID]
	loc.Paid = roomID
	m.users[userID] = loc
	return nil
}

func (m *Memory) GetUserLocation(_ context.Context, userID string) (Location, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	l, ok := m.users[userID]
	return l, ok, nil
}

func (m *Memory) ReturnToLobby(_ context.Context, userID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if l, ok := m.users[userID]; ok && l.Lobby != "" {
		l.Type, l.Server = TypeLobby, l.Lobby
		l.Room, l.Paid = "", ""
		m.users[userID] = l
	}
	return nil
}

func (m *Memory) RemoveUser(_ context.Context, userID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.users, userID)
	return nil
}

func (m *Memory) RegisterServer(_ context.Context, i ServerInfo) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.servers[i.Type+"/"+i.Name] = i
	return nil
}

func (m *Memory) DeregisterServer(_ context.Context, serverType, name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.servers, serverType+"/"+name)
	return nil
}

func (m *Memory) GetServer(_ context.Context, serverType, name string) (ServerInfo, bool, error) {
	i, ok := m.Server(serverType, name)
	return i, ok, nil
}

func (m *Memory) ListServers(_ context.Context, serverType string) ([]ServerInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []ServerInfo
	for _, i := range m.servers {
		if i.Type == serverType {
			out = append(out, i)
		}
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Name < out[b].Name })
	return out, nil
}

func (m *Memory) SetServerRooms(_ context.Context, serverType, name string, rooms int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if i, ok := m.servers[serverType+"/"+name]; ok {
		i.Rooms = rooms
		m.servers[serverType+"/"+name] = i
	}
	return nil
}

func (m *Memory) AddRoomMember(_ context.Context, roomID, playerID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.members[roomID] == nil {
		m.members[roomID] = map[string]struct{}{}
	}
	m.members[roomID][playerID] = struct{}{}
	return nil
}

func (m *Memory) RemoveRoomMember(_ context.Context, roomID, playerID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.members[roomID], playerID)
	if len(m.members[roomID]) == 0 {
		delete(m.members, roomID)
	}
	return nil
}

func (m *Memory) RoomMembers(_ context.Context, roomID string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, 0, len(m.members[roomID]))
	for p := range m.members[roomID] {
		out = append(out, p)
	}
	sort.Strings(out)
	return out, nil
}

func (m *Memory) PushNotice(_ context.Context, lobbyName string, n Notice) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.inbox[lobbyName] = append(m.inbox[lobbyName], n)
	return nil
}

func (m *Memory) PopNotice(_ context.Context, lobbyName string) (Notice, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	q := m.inbox[lobbyName]
	if len(q) == 0 {
		return Notice{}, false, nil
	}
	m.inbox[lobbyName] = q[1:]
	return q[0], true, nil
}

func (m *Memory) Close() error { return nil }

// User returns where userID is.
func (m *Memory) User(userID string) (Location, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	l, ok := m.users[userID]
	return l, ok
}

// Server returns a registered server.
func (m *Memory) Server(serverType, name string) (ServerInfo, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	i, ok := m.servers[serverType+"/"+name]
	return i, ok
}

// Members returns the players waiting in a lobby room, sorted.
func (m *Memory) Members(roomID string) []string {
	out, _ := m.RoomMembers(context.Background(), roomID)
	return out
}
