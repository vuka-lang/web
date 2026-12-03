package hostengine

import (
	"bytes"
	"container/list"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"math"
	"sync"
	"time"

	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/web/v2/internal/hostproto"
	"github.com/vuka-lang/web/v2/internal/store"
)

// The shared cache (#204, vuka-lang/vuka docs/design/host-engine.md, "The
// shared cache"): keys and JSON values the host keeps in the engine's
// memory with cache_get, cache_set and cache_delete, so every process and
// thread of the host — and every call it answers — sees one cache. It is
// the app's own data, apart from the page cache (pagecache.go), and shares
// only its tags with it: cache_purge and a publish drop both caches'
// entries tagged with what they name.
//
// A value is JSON, kept as the bytes the host sent: what a get answers is
// a copy no caller shares. An entry lives until its ttl passes (none: until
// it is deleted, purged or evicted). The cache is bounded — MaxKVEntries
// entries, MaxKVBytes of keys and values — and makes room by dropping the
// expired entries, then the least recently used. It is the engine's alone:
// an engine's restart drops it, and engines don't share it. Development
// keeps it as production does.
//
// A get may ask to fill a miss ("fill": seconds): the first such caller is
// handed a lease to compute the value and set it, and the others missing
// the same key wait for that set — one computation while the rest wait —
// or for the lease to end (released, or its seconds passed), when the next
// waiter takes it over. The leases are the store seam's (internal/store,
// #226): a memory store of the cache's own, whose Watch wakes the waiters —
// the cache's values are this engine's, so its leases are too.

// The shared cache's bounds.
const (
	MaxKVEntries  = 100_000
	MaxKVBytes    = 64 << 20
	MaxKVValue    = MaxKVBytes / 16
	MaxKVKey      = 1024
	MaxKVTags     = 32
	MaxKVTTL      = 365 * 24 * 60 * 60 // seconds: a year
	MaxKVFill     = 10 * 60            // seconds a fill's lease may last
	kvEntryWeight = 64                 // an entry's bookkeeping, counted against MaxKVBytes
)

// kvCache is the app's shared cache.
type kvCache struct {
	now                  func() time.Time
	maxEntries, maxBytes int

	mu      sync.Mutex
	entries map[string]*kvEntry
	lru     *list.List // front: least recently used
	tags    map[string]map[string]bool
	leases  *store.MemoryStore // a fill's lease: key → its token
	bytes   int
	swept   time.Time // the last sweep of expired entries
}

type kvEntry struct {
	key     string
	val     json.RawMessage
	expires time.Time // zero: never
	tags    []string
	at      *list.Element
}

func (e *kvEntry) weight() int { return len(e.key) + len(e.val) + kvEntryWeight }

// kvBounds are a new cache's MaxKVEntries and MaxKVBytes: tests make
// them smaller.
var kvBounds = [2]int{MaxKVEntries, MaxKVBytes}

func newKVCache() *kvCache {
	kv := &kvCache{now: time.Now, maxEntries: kvBounds[0], maxBytes: kvBounds[1], entries: map[string]*kvEntry{}, lru: list.New(),
		tags: map[string]map[string]bool{}}
	kv.leases = store.NewMemory(func() time.Time { return kv.now() })
	return kv
}

// leaseKey is key's lease's key in the leases' store: a cache key is up to
// MaxKVKey bytes, a store's key up to store.MaxKey.
func leaseKey(key string) string { return store.Key("fill:", key) }

// live is the entry under key when its ttl hasn't passed; kv.mu held.
func (kv *kvCache) live(key string) *kvEntry {
	e := kv.entries[key]
	if e != nil && !e.expires.IsZero() && !kv.now().Before(e.expires) {
		kv.drop(e)
		return nil
	}
	return e
}

// get is the value under key; fill > 0 on a miss takes or waits for a
// fill's lease, returning its token when the caller is to fill it.
func (kv *kvCache) get(ctx context.Context, key string, fill time.Duration) (val json.RawMessage, hit bool, token string, err error) {
	for {
		kv.mu.Lock()
		if e := kv.live(key); e != nil {
			kv.lru.MoveToBack(e.at)
			kv.mu.Unlock()
			return e.val, true, "", nil
		}
		if fill <= 0 {
			kv.mu.Unlock()
			return nil, false, "", nil
		}
		token := rand.Text()
		got, _ := kv.leases.Acquire(ctx, leaseKey(key), token, fill) // the memory store fails on no key it is given
		if got {
			kv.mu.Unlock()
			return nil, false, token, nil
		}
		// another caller fills it: wait for its set, its release or its
		// lease's end (the store's Watch tells of each), then look again
		changed, stop := kv.leases.Watch(leaseKey(key))
		kv.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			stop()
			return nil, false, "", ctx.Err()
		}
	}
}

