package hostengine

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/vuka-lang/ui/v2/live/host"
	"github.com/vuka-lang/web/v2"
	"github.com/vuka-lang/web/v2/config"
	"github.com/vuka-lang/web/v2/internal/redis"
	"github.com/vuka-lang/web/v2/internal/store"
)

// Replicas (vuka-lang/web#186): several engines serving one host app
// behind a load balancer, each with its host. They share what a Go app's
// replicas share, through the same seams — web.WithRelay for broadcasts,
// web.LiveKey for join tokens, a web.CronLock for crons — on one backend
// the app names ([server] relay, a redis:// URL):
//
//   - a publish on one engine reaches the subscribed pages of every
//     engine: each delivers it to its own pages at once and the relay
//     carries it to the others, which drop their caches' entries tagged
//     with the topic before delivering it, as the publishing engine did;
//   - cache_purge, and cache_delete of the shared cache, reach every
//     engine's caches: each keeps its own entries (values are never
//     copied between engines), and invalidations travel;
//   - presence lists hold every engine's members: an engine sends the
//     members its instances track on a topic each time they change (a
//     burst of changes in one message) and all of them every
//     presenceEvery, and lists another engine's until it says it stopped
//     or isn't heard from for presenceTTL;
//   - a cron's tick runs on the one engine that claims it (SET NX on the
//     backend, keyed by the cron and the tick: every engine schedules the
//     same ticks);
//   - live_key signs every engine's join tokens alike, so a page rendered
//     by one engine joins another (its route mounts afresh there).
//
// What stays an engine's own: its live pages and their sockets (a
// connection is served where it was opened — the load balancer keeps a
// socket on its engine), parked pages awaiting their rejoin, the visitors'
// sessions and sign-ins and the login throttle — unless the app's
// [server] store is shared (storeconfig.go, #226) —, uploads, both
// caches' values, and its host's workers and processes.

// replicaSettings are the app's: [server] relay, live_key and replicas.
type replicaSettings struct {
	relay    string // the backend's URL; "" none
	liveKey  []byte // the join tokens' key; nil a random one
	replicas int    // how many engines serve the app, as the app declares it
}

// minLiveKey is the shortest live_key: a key of 256 bits.
const minLiveKey = 32

// replicaConfig is the run's settings: Config's when it sets them, else the
// app's configuration when it reads one (hosted), checked.
func replicaConfig(cfg Config, hosted bool) (replicaSettings, error) {
	s := replicaSettings{relay: cfg.Relay, replicas: cfg.Replicas}
	key := cfg.LiveKey
	if hosted {
		var err error
		if s.relay == "" {
			if s.relay, err = configString("server.relay"); err != nil {
				return s, err
			}
		}
		if key == "" {
			if key, err = configString("server.live_key"); err != nil {
				return s, err
			}
		}
		if s.replicas == 0 {
			v, ok, err := config.GetAs("server.replicas", reflect.TypeFor[int64]())
			if err != nil {
				return s, err
			}
			if ok {
				s.replicas = int(v.(int64))
			}
		}
	}
	if s.replicas < 0 {
		return s, fmt.Errorf("server.replicas is %d: the number of engines serving the app, 1 or more", s.replicas)
	}
	if s.replicas > 1 && s.relay == "" {
		return s, fmt.Errorf("server.replicas is %d, and no server.relay is set: replicas reach each other's pages, presence, cache purges and cron ticks through a relay — set server.relay (SERVER_RELAY) to the redis:// URL every replica shares", s.replicas)
	}
	if s.relay != "" {
		if _, err := redis.ParseURL(s.relay); err != nil && !testBackend(s.relay) {
			return s, fmt.Errorf("server.relay: %v", err)
		}
		if key == "" {
			return s, errors.New("server.relay is set, and server.live_key isn't: each replica would sign its pages' join tokens with a key of its own, and a page reconnecting to another replica couldn't join — set server.live_key (SERVER_LIVE_KEY) to one secret of at least 32 bytes on every replica")
		}
	}
	if key != "" {
		if len(key) < minLiveKey {
			return s, fmt.Errorf("server.live_key is %d bytes: a key signing join tokens is at least %d", len(key), minLiveKey)
		}
		s.liveKey = []byte(key)
	}
	return s, nil
}

