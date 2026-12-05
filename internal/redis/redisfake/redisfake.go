// Package redisfake is a Redis server in the test's process, speaking the
// RESP2 commands the host engine's replicas use (internal/redis): PING,
// AUTH, SELECT, PUBLISH, SUBSCRIBE, SET (NX, EX, PX), GET, DEL, INCR,
// PEXPIRE, and the transactions of the engine's store — WATCH, UNWATCH,
// MULTI, EXEC, DISCARD (internal/store). Its tests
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
	vers  map[string]uint64           // a key's writes, for WATCH
	subs  map[string]map[*client]bool // channel → subscribers
	conns map[*client]bool
	sent  int // messages published
	txs   int // transactions run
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
	s := &Server{ln: ln, password: password, keys: map[string]entry{}, vers: map[string]uint64{}, subs: map[string]map[*client]bool{}, conns: map[*client]bool{}}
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
	var watched map[string]uint64 // WATCH's keys and their versions then
	var queued [][]string         // MULTI's commands; nil: no MULTI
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
		if queued != nil && cmd != "EXEC" && cmd != "DISCARD" && cmd != "MULTI" && cmd != "WATCH" {
			queued = append(queued, args)
			c.write("+QUEUED\r\n")
			continue
		}
		switch cmd {
		case "WATCH":
			if queued != nil {
				c.write("-ERR WATCH inside MULTI is not allowed\r\n")
				continue
			}
			if watched == nil {
				watched = map[string]uint64{}
			}
			s.mu.Lock()
			for _, k := range args[1:] {
				s.expire(k)
				watched[k] = s.vers[k]
			}
			s.mu.Unlock()
			c.write("+OK\r\n")
		case "UNWATCH":
			watched = nil
			c.write("+OK\r\n")
		case "MULTI":
			if queued != nil {
				c.write("-ERR MULTI calls can not be nested\r\n")
				continue
			}
			queued = [][]string{}
			c.write("+OK\r\n")
		case "DISCARD":
			if queued == nil {
				c.write("-ERR DISCARD without MULTI\r\n")
				continue
			}
			queued, watched = nil, nil
			c.write("+OK\r\n")
		case "EXEC":
			if queued == nil {
				c.write("-ERR EXEC without MULTI\r\n")
				continue
			}
			c.write(s.exec(watched, queued))
			queued, watched = nil, nil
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
		case "SET", "GET", "DEL", "INCR", "PEXPIRE":
			s.mu.Lock()
			r := s.run(args)
			s.mu.Unlock()
			c.write(r)
		default:
			c.write("-ERR unknown command '" + args[0] + "'\r\n")
		}
	}
}

// run is a data command's reply; s.mu held.
func (s *Server) run(args []string) string {
	switch strings.ToUpper(args[0]) {
	case "SET":
		return s.set(args[1:])
	case "GET":
		if len(args) != 2 {
			return "-ERR wrong number of arguments for 'get' command\r\n"
		}
		s.expire(args[1])
		e, ok := s.keys[args[1]]
		if !ok {
			return "$-1\r\n"
		}
		return bulk(e.val)
	case "DEL":
		n := 0
		for _, k := range args[1:] {
			s.expire(k)
			if _, ok := s.keys[k]; ok {
				delete(s.keys, k)
				s.vers[k]++
				n++
			}
		}
		return ":" + strconv.Itoa(n) + "\r\n"
	case "INCR":
		if len(args) != 2 {
			return "-ERR wrong number of arguments for 'incr' command\r\n"
		}
		s.expire(args[1])
		e := s.keys[args[1]]
		n := int64(0)
		if e.val != "" {
			var err error
			if n, err = strconv.ParseInt(e.val, 10, 64); err != nil {
				return "-ERR value is not an integer or out of range\r\n"
			}
		}
		n++
		e.val = strconv.FormatInt(n, 10)
		s.keys[args[1]] = e
		s.vers[args[1]]++
		return ":" + strconv.FormatInt(n, 10) + "\r\n"
	case "PEXPIRE":
		if len(args) != 3 {
			return "-ERR wrong number of arguments for 'pexpire' command\r\n"
		}
		ms, err := strconv.ParseInt(args[2], 10, 64)
		if err != nil {
			return "-ERR value is not an integer or out of range\r\n"
		}
		s.expire(args[1])
		e, ok := s.keys[args[1]]
		if !ok {
			return ":0\r\n"
		}
		e.expires = time.Now().Add(time.Duration(ms) * time.Millisecond)
		s.keys[args[1]] = e
		s.vers[args[1]]++
		return ":1\r\n"
	}
	return "-ERR unknown command '" + args[0] + "'\r\n"
}

// expire drops key when its expiry passed, as a write; s.mu held.
func (s *Server) expire(key string) {
	if e, ok := s.keys[key]; ok && !e.expires.IsZero() && !time.Now().Before(e.expires) {
		delete(s.keys, key)
		s.vers[key]++
	}
}

// exec runs a transaction's commands unless a watched key was written
// since its WATCH (a nil reply then), as one step.
func (s *Server) exec(watched map[string]uint64, queued [][]string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, v := range watched {
		s.expire(k)
		if s.vers[k] != v {
			return "*-1\r\n"
		}
	}
	s.txs++
	out := "*" + strconv.Itoa(len(queued)) + "\r\n"
	for _, args := range queued {
		out += s.run(args)
	}
	return out
}

// Transactions is how many EXECs ran their commands.
func (s *Server) Transactions() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.txs
}

// set is SET key value [NX] [EX s | PX ms]'s reply; s.mu held.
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
	s.expire(key)
	if _, ok := s.keys[key]; ok && nx {
		return "$-1\r\n"
	}
	s.vers[key]++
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
