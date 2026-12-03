// Package redis is the little of Redis the host engine's replicas need
// (vuka-lang/web#186): commands over one connection (PUBLISH, SET … NX EX),
// and a channel's messages over a subscribed one — RESP2, the standard
// library alone, so the engine binary links no client library. A URL names
// the server as every Redis client takes it:
//
//	redis://[user:password@]host[:port][/db]   (rediss:// over TLS)
package redis

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Options are a server's address and how to sign in to it.
type Options struct {
	Addr     string // host:port
	Username string
	Password string
	DB       int
	TLS      *tls.Config // nil: plain TCP
}

// ParseURL reads a redis:// or rediss:// URL.
func ParseURL(raw string) (Options, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return Options{}, fmt.Errorf("%q isn't a URL: %w", raw, err)
	}
	var o Options
	switch u.Scheme {
	case "redis":
	case "rediss":
		o.TLS = &tls.Config{ServerName: u.Hostname(), MinVersion: tls.VersionTLS12}
	default:
		return Options{}, fmt.Errorf("%s: the scheme is %q, not redis or rediss", Redact(raw), u.Scheme)
	}
	if u.Host == "" {
		return Options{}, fmt.Errorf("%s: no host", Redact(raw))
	}
	o.Addr = u.Host
	if u.Port() == "" {
		o.Addr = net.JoinHostPort(u.Hostname(), "6379")
	}
	if u.User != nil {
		o.Username = u.User.Username()
		o.Password, _ = u.User.Password()
		if _, set := u.User.Password(); !set {
			// redis://:secret@host has the password where a user goes in
			// some writers' hands: redis://secret@host
			o.Password, o.Username = o.Username, ""
		}
	}
	if db := strings.Trim(u.Path, "/"); db != "" {
		n, err := strconv.Atoi(db)
		if err != nil || n < 0 {
			return Options{}, fmt.Errorf("%s: the database %q isn't a number", Redact(raw), db)
		}
		o.DB = n
	}
	return o, nil
}

// Redact is a URL without its password, for errors and logs.
func Redact(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.User == nil {
		return raw
	}
	return u.Redacted()
}

// Error is the server's error reply.
type Error string

func (e Error) Error() string { return "redis: " + string(e) }

// timeout bounds a command without a deadline of its own, and a dial.
const timeout = 5 * time.Second

type conn struct {
	nc net.Conn
	rd *bufio.Reader
}

func dial(ctx context.Context, o Options) (*conn, error) {
	d := net.Dialer{Timeout: timeout, KeepAlive: 15 * time.Second}
	var nc net.Conn
	var err error
	if o.TLS != nil {
		td := tls.Dialer{NetDialer: &d, Config: o.TLS}
		nc, err = td.DialContext(ctx, "tcp", o.Addr)
	} else {
		nc, err = d.DialContext(ctx, "tcp", o.Addr)
	}
	if err != nil {
		return nil, err
	}
	c := &conn{nc: nc, rd: bufio.NewReader(nc)}
	var hello [][]string
	if o.Password != "" {
		if o.Username != "" {
			hello = append(hello, []string{"AUTH", o.Username, o.Password})
		} else {
			hello = append(hello, []string{"AUTH", o.Password})
		}
	}
	if o.DB != 0 {
		hello = append(hello, []string{"SELECT", strconv.Itoa(o.DB)})
	}
	for _, args := range hello {
		r, err := c.do(ctx, args)
		if e, ok := r.(Error); ok {
			err = e
		}
		if err != nil {
			nc.Close()
			return nil, err
		}
	}
	return c, nil
}

// do sends one command and reads its reply, within ctx's deadline or the
// default timeout.
func (c *conn) do(ctx context.Context, args []string) (any, error) {
	dl, ok := ctx.Deadline()
	if !ok {
		dl = time.Now().Add(timeout)
	}
	c.nc.SetDeadline(dl)
	defer c.nc.SetDeadline(time.Time{})
	if err := c.write(args); err != nil {
		return nil, err
	}
	return c.read()
}

func (c *conn) write(args []string) error {
	var b strings.Builder
	fmt.Fprintf(&b, "*%d\r\n", len(args))
	for _, a := range args {
		fmt.Fprintf(&b, "$%d\r\n%s\r\n", len(a), a)
	}
	_, err := io.WriteString(c.nc, b.String())
	return err
}

