package web

import (
	"context"
	"testing"
	"time"
)

func TestMsgQueueKeepsOrderAndSignals(t *testing.T) {
	q := newMsgQueue()
	ctx := context.Background()
	for i := range 3 {
		q.push(ctx, clientMsg{data: []byte{byte('a' + i)}})
	}
	var got string
	for range 3 {
		select {
		case <-q.ready:
		case <-time.After(time.Second):
			t.Fatal("no signal for a queued message")
		}
		m, ok := q.pop()
		if !ok {
			t.Fatal("signalled with nothing queued")
		}
		got += string(m.data)
	}
	if got != "abc" {
		t.Fatalf("popped %q, want abc", got)
	}
	if _, ok := q.pop(); ok {
		t.Fatal("an empty queue popped a message")
	}
	if q.q != nil {
		t.Fatal("an empty queue holds its slice")
	}
}

func TestMsgQueueWaitsWhenFullAndEndsWithItsContext(t *testing.T) {
	q := newMsgQueue()
	ctx, cancel := context.WithCancel(context.Background())
	for range liveQueue {
		if !q.push(ctx, clientMsg{}) {
			t.Fatal("push refused below the cap")
		}
	}
	done := make(chan bool)
	go func() { done <- q.push(ctx, clientMsg{data: []byte("late")}) }()
	select {
	case <-done:
		t.Fatal("push didn't wait on a full queue")
	case <-time.After(50 * time.Millisecond):
	}
	q.pop()
	if !<-done {
		t.Fatal("push failed after room opened")
	}
	for range liveQueue {
		go func() { q.push(ctx, clientMsg{}) }()
	}
	cancel()
	time.Sleep(20 * time.Millisecond)
	if q.push(ctx, clientMsg{}) {
		t.Fatal("push succeeded on a full queue with its context ended")
	}
}