func configString(key string) (string, error) {
	v, ok, err := config.GetAs(key, reflect.TypeFor[string]())
	if err != nil || !ok {
		return "", err
	}
	return v.(string), nil
}

// backend is what replicas share: a channel every engine of the app
// receives (its own messages included) and keys taken once.
type backend interface {
	publish(ctx context.Context, payload []byte) error
	// subscribe calls deliver with each message, in order, until ctx ends
	// or the connection fails; subscribed once it is receiving.
	subscribe(ctx context.Context, subscribed func(), deliver func([]byte)) error
	// claim takes key for ttl unless it is taken: whether it took it.
	claim(ctx context.Context, key string, ttl time.Duration) (bool, error)
	close()
}

// dialBackend connects to the relay's URL; channel is the app's.
var dialBackend = func(ctx context.Context, rawURL, channel string) (backend, error) {
	if d := testBackends[schemeOf(rawURL)]; d != nil {
		return d(rawURL, channel), nil
	}
	o, err := redis.ParseURL(rawURL)
	if err != nil {
		return nil, err
	}
	cl, err := redis.Dial(ctx, o)
	if err != nil {
		return nil, fmt.Errorf("connecting to %s: %w", redis.Redact(rawURL), err)
	}
	return &redisBackend{o: o, cl: cl, channel: channel}, nil
}

// testBackends, set by tests, are in-process backends by URL scheme.
var testBackends = map[string]func(rawURL, channel string) backend{}

func testBackend(rawURL string) bool { return testBackends[schemeOf(rawURL)] != nil }

func schemeOf(rawURL string) string {
	s, _, _ := strings.Cut(rawURL, "://")
	return s
}

type redisBackend struct {
	o       redis.Options
	cl      *redis.Client
	channel string
}

func (b *redisBackend) publish(ctx context.Context, payload []byte) error {
	return b.cl.Publish(ctx, b.channel, payload)
}

func (b *redisBackend) subscribe(ctx context.Context, subscribed func(), deliver func([]byte)) error {
	return redis.Subscribe(ctx, b.o, b.channel, subscribed, deliver)
}

// claim takes key as a lease of the store seam's on the relay's
// connection (#226): SET NX PX, a holder of its own.
func (b *redisBackend) claim(ctx context.Context, key string, ttl time.Duration) (bool, error) {
	return store.NewRedis("", b.cl).Acquire(ctx, key, randomID(), ttl)
}

func (b *redisBackend) close() { b.cl.Close() }

// The presence exchange's timings: an engine states its members every
// presenceEvery, and another engine's are dropped when it isn't heard
// from for presenceTTL.
var (
	presenceEvery = 10 * time.Second
	presenceTTL   = 30 * time.Second
)

// relayQueue bounds the messages waiting to go out: past it a broadcast
// reaches this engine's pages only, and the drop is logged.
const relayQueue = 1024

// envelope is a message between replicas.
type envelope struct {
	Origin string `json:"o"`
	Kind   string `json:"k"`
	// broadcast: the topic and its message
	Topic string          `json:"t,omitempty"`
	Data  json.RawMessage `json:"d,omitempty"`
	// purge: the tags (none: every entry); forget: the shared cache's key
	Tags []string `json:"tags,omitempty"`
	Key  string   `json:"key,omitempty"`
	// presence: the origin's members by topic (an empty list: none now);
	// full: of every topic, a topic it doesn't list having none
	Presence map[string][]host.PresenceEntry `json:"p,omitempty"`
	Full     bool                            `json:"full,omitempty"`
}

