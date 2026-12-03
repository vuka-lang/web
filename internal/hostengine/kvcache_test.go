package hostengine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/ui/v2/live/host/hosttest"
	"github.com/vuka-lang/web/v2/internal/hostproto"
)

// The shared cache (#204) end to end over real sockets: the host's
// cache_get, cache_set, cache_delete and cache_release against a running
// engine.

// startKV runs an engine over a test host whose manifest is named name,
// declaring caps, and returns the host's end of the socket.
func startKV(t *testing.T, name string, caps ...string) *hostproto.Conn {
	t.Helper()
	if caps == nil {
		caps = []string{"cache"}
	}
	m := strings.Replace(hosttest.AppManifest, `"name": "app"`, fmt.Sprintf(`"name": %q`, name), 1)
	_, pc, _, _ := startEngineReady(t, newTestHost(t), Config{}, map[string]any{"manifest": json.RawMessage(m), "caps": caps})
	return pc
}

func kvSet(t *testing.T, pc *hostproto.Conn, key string, val any, ttl float64, tags ...string) {
	t.Helper()
	p := map[string]any{"key": key, "value": val}
	if ttl > 0 {
		p["ttl"] = ttl
	}
	if len(tags) > 0 {
		p["tags"] = tags
	}
	if err := pc.Call(context.Background(), "cache_set", p, nil); err != nil {
		t.Fatalf("cache_set %s: %v", key, err)
	}
}

// kvGet is key's value as JSON, "" on a miss.
func kvGet(t *testing.T, pc *hostproto.Conn, key string) string {
	t.Helper()
	var res kvGetResult
	if err := pc.Call(context.Background(), "cache_get", map[string]any{"key": key}, &res); err != nil {
		t.Fatalf("cache_get %s: %v", key, err)
	}
	if !res.Hit {
		if len(res.Value) > 0 {
			t.Fatalf("cache_get %s: a miss with a value %s", key, res.Value)
		}
		return ""
	}
	return string(res.Value)
}

func errCode(err error) string {
	var he *host.Error
	if errors.As(err, &he) {
		return he.Code
	}
	return ""
}

// set, get and delete; values are JSON, null among them; a set replaces.
func TestKVSetGetDelete(t *testing.T) {
	pc := startKV(t, "app")
	if got := kvGet(t, pc, "rates"); got != "" {
		t.Fatalf("an unset key: %s", got)
	}
	kvSet(t, pc, "rates", map[string]any{"usd": 2500.5, "list": []int{1, 2}}, 0)
	if got := kvGet(t, pc, "rates"); got != `{"list":[1,2],"usd":2500.5}` {
		t.Fatalf("rates: %s", got)
	}
	kvSet(t, pc, "none", nil, 0)
	if got := kvGet(t, pc, "none"); got != "null" {
		t.Fatalf("a null value is a hit: %q", got)
	}
	kvSet(t, pc, "rates", "replaced", 0)
	if got := kvGet(t, pc, "rates"); got != `"replaced"` {
		t.Fatalf("a set replaces: %s", got)
	}
	var del kvDeleteResult
	if err := pc.Call(context.Background(), "cache_delete", map[string]any{"key": "rates"}, &del); err != nil || !del.Deleted {
		t.Fatalf("cache_delete: %+v, %v", del, err)
	}
	if got := kvGet(t, pc, "rates"); got != "" {
		t.Fatalf("a deleted key: %s", got)
	}
	if err := pc.Call(context.Background(), "cache_delete", map[string]any{"key": "rates"}, &del); err != nil || del.Deleted {
		t.Fatalf("deleting a missing key: %+v, %v", del, err)
	}
}

// An entry's ttl ends it; one without lives on.
func TestKVTTL(t *testing.T) {
	pc := startKV(t, "app")
	kvSet(t, pc, "short", 1, 0.15)
	kvSet(t, pc, "long", 2, 0)
	if kvGet(t, pc, "short") != "1" {
		t.Fatal("short before its ttl")
	}
	time.Sleep(250 * time.Millisecond)
	if got := kvGet(t, pc, "short"); got != "" {
		t.Fatalf("short after its ttl: %s", got)
	}
	if kvGet(t, pc, "long") != "2" {
		t.Fatal("an entry with no ttl ended")
	}
}

// Past the cache's bytes the least recently used entry goes: a get keeps
// an entry fresh.
func TestKVEviction(t *testing.T) {
	defer func(b [2]int) { kvBounds = b }(kvBounds)
	const size = 1 << 16
	kvBounds = [2]int{MaxKVEntries, 8 * size}
	pc := startKV(t, "app")
	big := strings.Repeat("x", size-200)
	n := 8 // fills the cache, short of its bound by the entries' weight
	for i := range n {
		kvSet(t, pc, fmt.Sprintf("k%d", i), big, 0)
	}
	if kvGet(t, pc, "k0") == "" {
		t.Fatal("k0 evicted before the cache was full")
	}
	kvSet(t, pc, "one-more", big, 0) // k0 was just read: k1 is the least recently used
	if kvGet(t, pc, "k0") == "" {
		t.Fatal("k0, recently read, was evicted")
	}
	if kvGet(t, pc, "k1") != "" {
		t.Fatal("k1, the least recently used, is still there")
	}
	if kvGet(t, pc, "one-more") == "" || kvGet(t, pc, fmt.Sprintf("k%d", n-1)) == "" {
		t.Fatal("the newest entries were evicted")
	}
}

