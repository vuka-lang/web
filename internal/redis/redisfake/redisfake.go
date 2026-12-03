// Package redisfake is a Redis server in the test's process, speaking the
// RESP2 commands the host engine's replicas use (internal/redis): PING,
// AUTH, SELECT, PUBLISH, SUBSCRIBE, SET (NX, EX, PX), GET, DEL. Its tests
// run several engines — goroutines or real processes — against one.
package redisfake

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Server is a fake Redis listening on a loopback port.
type Server struct {
	ln       net.Listener
	password string

	mu    sync.Mutex
	keys  map[string]entry
	subs  map[string]map[*client]bool // channel → subscribers
	conns map[*client]bool
	sent  int // messages published
}

type entry struct {
	val     string
	expires time.Time // zero: never
}

type client struct {
	nc net.Conn
	mu sync.Mutex // writes
}

// Start serves on 127.0.0.1; a non-empty password is required by AUTH.
func Start(password string) (*Server, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	s := &Server{ln: ln, password: password, keys: map[string]entry{}, subs: map[string]map[*client]bool{}, conns: map[*client]bool{}}
	go s.accept()
	return s, nil
}

// URL is the server's redis:// URL.
func (s *Server) URL() string {
	if s.password != "" {
		return "redis://:" + s.password + "@" + s.ln.Addr().String()
	}
	return "redis://" + s.ln.Addr().String()
}

// Close stops the server and drops its connections.
func (s *Server) Close() {
	s.ln.Close()
	s.mu.Lock()
	defer s.mu.Unlock()
	for c := range s.conns {
		c.nc.Close()
	}
}

// Keys is the keys set and not expired, sorted by nothing.
func (s *Server) Keys() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for k, e := range s.keys {
		if e.expires.IsZero() || time.Now().Before(e.expires) {
			out = append(out, k)
		}
	}
	return out
}

// Published is how many messages were published.
func (s *Server) Published() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sent
}

func (s *Server) accept() {
	for {
		nc, err := s.ln.Accept()
		if err != nil {
			return
		}
		c := &client{nc: nc}
		s.mu.Lock()
		s.conns[c] = true
		s.mu.Unlock()
		go s.serve(c)
	}
}

func (s *Server) serve(c *client) {
	defer func() {
		c.nc.Close()
		s.mu.Lock()
		delete(s.conns, c)
		for _, m := range s.subs {
			delete(m, c)
		}
		s.mu.Unlock()
	}()
	rd := bufio.NewReader(c.nc)
	authed := s.password == ""
	for {
		args, err := readCommand(rd)
		if err != nil {
			return
		}
		if len(args) == 0 {
			continue
		}
		cmd := strings.ToUpper(args[0])
		if !authed && cmd != "AUTH" {
			c.write("-NOAUTH Authentication required.\r\n")
			continue
		}
		switch cmd {
		case "PING":
			c.write("+PONG\r\n")
		case "AUTH":
			if pw := args[len(args)-1]; len(args) >= 2 && pw == s.password {
				authed = true
				c.write("+OK\r\n")
			} else {
				c.write("-WRONGPASS invalid username-password pair\r\n")
			}
		case "SELECT":
			c.write("+OK\r\n")
		case "QUIT":
			c.write("+OK\r\n")
			return
		case "PUBLISH":
			if len(args) != 3 {
				c.write("-ERR wrong number of arguments for 'publish' command\r\n")
				continue
			}
			s.mu.Lock()
			s.sent++
			to := make([]*client, 0, len(s.subs[args[1]]))
			for sc := range s.subs[args[1]] {
				to = append(to, sc)
			}
			s.mu.Unlock()
			msg := "*3\r\n" + bulk("message") + bulk(args[1]) + bulk(args[2])
			for _, sc := range to {
				sc.write(msg)
			}
			c.write(":" + strconv.Itoa(len(to)) + "\r\n")
		case "SUBSCRIBE":
			for i, ch := range args[1:] {
				s.mu.Lock()
				if s.subs[ch] == nil {
					s.subs[ch] = map[*client]bool{}
				}
				s.subs[ch][c] = true
				s.mu.Unlock()
				c.write("*3\r\n" + bulk("subscribe") + bulk(ch) + ":" + strconv.Itoa(i+1) + "\r\n")
			}
		case "SET":
			c.write(s.set(args[1:]))
		case "GET":
			s.mu.Lock()
			e, ok := s.keys[args[1]]
			if ok && !e.expires.IsZero() && !time.Now().Before(e.expires) {
				delete(s.keys, args[1])
				ok = false
			}
			s.mu.Unlock()
			if !ok {
				c.write("$-1\r\n")
			} else {
				c.write(bulk(e.val))
			}
		case "DEL":
			n := 0
			s.mu.Lock()
			for _, k := range args[1:] {
				if _, ok := s.keys[k]; ok {
					delete(s.keys, k)
					n++
				}
			}
			s.mu.Unlock()
			c.write(":" + strconv.Itoa(n) + "\r\n")
		default:
			c.write("-ERR unknown command '" + args[0] + "'\r\n")
		}
	}
}

// set is SET key value [NX] [EX s | PX ms]'s reply.
func (s *Server) set(args []string) string {
	if len(args) < 2 {
		return "-ERR wrong number of arguments for 'set' command\r\n"
	}
	key, val := args[0], args[1]
	var nx bool
	var ttl time.Duration
	for i := 2; i < len(args); i++ {
		switch strings.ToUpper(args[i]) {
		case "NX":
			nx = true
		case "EX", "PX":
			if i+1 >= len(args) {
				return "-ERR syntax error\r\n"
			}
			n, err := strconv.ParseInt(args[i+1], 10, 64)
			if err != nil || n <= 0 {
				return "-ERR invalid expire time in 'set' command\r\n"
			}
			unit := time.Second
			if strings.EqualFold(args[i], "PX") {
				unit = time.Millisecond
			}
			ttl = time.Duration(n) * unit
			i++
		default:
			return "-ERR syntax error\r\n"
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if e, ok := s.keys[key]; ok && nx && (e.expires.IsZero() || time.Now().Before(e.expires)) {
		return "$-1\r\n"
	}
	e := entry{val: val}
	if ttl > 0 {
		e.expires = time.Now().Add(ttl)
	}
	s.keys[key] = e
	return "+OK\r\n"
}

func (c *client) write(s string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	io.WriteString(c.nc, s)
}

func bulk(s string) string { return "$" + strconv.Itoa(len(s)) + "\r\n" + s + "\r\n" }

// readCommand is one command: an array of bulk strings, or an inline line.
func readCommand(rd *bufio.Reader) ([]string, error) {
	line, err := rd.ReadString('\n')
	if err != nil {
		return nil, err
	}
	line = strings.TrimRight(line, "\r\n")
	if !strings.HasPrefix(line, "*") {
		return strings.Fields(line), nil
	}
	n, err := strconv.Atoi(line[1:])
	if err != nil {
		return nil, fmt.Errorf("bad array %q", line)
	}
	out := make([]string, 0, n)
	for range n {
		h, err := rd.ReadString('\n')
		if err != nil {
			return nil, err
		}
		h = strings.TrimRight(h, "\r\n")
		if !strings.HasPrefix(h, "$") {
			return nil, fmt.Errorf("bad bulk %q", h)
		}
		l, err := strconv.Atoi(h[1:])
		if err != nil {
			return nil, err
		}
		b := make([]byte, l+2)
		if _, err := io.ReadFull(rd, b); err != nil {
			return nil, err
		}
		out = append(out, string(b[:l]))
	}
	return out, nil
}