// The envelopes' kinds.
const (
	kindBroadcast = "b"
	kindPurge     = "purge"
	kindForget    = "forget"
	kindPresence  = "presence"
	kindHello     = "hello"
	kindBye       = "bye"
)

// replicas is an engine's side of the backend: the app's web.Relay and
// CronLock, the invalidations it sends and takes, and the presence of the
// other engines.
type replicas struct {
	b      backend
	origin string // this engine's id on the channel
	prefix string // the app's keys' on the backend
	logf   func(format string, args ...any)

	// set before serving (bind)
	pres       *host.Presence
	purgeTopic func(topic string)  // a publish's purge, on this engine
	purgeTags  func(tags []string) // cache_purge's, on this engine
	forgetKey  func(key string)    // cache_delete's, on this engine

	mu      sync.Mutex
	deliver func(topic string, msg any) // the app's own pages (Subscribe)

	queue  chan envelope
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	// this engine's presence: the topics changed since the last message,
	// and a full statement asked for; flush is signalled when either is
	dmu   sync.Mutex
	dirty map[string]bool
	full  bool
	flush chan struct{}

	// the other engines' presence, by origin
	omu    sync.Mutex
	others map[string]*remotePresence
}

type remotePresence struct {
	seen   time.Time
	topics map[string][]host.PresenceEntry
}

func newReplicas(ctx context.Context, s replicaSettings, app string, logf func(string, ...any)) (*replicas, error) {
	b, err := dialBackend(ctx, s.relay, "vuka:"+app)
	if err != nil {
		return nil, fmt.Errorf("server.relay: %w", err)
	}
	r := &replicas{b: b, origin: randomID(), prefix: "vuka:" + app + ":", logf: logf,
		queue: make(chan envelope, relayQueue), dirty: map[string]bool{}, flush: make(chan struct{}, 1), others: map[string]*remotePresence{}}
	return r, nil
}

// options are the app's: the relay and the cron lock.
func (r *replicas) options() []web.Option {
	return []web.Option{web.WithRelay(r), web.Provide(func() web.CronLock { return cronLock{r} })}
}

// Subscribe is web.Relay's: deliver is the app's own pages'.
func (r *replicas) Subscribe(deliver func(topic string, msg any)) {
	r.mu.Lock()
	r.deliver = deliver
	r.mu.Unlock()
}

func (r *replicas) local(topic string, msg any) {
	r.mu.Lock()
	d := r.deliver
	r.mu.Unlock()
	if d != nil {
		d(topic, msg)
	}
}

// Publish is web.Relay's: the app's pages get msg at once, the other
// engines through the backend. A presence diff isn't relayed as it is:
// the topic's members are (stateTopic). The engine's own topics (a
// session's uploads) stay on it, but a shared component's broadcast goes.
func (r *replicas) Publish(_ context.Context, topic string, msg any) error {
	r.local(topic, msg)
	if of, ok := strings.CutPrefix(topic, host.PresenceTopic("")); ok {
		r.changed(of)
		return nil
	}
	if strings.HasPrefix(topic, "\x00") && !strings.HasPrefix(topic, host.SharedTopic("")) {
		return nil
	}
	data, err := json.Marshal(msg)
	if err != nil {
		r.logf("relay: a broadcast on %q stays on this engine: its message isn't JSON: %v", topic, err)
		return nil
	}
	r.send(envelope{Kind: kindBroadcast, Topic: topic, Data: data})
	return nil
}

// purged sends a cache_purge's tags to the other engines.
func (r *replicas) purged(tags []string) {
	if r != nil {
		r.send(envelope{Kind: kindPurge, Tags: tags})
	}
}

// forgot sends a cache_delete's key to the other engines.
func (r *replicas) forgot(key string) {
	if r != nil {
		r.send(envelope{Kind: kindForget, Key: key})
	}
}

func (r *replicas) send(env envelope) {
	env.Origin = r.origin
	select {
	case r.queue <- env:
	default:
		r.logf("relay: the queue is full: a %s message stays on this engine", env.Kind)
	}
}