// Eviction by count and expired entries first, on the cache itself.
func TestKVEvictsExpiredFirst(t *testing.T) {
	kv := newKVCache()
	now := time.Unix(1000, 0)
	kv.now = func() time.Time { return now }
	for i := range MaxKVEntries {
		ttl := time.Duration(0)
		if i == MaxKVEntries-1 {
			ttl = time.Second // the newest, and the one to expire
		}
		kv.set(fmt.Sprintf("k%d", i), json.RawMessage("1"), ttl, nil)
	}
	now = now.Add(2 * time.Second)
	kv.set("new", json.RawMessage("2"), 0, nil)
	if kv.len() != MaxKVEntries {
		t.Fatalf("%d entries, want %d", kv.len(), MaxKVEntries)
	}
	if _, hit, _, _ := kv.get(context.Background(), "k0", 0); !hit {
		t.Fatal("the oldest entry went while an expired one was there")
	}
	if _, hit, _, _ := kv.get(context.Background(), fmt.Sprintf("k%d", MaxKVEntries-1), 0); hit {
		t.Fatal("the expired entry is still there")
	}
	now = now.Add(2 * time.Second)
	kv.set("newer", json.RawMessage("3"), 0, nil)
	if _, hit, _, _ := kv.get(context.Background(), "k1", 0); hit || kv.len() != MaxKVEntries {
		t.Fatalf("with none expired the least recently used goes: %d entries", kv.len())
	}
}

// Two apps' engines share nothing: each app has its own cache.
func TestKVAppsIsolated(t *testing.T) {
	shop, blog := startKV(t, "shop"), startKV(t, "blog")
	kvSet(t, shop, "k", "shop's", 0)
	kvSet(t, blog, "other", "blog's", 0)
	if got := kvGet(t, blog, "k"); got != "" {
		t.Fatalf("blog sees shop's key: %s", got)
	}
	if got := kvGet(t, shop, "other"); got != "" {
		t.Fatalf("shop sees blog's key: %s", got)
	}
	kvSet(t, blog, "k", "blog's", 0)
	if kvGet(t, shop, "k") != `"shop's"` || kvGet(t, blog, "k") != `"blog's"` {
		t.Fatal("one key, two apps: the values crossed")
	}
}

// Tags: cache_purge and a publish on a tag drop the tagged entries;
// cache_purge with none drops everything.
func TestKVPurge(t *testing.T) {
	pc := startKV(t, "app")
	kvSet(t, pc, "a", 1, 0, "products")
	kvSet(t, pc, "b", 2, 0, "products", "prices")
	kvSet(t, pc, "c", 3, 0, "prices")
	kvSet(t, pc, "d", 4, 0)
	var res purgeResult
	if err := pc.Call(context.Background(), "cache_purge", map[string]any{"tags": []string{"products"}}, &res); err != nil || res.Purged != 2 {
		t.Fatalf("cache_purge products: %+v, %v", res, err)
	}
	if kvGet(t, pc, "a") != "" || kvGet(t, pc, "b") != "" || kvGet(t, pc, "c") != "3" {
		t.Fatal("cache_purge products dropped the wrong entries")
	}
	if err := pc.Call(context.Background(), "publish", map[string]any{"topic": "prices", "data": nil}, nil); err != nil {
		t.Fatal(err)
	}
	if kvGet(t, pc, "c") != "" || kvGet(t, pc, "d") != "4" {
		t.Fatal("a publish on prices didn't drop c alone")
	}
	if err := pc.Call(context.Background(), "cache_purge", map[string]any{}, &res); err != nil || res.Purged != 1 {
		t.Fatalf("cache_purge of everything: %+v, %v", res, err)
	}
	if kvGet(t, pc, "d") != "" {
		t.Fatal("d outlived a purge of everything")
	}
}

// The calls need the cache cap, and check their params.
func TestKVParams(t *testing.T) {
	bare := startKV(t, "app", []string{}...)
	if err := bare.Call(context.Background(), "cache_get", map[string]any{"key": "k"}, nil); errCode(err) != "unknown_method" {
		t.Fatalf("cache_get without the cap: %v", err)
	}
	pc := startKV(t, "app")
	for _, c := range []struct {
		method string
		params map[string]any
		code   string
	}{
		{"cache_get", map[string]any{}, "bad_params"},
		{"cache_get", map[string]any{"key": strings.Repeat("k", MaxKVKey+1)}, "bad_params"},
		{"cache_get", map[string]any{"key": "k", "fill": -1}, "bad_params"},
		{"cache_set", map[string]any{"key": "k"}, "bad_params"},
		{"cache_set", map[string]any{"key": "k", "value": 1, "ttl": -1}, "bad_params"},
		{"cache_set", map[string]any{"key": "k", "value": 1, "tags": []string{""}}, "bad_params"},
		{"cache_set", map[string]any{"key": "k", "value": strings.Repeat("x", MaxKVValue)}, "too_large"},
		{"cache_delete", map[string]any{"key": ""}, "bad_params"},
	} {
		if err := pc.Call(context.Background(), c.method, c.params, nil); errCode(err) != c.code {
			t.Errorf("%s %v: %v, want %s", c.method, c.params, err, c.code)
		}
	}
}