// set keeps val under key for ttl (0: no ttl) with tags; a fill's lease on
// key ends, its waiters taking the value.
func (kv *kvCache) set(key string, val json.RawMessage, ttl time.Duration, tags []string) {
	kv.mu.Lock()
	defer kv.mu.Unlock()
	if old := kv.entries[key]; old != nil {
		kv.drop(old)
	}
	e := &kvEntry{key: key, val: val, tags: tags}
	if ttl > 0 {
		e.expires = kv.now().Add(ttl)
	}
	for len(kv.entries) >= kv.maxEntries || kv.bytes+e.weight() > kv.maxBytes {
		if !kv.evict() {
			break
		}
	}
	e.at = kv.lru.PushBack(e)
	kv.entries[key] = e
	kv.bytes += e.weight()
	for _, t := range tags {
		if kv.tags[t] == nil {
			kv.tags[t] = map[string]bool{}
		}
		kv.tags[t][key] = true
	}
	kv.leases.Delete(context.Background(), leaseKey(key)) // a fill's lease ends with its value set
}

// unlease ends key's lease when token is its: the holder gave up filling.
func (kv *kvCache) unlease(key, token string) bool {
	kv.mu.Lock()
	defer kv.mu.Unlock()
	ok, _ := kv.leases.Release(context.Background(), leaseKey(key), token)
	return ok
}

// delete drops key's entry, reporting whether there was a live one.
func (kv *kvCache) delete(key string) bool {
	kv.mu.Lock()
	defer kv.mu.Unlock()
	e := kv.live(key)
	if e != nil {
		kv.drop(e)
	}
	return e != nil
}

// evict makes room: the expired entries go — swept at most once a second
// — else the least recently used; false when the cache is empty. kv.mu
// held.
func (kv *kvCache) evict() bool {
	if now := kv.now(); now.Sub(kv.swept) >= time.Second {
		kv.swept = now
		n := 0
		for _, e := range kv.entries {
			if !e.expires.IsZero() && !now.Before(e.expires) {
				kv.drop(e)
				n++
			}
		}
		if n > 0 {
			return true
		}
	}
	front := kv.lru.Front()
	if front == nil {
		return false
	}
	kv.drop(front.Value.(*kvEntry))
	return true
}

// drop removes e; kv.mu held.
func (kv *kvCache) drop(e *kvEntry) {
	delete(kv.entries, e.key)
	kv.lru.Remove(e.at)
	kv.bytes -= e.weight()
	for _, t := range e.tags {
		delete(kv.tags[t], e.key)
		if len(kv.tags[t]) == 0 {
			delete(kv.tags, t)
		}
	}
}

// purge drops the entries tagged with any of tags, every entry when none
// is given, and returns how many went.
func (kv *kvCache) purge(tags ...string) int {
	kv.mu.Lock()
	defer kv.mu.Unlock()
	n := 0
	if len(tags) == 0 {
		n = len(kv.entries)
		clear(kv.entries)
		clear(kv.tags)
		kv.lru.Init()
		kv.bytes = 0
		return n
	}
	for _, t := range tags {
		for key := range kv.tags[t] {
			if e := kv.entries[key]; e != nil {
				kv.drop(e)
				n++
			}
		}
	}
	return n
}

// len is how many entries the cache holds, expired ones among them.
func (kv *kvCache) len() int {
	kv.mu.Lock()
	defer kv.mu.Unlock()
	return len(kv.entries)
}

// The shared cache's calls' params and results.
type kvGetParams struct {
	Key  string  `json:"key"`
	Fill float64 `json:"fill"`
}

type kvGetResult struct {
	Hit   bool            `json:"hit"`
	Value json.RawMessage `json:"value,omitempty"`
	Fill  string          `json:"fill,omitempty"`
}

type kvSetParams struct {
	Key   string          `json:"key"`
	Value json.RawMessage `json:"value"`
	TTL   float64         `json:"ttl"`
	Tags  []string        `json:"tags"`
}

type kvDeleteParams struct {
	Key string `json:"key"`
}

type kvDeleteResult struct {
	Deleted bool `json:"deleted"`
}

type kvReleaseParams struct {
	Key  string `json:"key"`
	Fill string `json:"fill"`
}

type kvReleaseResult struct {
	Released bool `json:"released"`
}