// bind gives r the app's presence and this engine's invalidations.
func (r *replicas) bind(pres *host.Presence, purgeTopic func(string), purgeTags func([]string), forgetKey func(string)) {
	r.pres, r.purgeTopic, r.purgeTags, r.forgetKey = pres, purgeTopic, purgeTags, forgetKey
	pres.SetOthers(r.othersOf)
}

// start receives the channel — returning once it does, or failing when it
// can't within the timeout — and starts sending: a hello, which the other
// engines answer with their members, and this engine's.
func (r *replicas) start(timeout time.Duration) error {
	r.ctx, r.cancel = context.WithCancel(context.Background())
	subscribed := make(chan struct{})
	first := make(chan error, 1)
	r.wg.Add(3)
	go func() {
		defer r.wg.Done()
		once := sync.OnceFunc(func() { close(subscribed) })
		for attempt := 0; r.ctx.Err() == nil; attempt++ {
			err := r.b.subscribe(r.ctx, once, r.receive)
			if r.ctx.Err() != nil {
				return
			}
			if attempt == 0 {
				select {
				case <-subscribed:
				default:
					first <- err
					return
				}
			}
			r.logf("relay: the subscription ended (%v); trying again", err)
			select {
			case <-r.ctx.Done():
				return
			case <-time.After(time.Second):
			}
		}
	}()
	go r.sending()
	go r.stating()
	select {
	case <-subscribed:
	case err := <-first:
		r.close()
		return fmt.Errorf("server.relay: subscribing: %w", err)
	case <-time.After(timeout):
		r.close()
		return errors.New("server.relay: subscribing: no answer")
	}
	r.send(envelope{Kind: kindHello})
	r.stateAll()
	return nil
}

// close says goodbye — the other engines drop this one's members at once
// — and stops.
func (r *replicas) close() {
	if r == nil {
		return
	}
	if r.cancel == nil { // never started
		r.b.close()
		return
	}
	ctx, done := context.WithTimeout(context.Background(), time.Second)
	defer done()
	b, _ := json.Marshal(envelope{Origin: r.origin, Kind: kindBye})
	if r.ctx.Err() == nil {
		r.b.publish(ctx, b)
	}
	r.cancel()
	r.wg.Wait()
	r.b.close()
}

// sending publishes the queue in order.
func (r *replicas) sending() {
	defer r.wg.Done()
	for {
		select {
		case <-r.ctx.Done():
			return
		case env := <-r.queue:
			b, err := json.Marshal(env)
			if err != nil {
				r.logf("relay: a %s message: %v", env.Kind, err)
				continue
			}
			ctx, done := context.WithTimeout(r.ctx, 5*time.Second)
			if err := r.b.publish(ctx, b); err != nil && r.ctx.Err() == nil {
				r.logf("relay: publishing a %s message: %v", env.Kind, err)
			}
			done()
		}
	}
}

// changed marks a topic's members changed: stating sends them.
func (r *replicas) changed(topic string) {
	r.dmu.Lock()
	r.dirty[topic] = true
	r.dmu.Unlock()
	r.signal()
}

// stateAll asks stating to send every topic's members.
func (r *replicas) stateAll() {
	r.dmu.Lock()
	r.full = true
	r.dmu.Unlock()
	r.signal()
}

func (r *replicas) signal() {
	select {
	case r.flush <- struct{}{}:
	default:
	}
}