// Concurrent sets, gets and deletes from many callers, race-free (run
// with -race): every key ends with one of the values set.
func TestKVConcurrent(t *testing.T) {
	pc := startKV(t, "app")
	var wg sync.WaitGroup
	for w := range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 50 {
				key := fmt.Sprintf("k%d", i%8)
				ctx := context.Background()
				switch i % 3 {
				case 0, 1:
					if err := pc.Call(ctx, "cache_set", map[string]any{"key": key, "value": map[string]int{"w": w, "i": i}, "tags": []string{"t"}}, nil); err != nil {
						t.Error(err)
					}
				default:
					if err := pc.Call(ctx, "cache_delete", map[string]any{"key": key}, nil); err != nil {
						t.Error(err)
					}
				}
				var res kvGetResult
				if err := pc.Call(ctx, "cache_get", map[string]any{"key": key}, &res); err != nil {
					t.Error(err)
				} else if res.Hit {
					var v map[string]int
					if err := json.Unmarshal(res.Value, &v); err != nil || len(v) != 2 {
						t.Errorf("a torn value: %s", res.Value)
					}
				}
			}
		}()
	}
	wg.Wait()
}

// A fill: of many callers missing one key at once, one is handed the
// lease and the others wait for its set — one computation.
func TestKVFillStampede(t *testing.T) {
	pc := startKV(t, "app")
	var fillers atomic.Int32
	var wg sync.WaitGroup
	vals := make([]string, 20)
	for i := range vals {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var res kvGetResult
			if err := pc.Call(context.Background(), "cache_get", map[string]any{"key": "rates", "fill": 5}, &res); err != nil {
				t.Error(err)
				return
			}
			if res.Fill != "" {
				fillers.Add(1)
				time.Sleep(100 * time.Millisecond) // the computation
				kvSet(t, pc, "rates", "computed", 0)
				vals[i] = `"computed"`
				return
			}
			if !res.Hit {
				t.Error("a waiter got a miss without the lease")
			}
			vals[i] = string(res.Value)
		}()
	}
	wg.Wait()
	if n := fillers.Load(); n != 1 {
		t.Fatalf("%d callers filled, want 1", n)
	}
	for i, v := range vals {
		if v != `"computed"` {
			t.Fatalf("caller %d: %s", i, v)
		}
	}
}

// A lease released, or past its seconds, goes to the next waiter.
func TestKVFillHandover(t *testing.T) {
	pc := startKV(t, "app")
	ctx := context.Background()
	var first kvGetResult
	if err := pc.Call(ctx, "cache_get", map[string]any{"key": "k", "fill": 5}, &first); err != nil || first.Fill == "" {
		t.Fatalf("the first fill: %+v, %v", first, err)
	}
	got := make(chan kvGetResult, 1)
	go func() {
		var res kvGetResult
		if err := pc.Call(ctx, "cache_get", map[string]any{"key": "k", "fill": 0.2}, &res); err != nil {
			t.Error(err)
		}
		got <- res
	}()
	time.Sleep(50 * time.Millisecond)
	var rel kvReleaseResult
	if err := pc.Call(ctx, "cache_release", map[string]any{"key": "k", "fill": "not-the-token"}, &rel); err != nil || rel.Released {
		t.Fatalf("a release with another token: %+v, %v", rel, err)
	}
	if err := pc.Call(ctx, "cache_release", map[string]any{"key": "k", "fill": first.Fill}, &rel); err != nil || !rel.Released {
		t.Fatalf("cache_release: %+v, %v", rel, err)
	}
	var second kvGetResult
	select {
	case second = <-got:
	case <-time.After(5 * time.Second):
		t.Fatal("the waiter never took the released lease")
	}
	if second.Fill == "" || second.Fill == first.Fill {
		t.Fatalf("the waiter's lease: %+v", second)
	}
	// the second holder never sets: its 0.2s pass and a third caller takes over
	start := time.Now()
	var third kvGetResult
	if err := pc.Call(ctx, "cache_get", map[string]any{"key": "k", "fill": 1}, &third); err != nil || third.Fill == "" {
		t.Fatalf("after the lease's seconds: %+v, %v", third, err)
	}
	if d := time.Since(start); d < 100*time.Millisecond || d > 3*time.Second {
		t.Fatalf("the takeover after %v, want about 0.2s", d)
	}
}
