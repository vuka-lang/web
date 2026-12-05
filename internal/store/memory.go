package store

import (
	"bytes"
	"context"
	"fmt"
	"strconv"
	"sync"
	"time"
)

// MemoryStore is the memory backend: a map in the process, with Watch.
type MemoryStore struct {
	now func() time.Time

	mu      sync.Mutex
	m       map[string]memEntry
	watch   map[string]map[*memWatch]bool
	writes  int
	timers  map[string]*time.Timer // a watched key's expiry
	expires map[string]time.Time   // when timers[key] fires
}

type memEntry struct {
	val     []byte
	expires time.Time // zero: never
}

type memWatch struct{ ch chan struct{} }

// NewMemory is an empty memory store; now is its clock (nil: time.Now).
func NewMemory(now func() time.Time) *MemoryStore {
	if now == nil {
		now = time.Now
	}
	return &MemoryStore{now: now, m: map[string]memEntry{}, watch: map[string]map[*memWatch]bool{},
		timers: map[string]*time.Timer{}, expires: map[string]time.Time{}}
}

func (s *MemoryStore) Shared() bool { return false }
func (s *MemoryStore) Close() error { return nil }

// live is key's entry when it hasn't ended (an ended one is dropped and
// its watchers told); s.mu held.
func (s *MemoryStore) live(key string) (memEntry, bool) {
	e, ok := s.m[key]
	if ok && !e.expires.IsZero() && !s.now().Before(e.expires) {
		delete(s.m, key)
		s.changed(key)
		return memEntry{}, false
	}
	return e, ok
}

func (s *MemoryStore) Get(_ context.Context, key string) ([]byte, bool, error) {
	if err := checkKey(key); err != nil {
		return nil, false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.live(key)
	if !ok {
		return nil, false, nil
	}
	return append([]byte{}, e.val...), true, nil
}

func (s *MemoryStore) Set(_ context.Context, key string, val []byte, ttl time.Duration) error {
	if err := checkKey(key); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.put(key, val, ttl)
	return nil
}

// put keeps val under key; s.mu held.
func (s *MemoryStore) put(key string, val []byte, ttl time.Duration) {
	e := memEntry{val: append([]byte{}, val...)}
	if ttl > 0 {
		e.expires = s.now().Add(ttl)
	}
	s.m[key] = e
	s.changed(key)
	if s.writes++; s.writes%1000 == 0 { // drop the ended now and then
		now := s.now()
		for k, e := range s.m {
			if !e.expires.IsZero() && !now.Before(e.expires) {
				delete(s.m, k)
				s.changed(k)
			}
		}
	}
}

func (s *MemoryStore) Incr(_ context.Context, key string, ttl time.Duration) (int64, error) {
	if err := checkKey(key); err != nil {
		return 0, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.live(key)
	if !ok {
		s.put(key, []byte("1"), ttl)
		return 1, nil
	}
	n, err := strconv.ParseInt(string(e.val), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("store: the key doesn't hold a counter: %q", e.val)
	}
	n++
	e.val = strconv.AppendInt(e.val[:0], n, 10)
	s.m[key] = e // the value one more, its expiry as it was
	s.changed(key)
	return n, nil
}

func (s *MemoryStore) CompareAndSwap(_ context.Context, key string, old, val []byte, ttl time.Duration) (bool, error) {
	if err := checkKey(key); err != nil {
		return false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.live(key)
	if old == nil && ok || old != nil && (!ok || !bytes.Equal(e.val, old)) {
		return false, nil
	}
	s.put(key, val, ttl)
	return true, nil
}

func (s *MemoryStore) Delete(_ context.Context, key string) error {
	if err := checkKey(key); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.m[key]; ok {
		delete(s.m, key)
		s.changed(key)
	}
	return nil
}

func (s *MemoryStore) Acquire(_ context.Context, key, holder string, ttl time.Duration) (bool, error) {
	if err := checkKey(key); err != nil {
		return false, err
	}
	if ttl <= 0 {
		return false, errLeaseTTL
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if e, ok := s.live(key); ok && string(e.val) != holder {
		return false, nil
	}
	s.put(key, []byte(holder), ttl)
	return true, nil
}

func (s *MemoryStore) Renew(_ context.Context, key, holder string, ttl time.Duration) (bool, error) {
	if err := checkKey(key); err != nil {
		return false, err
	}
	if ttl <= 0 {
		return false, errLeaseTTL
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if e, ok := s.live(key); !ok || string(e.val) != holder {
		return false, nil
	}
	s.put(key, []byte(holder), ttl)
	return true, nil
}

func (s *MemoryStore) Release(_ context.Context, key, holder string) (bool, error) {
	if err := checkKey(key); err != nil {
		return false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if e, ok := s.live(key); !ok || string(e.val) != holder {
		return false, nil
	}
	delete(s.m, key)
	s.changed(key)
	return true, nil
}

// Watch tells of key's next change: a write, a delete, a release, or its
// value ending (a timer at its expiry while someone watches).
func (s *MemoryStore) Watch(key string) (<-chan struct{}, func()) {
	w := &memWatch{ch: make(chan struct{})}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.watch[key] == nil {
		s.watch[key] = map[*memWatch]bool{}
	}
	s.watch[key][w] = true
	if e, ok := s.live(key); ok && !e.expires.IsZero() {
		s.armExpiry(key, e.expires)
	}
	return w.ch, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if ws := s.watch[key]; ws[w] {
			delete(ws, w)
			if len(ws) == 0 {
				s.forget(key)
			}
		}
	}
}

// armExpiry has the watchers of key told when its value ends at exp, by
// the wall clock's measure of the time left; s.mu held.
func (s *MemoryStore) armExpiry(key string, exp time.Time) {
	if at, ok := s.expires[key]; ok && at.Equal(exp) {
		return
	}
	if t := s.timers[key]; t != nil {
		t.Stop()
	}
	s.expires[key] = exp
	s.timers[key] = time.AfterFunc(max(exp.Sub(s.now()), 0), func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if at, ok := s.expires[key]; !ok || !at.Equal(exp) {
			return
		}
		delete(s.timers, key)
		delete(s.expires, key)
		if e, ok := s.m[key]; ok && e.expires.Equal(exp) {
			delete(s.m, key)
		}
		s.changed(key)
	})
}

// changed closes key's watchers; s.mu held.
func (s *MemoryStore) changed(key string) {
	ws := s.watch[key]
	if len(ws) == 0 {
		return
	}
	for w := range ws {
		close(w.ch)
	}
	s.forget(key)
}

// forget drops key's watchers and expiry timer; s.mu held.
func (s *MemoryStore) forget(key string) {
	delete(s.watch, key)
	if t := s.timers[key]; t != nil {
		t.Stop()
		delete(s.timers, key)
		delete(s.expires, key)
	}
}

// Len is how many keys the store holds, ended ones not yet dropped among
// them (tests).
func (s *MemoryStore) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.m)
}
