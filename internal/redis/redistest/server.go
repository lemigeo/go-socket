// Package redistest is a tiny in-process Redis for tests. It speaks RESP2 and
// implements only the commands the lobby and game server use, over real TCP,
// so the client's wire encoding is exercised too.
package redistest

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// Server is the fake. Create it with Start.
type Server struct {
	ln net.Listener

	mu       sync.Mutex
	password string // when set, clients must AUTH first
	hashes   map[string]map[string]string
	sets     map[string]map[string]struct{}
	lists    map[string][]string
	conns    map[net.Conn]struct{}
}

func Start() (*Server, error) { return StartOn("127.0.0.1:0") }

// StartOn listens on addr, for tests that restart a server on its old port.
func StartOn(addr string) (*Server, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	s := &Server{ln: ln, hashes: map[string]map[string]string{}, sets: map[string]map[string]struct{}{}, lists: map[string][]string{}, conns: map[net.Conn]struct{}{}}
	go s.accept()
	return s, nil
}

// SetPassword makes the server require AUTH with password.
func (s *Server) SetPassword(p string) {
	s.mu.Lock()
	s.password = p
	s.mu.Unlock()
}

func (s *Server) pass() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.password
}

func (s *Server) Addr() string { return s.ln.Addr().String() }

// Close stops listening and drops every open connection.
func (s *Server) Close() {
	s.ln.Close()
	s.mu.Lock()
	for c := range s.conns {
		c.Close()
	}
	s.mu.Unlock()
}

// Hash returns a copy of the hash at key (nil if it does not exist).
func (s *Server) Hash(key string) map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	h, ok := s.hashes[key]
	if !ok {
		return nil
	}
	out := make(map[string]string, len(h))
	for k, v := range h {
		out[k] = v
	}
	return out
}

// Set returns the sorted members of the set at key.
func (s *Server) Set(key string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for m := range s.sets[key] {
		out = append(out, m)
	}
	sort.Strings(out)
	return out
}

// List returns a copy of the list at key.
func (s *Server) List(key string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.lists[key]...)
}

func (s *Server) accept() {
	for {
		c, err := s.ln.Accept()
		if err != nil {
			return
		}
		go s.serve(c)
	}
}

func (s *Server) serve(c net.Conn) {
	s.mu.Lock()
	s.conns[c] = struct{}{}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.conns, c)
		s.mu.Unlock()
		c.Close()
	}()
	br := bufio.NewReader(c)
	authed := s.pass() == ""
	for {
		args, err := readCommand(br)
		if err != nil {
			return
		}
		cmd := strings.ToUpper(args[0])
		var reply string
		switch {
		case cmd == "AUTH":
			if len(args) == 2 && args[1] == s.pass() {
				authed, reply = true, "+OK\r\n"
			} else {
				reply = "-WRONGPASS invalid password\r\n"
			}
		case !authed:
			reply = "-NOAUTH Authentication required.\r\n"
		default:
			reply = s.exec(cmd, args[1:])
		}
		if _, err := io.WriteString(c, reply); err != nil {
			return
		}
	}
}