// read is one reply: a string (simple), an Error, an int64, []byte or
// nil (bulk), []any (array).
func (c *conn) read() (any, error) {
	line, err := c.rd.ReadString('\n')
	if err != nil {
		return nil, err
	}
	if len(line) < 3 || !strings.HasSuffix(line, "\r\n") {
		return nil, fmt.Errorf("redis: a reply line %q", line)
	}
	kind, rest := line[0], line[1:len(line)-2]
	switch kind {
	case '+':
		return rest, nil
	case '-':
		return Error(rest), nil
	case ':':
		return strconv.ParseInt(rest, 10, 64)
	case '$':
		n, err := strconv.Atoi(rest)
		if err != nil {
			return nil, err
		}
		if n < 0 {
			return nil, nil
		}
		b := make([]byte, n+2)
		if _, err := io.ReadFull(c.rd, b); err != nil {
			return nil, err
		}
		return b[:n], nil
	case '*':
		n, err := strconv.Atoi(rest)
		if err != nil {
			return nil, err
		}
		if n < 0 {
			return nil, nil
		}
		out := make([]any, n)
		for i := range out {
			if out[i], err = c.read(); err != nil {
				return nil, err
			}
		}
		return out, nil
	}
	return nil, fmt.Errorf("redis: a reply of kind %q", kind)
}

// Client runs commands over one connection, dialled again when it broke.
type Client struct {
	o  Options
	mu sync.Mutex
	c  *conn
}

// Dial connects to the server and checks that it answers.
func Dial(ctx context.Context, o Options) (*Client, error) {
	cl := &Client{o: o}
	if _, err := cl.Do(ctx, "PING"); err != nil {
		return nil, err
	}
	return cl, nil
}

// Do runs a command: its reply, or the server's Error as the error. A
// connection that fails is dropped and the command tried once on a new
// one.
func (cl *Client) Do(ctx context.Context, args ...string) (any, error) {
	cl.mu.Lock()
	defer cl.mu.Unlock()
	for attempt := 0; ; attempt++ {
		if cl.c == nil {
			c, err := dial(ctx, cl.o)
			if err != nil {
				return nil, err
			}
			cl.c = c
		}
		r, err := cl.c.do(ctx, args)
		if err != nil {
			cl.c.nc.Close()
			cl.c = nil
			if attempt == 0 && ctx.Err() == nil {
				continue
			}
			return nil, err
		}
		if e, ok := r.(Error); ok {
			return nil, e
		}
		return r, nil
	}
}

// Close closes the connection.
func (cl *Client) Close() error {
	cl.mu.Lock()
	defer cl.mu.Unlock()
	if cl.c == nil {
		return nil
	}
	err := cl.c.nc.Close()
	cl.c = nil
	return err
}

// Subscribe receives channel's messages on a connection of its own,
// calling deliver with each in order, until ctx ends (nil) or the
// connection fails (its error); subscribed is called once the server
// confirmed the subscription.
func Subscribe(ctx context.Context, o Options, channel string, subscribed func(), deliver func([]byte)) error {
	c, err := dial(ctx, o)
	if err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, func() { c.nc.Close() })
	defer stop()
	defer c.nc.Close()
	if err := c.write([]string{"SUBSCRIBE", channel}); err != nil {
		return err
	}
	for {
		r, err := c.read()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		if e, ok := r.(Error); ok {
			return e
		}
		a, ok := r.([]any)
		if !ok || len(a) < 3 {
			continue
		}
		kind, _ := a[0].([]byte)
		switch string(kind) {
		case "subscribe":
			if subscribed != nil {
				subscribed()
			}
		case "message":
			if b, ok := a[2].([]byte); ok {
				deliver(b)
			}
		}
	}
}

var errUnexpected = errors.New("redis: an unexpected reply")

// SetNX sets key to value with an expiry unless it is set: whether it
// set it.
func (cl *Client) SetNX(ctx context.Context, key, value string, ttl time.Duration) (bool, error) {
	r, err := cl.Do(ctx, "SET", key, value, "NX", "PX", strconv.FormatInt(ttl.Milliseconds(), 10))
	if err != nil {
		return false, err
	}
	switch r := r.(type) {
	case nil:
		return false, nil
	case string:
		return r == "OK", nil
	}
	return false, errUnexpected
}

// Publish sends payload on channel.
func (cl *Client) Publish(ctx context.Context, channel string, payload []byte) error {
	_, err := cl.Do(ctx, "PUBLISH", channel, string(payload))
	return err
}

// Tx runs fn with the client's connection held: the commands do issues go
// out in order on one connection with no other caller's between them, as
// WATCH … MULTI … EXEC needs. A command whose connection fails returns
// its error and drops the connection (its WATCH with it); nothing in fn is
// retried. A server error reply is do's error, the connection kept.
func (cl *Client) Tx(ctx context.Context, fn func(do func(args ...string) (any, error)) error) error {
	cl.mu.Lock()
	defer cl.mu.Unlock()
	broken := false
	do := func(args ...string) (any, error) {
		if broken {
			return nil, errBroken
		}
		if cl.c == nil {
			c, err := dial(ctx, cl.o)
			if err != nil {
				broken = true
				return nil, err
			}
			cl.c = c
		}
		r, err := cl.c.do(ctx, args)
		if err != nil {
			broken = true
			cl.c.nc.Close()
			cl.c = nil
			return nil, err
		}
		if e, ok := r.(Error); ok {
			return nil, e
		}
		return r, nil
	}
	return fn(do)
}

var errBroken = errors.New("redis: the connection failed earlier in the transaction")