// stating sends this engine's members: a changed topic's when it changed
// (a burst of changes, one message), every topic's every presenceEvery
// and when another engine says hello; and drops the members of engines
// not heard from. Snapshots are taken and queued here alone, so the other
// engines get them in the order they were taken.
func (r *replicas) stating() {
	defer r.wg.Done()
	tick := time.NewTicker(presenceEvery)
	defer tick.Stop()
	for {
		select {
		case <-r.ctx.Done():
			return
		case <-tick.C:
			r.dmu.Lock()
			r.full = true
			r.dmu.Unlock()
			r.expire()
		case <-r.flush:
		}
		r.dmu.Lock()
		full, dirty := r.full, r.dirty
		r.full, r.dirty = false, map[string]bool{}
		r.dmu.Unlock()
		if !full && len(dirty) == 0 {
			continue
		}
		local := r.pres.Local()
		env := envelope{Kind: kindPresence, Full: full, Presence: local}
		if !full {
			env.Presence = make(map[string][]host.PresenceEntry, len(dirty))
			for t := range dirty {
				env.Presence[t] = local[t]
			}
		}
		for t, l := range env.Presence {
			if l == nil {
				env.Presence[t] = []host.PresenceEntry{}
			}
		}
		r.send(env)
	}
}

// receive takes a message from the channel.
func (r *replicas) receive(payload []byte) {
	var env envelope
	if err := json.Unmarshal(payload, &env); err != nil || env.Origin == r.origin || env.Origin == "" {
		return
	}
	if env.Kind != kindBye {
		r.heard(env.Origin)
	}
	switch env.Kind {
	case kindBroadcast:
		if env.Topic != "" {
			r.purgeTopic(env.Topic) // as the publishing engine did
		}
		var msg any = json.RawMessage(env.Data)
		if len(env.Data) == 0 {
			msg = nil
		}
		r.local(env.Topic, msg)
	case kindPurge:
		r.purgeTags(env.Tags)
	case kindForget:
		r.forgetKey(env.Key)
	case kindHello:
		r.stateAll()
	case kindPresence:
		r.applyPresence(env.Origin, env.Presence, env.Full)
	case kindBye:
		r.drop(env.Origin)
	}
}

func (r *replicas) heard(origin string) {
	r.omu.Lock()
	defer r.omu.Unlock()
	o := r.others[origin]
	if o == nil {
		o = &remotePresence{topics: map[string][]host.PresenceEntry{}}
		r.others[origin] = o
	}
	o.seen = time.Now()
}

// applyPresence takes another engine's members: the topics it lists, all
// of its topics when full. Each topic whose list changed is delivered to
// this engine's pages as a diff, as a change of its own is.
func (r *replicas) applyPresence(origin string, topics map[string][]host.PresenceEntry, full bool) {
	r.omu.Lock()
	o := r.others[origin]
	if o == nil {
		r.omu.Unlock()
		return // gone: its bye came first
	}
	diffs := map[string]host.PresenceDiff{}
	if full {
		for t, old := range o.topics {
			if _, ok := topics[t]; !ok {
				if d, ok := presenceDiff(old, nil); ok {
					diffs[t] = d
				}
				delete(o.topics, t)
			}
		}
	}
	for t, l := range topics {
		l = canonEntries(l)
		if d, ok := presenceDiff(o.topics[t], l); ok {
			diffs[t] = d
		}
		if len(l) == 0 {
			delete(o.topics, t)
		} else {
			o.topics[t] = l
		}
	}
	r.omu.Unlock()
	r.deliverDiffs(diffs)
}

// drop forgets an engine's members, delivering their leaving.
func (r *replicas) drop(origin string) {
	r.omu.Lock()
	o := r.others[origin]
	delete(r.others, origin)
	r.omu.Unlock()
	if o == nil {
		return
	}
	diffs := map[string]host.PresenceDiff{}
	for t, old := range o.topics {
		if d, ok := presenceDiff(old, nil); ok {
			diffs[t] = d
		}
	}
	r.deliverDiffs(diffs)
}

// expire drops the engines not heard from for presenceTTL.
func (r *replicas) expire() {
	r.omu.Lock()
	var gone []string
	for origin, o := range r.others {
		if time.Since(o.seen) >= presenceTTL {
			gone = append(gone, origin)
		}
	}
	r.omu.Unlock()
	for _, origin := range gone {
		r.logf("relay: an engine wasn't heard from for %s: its presence is dropped", presenceTTL)
		r.drop(origin)
	}
}