// kvCall answers the host's cache_get, cache_set, cache_delete and
// cache_release; they need the "cache" cap.
func (e *engine) kvCall(ctx context.Context, method string, params json.RawMessage) (any, error) {
	if e.app.Load() == nil {
		return nil, &host.Error{Code: "not_ready", Message: method + " before ready was answered"}
	}
	if !e.caps.Cache {
		return nil, &host.Error{Code: "unknown_method", Message: fmt.Sprintf("%s: the host didn't declare the %q cap", method, hostproto.CapCache)}
	}
	switch method {
	case "cache_get":
		var p kvGetParams
		if err := decodeParams(params, &p); err != nil {
			return nil, err
		}
		if err := checkKVKey(method, p.Key); err != nil {
			return nil, err
		}
		if p.Fill < 0 || p.Fill > MaxKVFill {
			return nil, kvBad("%s: fill: %v, not a number of seconds from 0 to %d", method, p.Fill, MaxKVFill)
		}
		val, hit, token, err := e.kv.get(ctx, p.Key, kvSeconds(p.Fill))
		if err != nil {
			return nil, err
		}
		e.obs.cacheResult(kvCacheKind, hit) // observe.go
		return kvGetResult{Hit: hit, Value: val, Fill: token}, nil
	case "cache_set":
		var p kvSetParams
		if err := decodeParams(params, &p); err != nil {
			return nil, err
		}
		if err := checkKVKey(method, p.Key); err != nil {
			return nil, err
		}
		if len(p.Value) == 0 {
			return nil, kvBad("%s: no value", method)
		}
		var val bytes.Buffer
		if err := json.Compact(&val, p.Value); err != nil {
			return nil, kvBad("%s: value: %v", method, err)
		}
		if val.Len() > MaxKVValue {
			return nil, &host.Error{Code: "too_large", Message: fmt.Sprintf("%s: the value is %d bytes of JSON, more than %d", method, val.Len(), MaxKVValue)}
		}
		if math.IsNaN(p.TTL) || p.TTL < 0 || p.TTL > MaxKVTTL || p.TTL > 0 && kvSeconds(p.TTL) < time.Millisecond {
			return nil, kvBad("%s: ttl: %v, not a number of seconds from 0.001 to %d (or 0: none)", method, p.TTL, MaxKVTTL)
		}
		if len(p.Tags) > MaxKVTags {
			return nil, kvBad("%s: %d tags, more than %d", method, len(p.Tags), MaxKVTags)
		}
		for i, t := range p.Tags {
			if t == "" {
				return nil, kvBad("%s: tags[%d] is empty", method, i)
			}
		}
		e.kv.set(p.Key, val.Bytes(), kvSeconds(p.TTL), p.Tags)
		return struct{}{}, nil
	case "cache_delete":
		var p kvDeleteParams
		if err := decodeParams(params, &p); err != nil {
			return nil, err
		}
		if err := checkKVKey(method, p.Key); err != nil {
			return nil, err
		}
		return kvDeleteResult{Deleted: e.kv.delete(p.Key)}, nil
	case "cache_release":
		var p kvReleaseParams
		if err := decodeParams(params, &p); err != nil {
			return nil, err
		}
		if err := checkKVKey(method, p.Key); err != nil {
			return nil, err
		}
		return kvReleaseResult{Released: e.kv.unlease(p.Key, p.Fill)}, nil
	}
	return nil, &host.Error{Code: "unknown_method", Message: "no method " + method}
}

// purgeAll is the host's cache_purge: the page cache's entries and the
// shared cache's tagged with any of its tags, every entry of both when it
// names none.
func (e *engine) purgeAll(params json.RawMessage) (any, error) {
	res, err := cachePurge(e.cache, e.caps, params)
	if err != nil {
		return nil, err
	}
	var p purgeParams
	if err := decodeParams(params, &p); err != nil {
		return nil, err
	}
	r := res.(purgeResult)
	r.Purged += e.kv.purge(p.Tags...)
	return r, nil
}

// purgeTopic drops both caches' entries tagged with a published topic.
func (e *engine) purgeTopic(topic string) {
	e.cache.purge(topic)
	e.kv.purge(topic)
}

func checkKVKey(method, key string) error {
	if key == "" {
		return kvBad("%s: no key", method)
	}
	if len(key) > MaxKVKey {
		return kvBad("%s: the key is %d bytes, more than %d", method, len(key), MaxKVKey)
	}
	return nil
}

func kvBad(format string, args ...any) error {
	return &host.Error{Code: "bad_params", Message: fmt.Sprintf(format, args...)}
}

func kvSeconds(s float64) time.Duration { return time.Duration(s * float64(time.Second)) }
