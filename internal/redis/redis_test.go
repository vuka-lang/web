package redis_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vuka-lang/web/v2/internal/redis"
	"github.com/vuka-lang/web/v2/internal/redis/redisfake"
)

func TestParseURL(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want redis.Options
		tls  bool
		err  string
	}{
		{in: "redis://localhost", want: redis.Options{Addr: "localhost:6379"}},
		{in: "redis://cache.internal:6380/2", want: redis.Options{Addr: "cache.internal:6380", DB: 2}},
		{in: "redis://:s3cret@h:1", want: redis.Options{Addr: "h:1", Password: "s3cret"}},
		{in: "redis://app:s3cret@h:1", want: redis.Options{Addr: "h:1", Username: "app", Password: "s3cret"}},
		{in: "rediss://h", want: redis.Options{Addr: "h:6379"}, tls: true},
		{in: "http://h", err: `the scheme is "http", not redis or rediss`},
		{in: "redis:///0", err: "no host"},
		{in: "redis://:pw@h/x", err: `redis://:xxxxx@h/x: the database "x" isn't a number`},
	} {
		got, err := redis.ParseURL(tc.in)
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("%s: %v, want %q", tc.in, err, tc.err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", tc.in, err)
			continue
		}
		if (got.TLS != nil) != tc.tls {
			t.Errorf("%s: TLS %v", tc.in, got.TLS)
		}
		got.TLS = nil
		if got != tc.want {
			t.Errorf("%s: %+v, want %+v", tc.in, got, tc.want)
		}
	}
}

// Commands, a lock taken once, and a subscription's messages in order,
// against the fake, with a password.
func TestClient(t *testing.T) {
	srv, err := redisfake.Start("pw")
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	ctx := context.Background()
	bad, _ := redis.ParseURL(strings.Replace(srv.URL(), ":pw@", ":nope@", 1))
	if _, err := redis.Dial(ctx, bad); err == nil || !strings.Contains(err.Error(), "WRONGPASS") {
		t.Fatalf("a wrong password: %v", err)
	}
	o, _ := redis.ParseURL(srv.URL())
	cl, err := redis.Dial(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	for i, want := range []bool{true, false} {
		ok, err := cl.SetNX(ctx, "lock", "1", time.Minute)
		if err != nil || ok != want {
			t.Fatalf("SetNX #%d: %v %v", i, ok, err)
		}
	}
	if _, err := cl.Do(ctx, "NOPE"); err == nil || !errors.As(err, new(redis.Error)) {
		t.Fatalf("an unknown command: %v", err)
	}

	sctx, cancel := context.WithCancel(ctx)
	var mu sync.Mutex
	var got []string
	subscribed := make(chan struct{})
	ended := make(chan error, 1)
	go func() {
		ended <- redis.Subscribe(sctx, o, "ch", func() { close(subscribed) }, func(b []byte) {
			mu.Lock()
			got = append(got, string(b))
			mu.Unlock()
		})
	}()
	<-subscribed
	for _, m := range []string{"one", "two\r\nlines", ""} {
		if err := cl.Publish(ctx, "ch", []byte(m)); err != nil {
			t.Fatal(err)
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		n := len(got)
		mu.Unlock()
		if n == 3 || time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	mu.Lock()
	if strings.Join(got, "|") != "one|two\r\nlines|" {
		t.Fatalf("got %q", got)
	}
	mu.Unlock()
	cancel()
	if err := <-ended; err != nil {
		t.Fatalf("the subscription ended with %v", err)
	}

	// a connection the server dropped is dialled again
	srv.Close()
	srv2, err := redisfake.Start("")
	if err != nil {
		t.Fatal(err)
	}
	defer srv2.Close()
	o2, _ := redis.ParseURL(srv2.URL())
	cl2, err := redis.Dial(ctx, o2)
	if err != nil {
		t.Fatal(err)
	}
	srv2.Close() // drops the connection, and listens no more
	if _, err := cl2.Do(ctx, "PING"); err == nil {
		t.Fatal("a PING to a closed server answered")
	}
}