func (r *replicas) deliverDiffs(diffs map[string]host.PresenceDiff) {
	for _, t := range slices.Sorted(maps.Keys(diffs)) {
		r.local(host.PresenceTopic(t), diffs[t])
	}
}

// othersOf is the other engines' members of topic (host.Presence's
// SetOthers), engine by engine in a fixed order.
func (r *replicas) othersOf(topic string) []host.PresenceEntry {
	r.omu.Lock()
	defer r.omu.Unlock()
	var out []host.PresenceEntry
	for _, origin := range slices.Sorted(maps.Keys(r.others)) {
		out = append(out, r.others[origin].topics[topic]...)
	}
	return out
}

// canonEntries is a list as the engine keeps metas: canonical JSON values
// (host.Canon), as a result's tracks are.
func canonEntries(l []host.PresenceEntry) []host.PresenceEntry {
	out := make([]host.PresenceEntry, 0, len(l))
	for _, e := range l {
		if e.Key == "" || len(e.Metas) == 0 {
			continue
		}
		ms := make([]any, 0, len(e.Metas))
		for _, m := range e.Metas {
			if c, err := host.Canon(m); err == nil {
				ms = append(ms, c)
			}
		}
		out = append(out, host.PresenceEntry{Key: e.Key, Metas: ms})
	}
	return out
}

// presenceDiff is what changed from one list of an engine's to the next:
// by key, the metas that went and came (a meta counted as often as it is
// there).
func presenceDiff(old, new []host.PresenceEntry) (host.PresenceDiff, bool) {
	d := host.PresenceDiff{Joins: map[string]host.PresenceMetas{}, Leaves: map[string]host.PresenceMetas{}}
	byKey := func(l []host.PresenceEntry) map[string][]any {
		m := map[string][]any{}
		for _, e := range l {
			m[e.Key] = append(m[e.Key], e.Metas...)
		}
		return m
	}
	o, n := byKey(old), byKey(new)
	for k, metas := range o {
		if gone := subtract(metas, n[k]); len(gone) > 0 {
			d.Leaves[k] = host.PresenceMetas{Metas: gone}
		}
	}
	for k, metas := range n {
		if came := subtract(metas, o[k]); len(came) > 0 {
			d.Joins[k] = host.PresenceMetas{Metas: came}
		}
	}
	return d, len(d.Joins) > 0 || len(d.Leaves) > 0
}

// subtract is a without b's metas, each of b's taking one equal meta.
func subtract(a, b []any) []any {
	left := slices.Clone(b)
	var out []any
	for _, m := range a {
		i := slices.IndexFunc(left, func(x any) bool { return jsonEqualValue(x, m) })
		if i >= 0 {
			left = slices.Delete(left, i, i+1)
			continue
		}
		out = append(out, m)
	}
	return out
}

func jsonEqualValue(a, b any) bool {
	x, err1 := json.Marshal(a)
	y, err2 := json.Marshal(b)
	return err1 == nil && err2 == nil && string(x) == string(y)
}

// cronLock is the app's web.CronLock: a tick is claimed on the backend,
// once among the engines, for an hour.
type cronLock struct{ r *replicas }

func (l cronLock) Claim(ctx context.Context, name string, tick time.Time) (bool, error) {
	return l.r.b.claim(ctx, l.r.prefix+"cron:"+name+":"+tick.UTC().Format(time.RFC3339Nano), time.Hour)
}

// randomID is an engine's id on the channel.
func randomID() string {
	b := make([]byte, 8)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// purgeTags is a cache_purge's tags; deletedKey a cache_delete's key.
func purgeTags(params json.RawMessage) []string {
	var p purgeParams
	decodeParams(params, &p)
	return p.Tags
}

func deletedKey(params json.RawMessage) string {
	var p kvDeleteParams
	decodeParams(params, &p)
	return p.Key
}