func (s *Server) exec(cmd string, a []string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch cmd {
	case "PING":
		return "+PONG\r\n"
	case "SELECT":
		return "+OK\r\n"
	case "HSET":
		if len(a) < 3 || len(a)%2 != 1 {
			return "-ERR wrong number of arguments for 'hset' command\r\n"
		}
		h := s.hashes[a[0]]
		if h == nil {
			h = map[string]string{}
			s.hashes[a[0]] = h
		}
		added := 0
		for i := 1; i < len(a); i += 2 {
			if _, ok := h[a[i]]; !ok {
				added++
			}
			h[a[i]] = a[i+1]
		}
		return ":" + strconv.Itoa(added) + "\r\n"
	case "DEL":
		n := 0
		for _, k := range a {
			if _, ok := s.hashes[k]; ok {
				delete(s.hashes, k)
				n++
			}
			if _, ok := s.sets[k]; ok {
				delete(s.sets, k)
				n++
			}
			if _, ok := s.lists[k]; ok {
				delete(s.lists, k)
				n++
			}
		}
		return ":" + strconv.Itoa(n) + "\r\n"
	case "SADD":
		if len(a) < 2 {
			return "-ERR wrong number of arguments for 'sadd' command\r\n"
		}
		set := s.sets[a[0]]
		if set == nil {
			set = map[string]struct{}{}
			s.sets[a[0]] = set
		}
		added := 0
		for _, m := range a[1:] {
			if _, ok := set[m]; !ok {
				set[m] = struct{}{}
				added++
			}
		}
		return ":" + strconv.Itoa(added) + "\r\n"
	case "SREM":
		if len(a) < 2 {
			return "-ERR wrong number of arguments for 'srem' command\r\n"
		}
		n := 0
		for _, m := range a[1:] {
			if _, ok := s.sets[a[0]][m]; ok {
				delete(s.sets[a[0]], m)
				n++
			}
		}
		if len(s.sets[a[0]]) == 0 {
			delete(s.sets, a[0]) // like Redis, an empty set does not exist
		}
		return ":" + strconv.Itoa(n) + "\r\n"
	case "HDEL":
		if len(a) < 2 {
			return "-ERR wrong number of arguments for 'hdel' command\r\n"
		}
		n := 0
		if h := s.hashes[a[0]]; h != nil {
			for _, f := range a[1:] {
				if _, ok := h[f]; ok {
					delete(h, f)
					n++
				}
			}
			if len(h) == 0 {
				delete(s.hashes, a[0])
			}
		}
		return ":" + strconv.Itoa(n) + "\r\n"
	case "HGET":
		if len(a) != 2 {
			return "-ERR wrong number of arguments for 'hget' command\r\n"
		}
		if v, ok := s.hashes[a[0]][a[1]]; ok {
			return bulk(v)
		}
		return "$-1\r\n"
	case "HGETALL":
		if len(a) != 1 {
			return "-ERR wrong number of arguments for 'hgetall' command\r\n"
		}
		h := s.hashes[a[0]]
		keys := make([]string, 0, len(h))
		for k := range h {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		out := "*" + strconv.Itoa(2*len(keys)) + "\r\n"
		for _, k := range keys {
			out += bulk(k) + bulk(h[k])
		}
		return out
	case "SMEMBERS":
		if len(a) != 1 {
			return "-ERR wrong number of arguments for 'smembers' command\r\n"
		}
		members := make([]string, 0, len(s.sets[a[0]]))
		for m := range s.sets[a[0]] {
			members = append(members, m)
		}
		sort.Strings(members)
		out := "*" + strconv.Itoa(len(members)) + "\r\n"
		for _, m := range members {
			out += bulk(m)
		}
		return out
	case "RPUSH":
		if len(a) < 2 {
			return "-ERR wrong number of arguments for 'rpush' command\r\n"
		}
		s.lists[a[0]] = append(s.lists[a[0]], a[1:]...)
		return ":" + strconv.Itoa(len(s.lists[a[0]])) + "\r\n"
	case "LPOP":
		if len(a) != 1 {
			return "-ERR wrong number of arguments for 'lpop' command\r\n"
		}
		l := s.lists[a[0]]
		if len(l) == 0 {
			return "$-1\r\n"
		}
		if len(l) == 1 {
			delete(s.lists, a[0])
		} else {
			s.lists[a[0]] = l[1:]
		}
		return bulk(l[0])
	}
	return "-ERR unknown command '" + strings.ToLower(cmd) + "'\r\n"
}

func bulk(v string) string { return "$" + strconv.Itoa(len(v)) + "\r\n" + v + "\r\n" }

func readCommand(br *bufio.Reader) ([]string, error) {
	line, err := br.ReadString('\n')
	if err != nil {
		return nil, err
	}
	if len(line) < 3 || line[0] != '*' {
		return nil, fmt.Errorf("bad command header %q", line)
	}
	n, err := strconv.Atoi(strings.TrimSpace(line[1:]))
	if err != nil || n <= 0 {
		return nil, fmt.Errorf("bad argument count %q", line)
	}
	args := make([]string, n)
	for i := range args {
		hdr, err := br.ReadString('\n')
		if err != nil {
			return nil, err
		}
		if len(hdr) < 3 || hdr[0] != '$' {
			return nil, fmt.Errorf("bad bulk header %q", hdr)
		}
		l, err := strconv.Atoi(strings.TrimSpace(hdr[1:]))
		if err != nil || l < 0 {
			return nil, fmt.Errorf("bad bulk length %q", hdr)
		}
		buf := make([]byte, l+2)
		if _, err := io.ReadFull(br, buf); err != nil {
			return nil, err
		}
		args[i] = string(buf[:l])
	}
	return args, nil
}
