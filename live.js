// The Vuka live runtime: it connects a page rendered with stateful components
// to its session over a WebSocket (or, where none opens, an event stream and
// POSTs: openStream), sends the events its elements declare
// (data-vk-on-<event>), and morphs the page into what the server sends back,
// keeping focus, selection and what the user is typing. It also runs JS
// commands (data-vk-js-<event>): changes to the page made in the browser,
// with or without a live connection. Links marked data-vk-link move a live
// page to another URL over its connection, and a page that isn't live in
// place over HTTP.
(() => {
  "use strict";
  const script = document.currentScript;
  if (!script || window.vuka && window.vuka.connect) return;
  // hosted: the page lives in an element another framework owns (an Inertia
  // page component, say) and not in the document — attach gives it the
  // element, its token and the host's own navigation (visit, reload);
  // detach takes it away. The host owns the URL: no history, popstate or
  // scroll handling here, and a move to another page is the host's visit.
  const hosted = script.hasAttribute("data-vk-host");
  let hostEl = null, hostOpts = null;
  // in: the page lives in an element of the document that wraps it in other
  // markup (an app's root view around its page): the runtime patches that
  // element, never the body, and keeps the rest of the document as the app
  // made it. Unlike a hosted page, it owns the URL and history; the title
  // follows the page, in the format data-vk-title gives (%s is the page's).
  const inID = script.dataset.vkIn || "";
  const base = () => hostEl || inID && document.getElementById(inID) || document.body; // the element the page's markup is in
  const setTitle = (t) => {
    const f = script.dataset.vkTitle;
    document.title = f && t !== script.dataset.vkApp ? f.replace("%s", () => t) : t;
  };
  let live = script.hasAttribute("data-vk-token"); // a page with no live parts has none, until a navigation reaches one
  const src = new URL(script.src, location.href);
  const url = (src.protocol === "https:" ? "wss://" : "ws://") + src.host + src.pathname.replace(/\.js$/, "") + "?t=";
  const httpLive = src.origin + src.pathname.replace(/\.js$/, ""); // the stream's and its POSTs' (openStream)
  let token = script.dataset.vkToken || ""; // the page's: a navigation brings the next one
  let toolbar = script.dataset.vkToolbar; // development: the page's toolbar record, which the socket's messages join
  const build = script.dataset.vkBuildId || ""; // the build that rendered the page: a navigation over HTTP names it
  const root = script.dataset.vkRoot || "-"; // the page's root layout: a page under another is another document
  const httpEvents = script.dataset.vkEvents === "http"; // events go as POSTs on the page's URL (LiveEvents); the stream carries what comes down
  const dev = script.hasAttribute("data-vk-dev"); // rendered in development: say why a navigation loads in full
  const nobubble = new Set(["focus", "blur", "mouseenter", "mouseleave", "load", "error", "scroll", "viewporttop", "viewportbottom"]);
  const listening = new Set();
  const busy = new Map(); // ref → {el, form}: elements waiting for their reply
  const pending = new Map(); // el → {timer, msg}: debounced events
  const preds = new Map(); // ref → a sent push's predictions and hooks
  let rec = null; // what the running chain changed since its last push
  let ws = null, joined = false, ref = 0, attempt = 0, timer = 0, trees = null;

  // frameworkCSRF adds the token of a framework that guards the runtime's POSTs
  // itself (data-vk-csrf, LiveCSRF; a Laravel-style app's ValidateCSRFToken) to
  // headers h, read as each request goes out because a sign-in rotates it: the
  // XSRF-TOKEN cookie first (what axios sends), else the page's csrf-token meta
  // tag, else the value the page was rendered with. A request already carrying
  // the app's own X-CSRF-Token keeps it.
  function frameworkCSRF(h) {
    if (Object.keys(h).some((k) => k.toLowerCase() === "x-csrf-token")) return h;
    const c = typeof document.cookie === "string" && document.cookie.match(/(?:^|;\s*)XSRF-TOKEN=([^;]*)/);
    if (c) {
      try { h["X-XSRF-TOKEN"] = decodeURIComponent(c[1]); return h; } catch (_) {}
    }
    const m = document.querySelector && document.querySelector('meta[name="csrf-token"]');
    const t = m && m.content || script.dataset && script.dataset.vkCsrf;
    if (t) h["X-CSRF-TOKEN"] = t;
    return h;
  }

  const state = (s) => document.documentElement.setAttribute("data-vk-state", s);
  const emit = (name, detail) => document.dispatchEvent(new CustomEvent(name, { detail }));

  function connect() {
    clearTimeout(timer);
    state("connecting");
    const q = encodeURIComponent(token) + (toolbar ? "&tb=" + toolbar : "");
    const viaStream = httpEvents && canStream || streamNext();
    let opened = false, slow = 0;
    const sock = ws = viaStream ? openStream(q) : new WebSocket(url + q);
    // a socket a proxy holds without answering counts as failed after 5s,
    // when the stream is there to fall back on
    if (!viaStream && canStream) slow = setTimeout(() => { if (!opened) sock.close(); }, 5000);
    ws.onopen = () => { opened = true; clearTimeout(slow); if (!viaStream) socketOpened(); join(); };
    ws.onmessage = (e) => incoming(JSON.parse(e.data));
    ws.onclose = (e) => {
      clearTimeout(slow);
      if (!opened) connectFailed(viaStream);
      ws = null;
      joined = false;
      if (nav) return load(nav.href, nav.pop || nav.replace); // the page it was going to, the long way
      connLost();
      if (e.code === 4001) return reload(e.reason);
      if (e.code === 4002) return idle();
      if (e.code === 4004 || e.code === 1000) return state("closed");
      state("disconnected");
      timer = setTimeout(connect, Math.min(10000, 250 * 2 ** attempt++) * (0.5 + Math.random()));
    };
  }

  // connLost ends what waited on the connection: no reply comes.
  function connLost() {
    pending.forEach((p) => clearTimeout(p.timer));
    pending.clear();
    busy.forEach((b) => { release(b.el); if (b.held) b.held(); });
    busy.clear();
    edgeRefs.forEach((_, r) => edgeReplied(r));
    // an optimistic push waits for the next join: one queued is sent then,
    // one sent without a reply settles once the join's render has shown
    // what the server has (lostSettle)
    [...preds].forEach(([r, p]) => {
      if (!p.fx) return settle(r, true);
      if (!p.queued) { clearTimeout(p.timer); p.lost = true; }
    });
    replies.forEach((w) => w.reject(new Error("live: the connection closed")));
    replies.clear();
  }

  // The back/forward cache keeps no page with an open connection, so the
  // connection closes as the page is hidden — its handlers taken off first,
  // so the close is no lost connection to retry, and a navigation in flight
  // ends. A page shown again from the cache connects again at once, as a
  // reconnect: its token joins a fresh session, or (expired) is closed with
  // 4001 and the page recovers in place. One that wasn't connecting (closed
  // for good, or never live) stays as it was.
  let thaw = false;
  window.addEventListener("pagehide", () => {
    clearTimeout(timer);
    const st = document.documentElement.getAttribute("data-vk-state");
    thaw = live && (!!ws || st === "disconnected" || st === "connecting" || st === "idle");
    if (!ws) return;
    const s = ws;
    s.onopen = s.onmessage = s.onclose = null;
    try { s.close(1000); } catch (_) {}
    ws = null;
    joined = false;
    supersede();
    connLost();
    state("connecting");
  });
  window.addEventListener("pageshow", (e) => {
    if (!e.persisted || !thaw || ws) return;
    thaw = false;
    sleeping = false;
    attempt = 0;
    connect();
  });

  // join asks for the page in protocol v2 (render trees); a server that
  // doesn't speak it answers in v1 (HTML).
  // ext: the v2 extensions the runtime speaks — "stream", a stream
  // container's attributes as one compact dynamic (tree, streamAttrs).
  // build: the build that rendered the page; a server of another refuses it.
  const join = () => ws.send(JSON.stringify({ type: "join", ref: ++ref, v: 2, ext: ["stream"], ...(build && { build }) }));

  // The fallback transport (livesse.go): server-sent events down and fetch
  // POSTs up, carrying the socket's messages, for a network whose proxies
  // refuse WebSocket upgrades. The runtime takes it when the browser has no
  // WebSocket, and after 3 sockets in a row failed to open: one failure is a
  // server restarting or a network blip, which the socket's backoff rides
  // out, while three (about two seconds of backoff, or a proxy holding each
  // upgrade 5s) point at something on the way refusing the upgrade. Once on
  // the stream it tries a socket again at a reconnect 5 minutes after the
  // switch, and after a stream that failed to open too (the server was down,
  // not the upgrade refused); one more failed socket goes back to the
  // stream. The switch is remembered in the tab for those 5 minutes, so the
  // pages loaded after it don't each wait through three failed sockets. A
  // live navigation keeps its connection, whichever it is.
  const canStream = typeof EventSource === "function" && typeof fetch === "function";
  const streamFor = 300000;
  let wsFails = 0, streamAt = 0;
  if (canStream) {
    try { streamAt = +sessionStorage.getItem("vk-stream") || 0; } catch (_) {}
    if (Date.now() - streamAt < streamFor) wsFails = 3;
  }
  function streamNext() {
    if (!canStream) return false;
    if (typeof WebSocket !== "function") return true;
    if (wsFails < 3) return false;
    if (Date.now() - streamAt < streamFor) return true;
    wsFails = 2; // a socket again: one more failure goes back
    return false;
  }
  function connectFailed(viaStream) {
    if (!canStream) return;
    if (viaStream) return void (wsFails = 2);
    if (++wsFails < 3) return;
    streamAt = Date.now();
    try { sessionStorage.setItem("vk-stream", streamAt); } catch (_) {}
  }
  function socketOpened() {
    wsFails = 0;
    if (!streamAt) return;
    streamAt = 0;
    try { sessionStorage.removeItem("vk-stream"); } catch (_) {}
  }

  // openStream opens the fallback transport behind the part of a socket's
  // interface connect uses: onopen, onmessage, onclose with a code and a
  // reason, send and close. EventSource parses the stream, and every browser
  // with fetch ships it; it would reconnect by itself, which the runtime stops
  // at the first error so that its own backoff decides, as for a socket. The
  // server's close event carries the code a socket's close would (4001
  // reload, 4002 idle, …); a stream that ends without one, or a POST that
  // fails (409: the server no longer has the connection), closes as a lost
  // socket does (1006). Messages are POSTed one at a time, in order, which
  // keeps them in order on the server.
  // eventOf is the event message a stream's POST carries, null for any other
  // (a join, a navigation): only events ride the page's own route.
  function eventOf(body) {
    try {
      const m = JSON.parse(body);
      return m && m.type === "event" ? m : null;
    } catch (_) { return null; }
  }
  let eventsViaRuntime = false;

  // httpError tells the page its event's request was refused (401, 403, 419,
  // 429, a server error): the page's error path, as a patch error would,
  // and vk:http-error for the app to act on — to sign in again, say.
  function httpError(m, status, text) {
    let message = "";
    try { message = (JSON.parse(text) || {}).message || ""; } catch (_) {}
    message = message || {
      401: "Sign in to continue.",
      403: "You aren't allowed to do that.",
      419: "This page has expired: reload it and try again.",
      429: "Too many requests: wait a moment and try again.",
    }[status] || "The server answered " + status + ".";
    emit("vk:http-error", { status, message, ref: m.ref });
    incoming({ type: "error", ref: m.ref, error: message });
  }

  function openStream(q) {
    const t = { onopen: null, onmessage: null, onclose: null };
    const es = new EventSource(httpLive + "?transport=sse&t=" + q);
    const queue = [];
    let id = "", sending = false, done = false;
    const end = (code, reason) => {
      if (done) return;
      done = true;
      es.close();
      queue.length = 0;
      if (t.onclose) t.onclose({ code, reason: reason || "" });
    };
    const sent = () => { sending = false; queue.shift(); pump(); };
    const pump = () => {
      if (sending || done || !queue.length) return;
      sending = true;
      const body = queue[0], ev = httpEvents && !eventsViaRuntime && eventOf(body);
      const headers = { "Content-Type": "text/plain;charset=UTF-8" };
      if (ev) { headers["Vk-Event"] = id; headers["Accept"] = "application/json"; headers["X-Requested-With"] = "XMLHttpRequest"; }
      fetch(ev ? location.pathname + location.search : httpLive + "?c=" + encodeURIComponent(id), { method: "POST", body, headers: frameworkCSRF(headers), credentials: "same-origin", cache: "no-store" }).then((r) => {
        if (r.status === 204) return sent();
        if (ev && (r.status === 404 || r.status === 405)) { // the page's route takes no POST: the runtime's own route does
          eventsViaRuntime = true;
          console.warn("vuka: " + location.pathname + " takes no POST, so its events skip the route's middleware: register the page for POST too");
          sending = false;
          return pump();
        }
        if (ev && r.status !== 409) return r.text().then((txt) => { httpError(ev, r.status, txt); sent(); });
        sending = false;
        end(1006, "");
      }, () => { sending = false; end(1006, ""); });
    };
    es.addEventListener("ready", (e) => { id = JSON.parse(e.data).id; if (t.onopen) t.onopen(); });
    es.addEventListener("close", (e) => { const c = JSON.parse(e.data); end(c.code, c.reason); });
    es.onmessage = (e) => { if (!done && t.onmessage) t.onmessage(e); };
    es.onerror = () => end(1006, "");
    t.send = (s) => { if (!done) { queue.push(s); pump(); } };
    t.close = () => end(1006, "");
    return t;
  }

  // idle follows the server closing a page that sat idle (dropping its
  // session): it connects again at once when the page is in view, else
  // when it is shown again.
  let sleeping = false;
  function idle() {
    state("idle");
    if (document.visibilityState !== "hidden") return void connect();
    sleeping = true;
  }

  // reload fetches the page again for a fresh token: in place first
  // (recover), else the document — each at most once in 10s, the page
  // failing when the document loaded again in that time comes to it too.
  function reload(reason) {
    const now = Date.now();
    const last = (k) => { try { return +sessionStorage.getItem(k) || 0; } catch (_) { return 0; } };
    const stamp = (k) => { try { sessionStorage.setItem(k, now); } catch (_) {} };
    if (now - last("vk-reload") < 10000) {
      state("closed");
      return fail(reason || "live: the page can't reconnect");
    }
    if (hostOpts && hostOpts.reload) {
      stamp("vk-reload");
      return hostOpts.reload(reason);
    }
    if (build && typeof fetch === "function" && now - last("vk-recover") >= 10000) {
      stamp("vk-recover");
      return recover();
    }
    stamp("vk-reload");
    location.reload();
  }

  // incoming receives a message from the socket: a navigation's reply that
  // moves to another page through withTransition, the rest as they come,
  // after any a transition holds.
  function incoming(m) {
    if (transiting) return transiting.push(m);
    if (m.type === "patch" && !m.error && nav && m.ref === nav.ref && !nav.patch) return withTransition(() => receive(m));
    receive(m);
  }

  // recover loads the page again in place, as the reload command does: its
  // own URL fetched over HTTP (fetchGo, no-cache, the entry and scroll
  // kept), the body patched and the fresh token its reply carries joined.
  // The patch follows the morph's rules as any does — a form's unsaved
  // changes fare as in any patch. A reply that can't be patched, or isn't
  // a live page, loads the document (landed).
  function recover() {
    state("connecting");
    const u = httpURL(location.href);
    fetchGo(u, u.pathname + u.search, true, null, true, true, true).catch(() => {});
  }

  function receive(m) {
    replying = m.ref || 0;
    carried.clear();
    const b = m.ref && busy.get(m.ref), n = nav && m.ref === nav.ref ? nav : null;
    if (m.ref > answered) answered = m.ref; // the server handles messages in order: it has seen every one up to m.ref
    switch (m.type) {
      case "render":
        joined = true;
        attempt = 0;
        state("connected");
        document.documentElement.setAttribute("data-vk-protocol", m.trees ? "2" : "1");
        if (m.trees) {
          trees = tree();
          seeding = !joinedOnce;
          try { page(trees.apply(m.trees, true).c0); } catch (err) { fail("live: " + err.message); } finally { seeding = false; }
        } else {
          trees = null;
          seeding = !joinedOnce;
          try { page(m.html); } finally { seeding = false; }
        }
        joinedOnce = true;
        keepRemoved([base()]);
        markActive();
        emit("vk:patched", { ids: ["c0"], join: true });
        pushed(m.js);
        [...preds].forEach(([r, p]) => { if (p.lost) settle(r, true, null, "the connection closed before its reply"); });
        waiting.splice(0).forEach((f) => f());
        break;
      case "patch": {
        const checks = m.ref && !m.error ? predicted(preds.get(m.ref)) : null;
        if (m.ref) unlayer(preds.get(m.ref));
        let ups = m.updates || [];
        if (m.trees) {
          try {
            const html = trees.apply(m.trees, false);
            ups = m.trees.map((e) => ({ id: e.id, html: html[e.id] }));
          } catch (err) { // out of step with the server: start over
            fail("live: " + err.message);
            if (n) return load(n.href, n.pop || n.replace);
            joined = false;
            join();
            break;
          }
        }
        const done = [];
        outOfStep = false;
        if (n && !n.patch) { removed.length = 0; seenAsked.clear(); } // another page
        if (m.ref && !m.error) confirmRemoved(m.ref); // the push succeeded: what the server renders is the page's
        const applyAll = () => { for (const u of ups) if (!done.some((el) => el && el.isConnected && inside(el, byID(u.id)))) done.push(apply(u)); };
        n && !n.patch ? toPage(applyAll) : applyAll();
        keepRemoved(done);
        if (outOfStep && !n) { // a batch was lost: start over
          fail("live: a stream is out of step with the server");
          joined = false;
          join();
          break;
        }
        if (b && b.form && !m.error && b.form.isConnected && !b.form.hasAttribute("data-vk-form")) resetSent(b.form, b.shows);
        // a form that was a struct form when sent, and isn't now (a host
        // form whose errors its reply cleared), follows its reply too
        if (b && b.form && b.form.isConnected && (b.form.hasAttribute("data-vk-form") || b.vf) && !b.aborted) {
          if (b.reset) b.form.dispatchEvent(new CustomEvent("vkreset", { bubbles: true }));
          else submitted(b.form);
        }
        if (m.error) { unpredict(m.ref); fail(m.error, m.ref); }
        else checkFx(checks);
        if (n) arrived(n, m);
        else markActive();
        emit("vk:patched", { ids: ups.map((u) => u.id) });
        if (!m.error) pushed(m.js);
        break;
      }
      case "error":
        if (n) return load(n.href, n.pop || n.replace);
        unpredict(m.ref);
        fail(m.error, m.ref);
        break;
      case "redirect":
        if (b && b.form) leaving = true; // a submit's: its changes are saved
        load(m.url, n && (n.pop || n.replace));
        break;
    }
    if (b) {
      busy.delete(m.ref);
      release(b.el);
      if (b.held) b.held();
    }
    if (m.ref) edgeReplied(m.ref);
    if (m.ref && m.type !== "redirect") settle(m.ref, m.type === "error" || !!m.error, m.result, m.error);
    const w = m.ref && replies.get(m.ref);
    if (w) {
      replies.delete(m.ref);
      if (m.type === "error" || m.error) w.reject(new Error(m.error || "live: " + m.type));
      else w.resolve();
    }
  }

  // release ends an element's wait for a reply; one a busy command marked
  // stays busy until its mark is undone.
  // When the wait set aria-busy before the mark, the mark puts back none.
  function release(el) {
    const m = marked.get(el);
    if (!m) return el.removeAttribute("aria-busy");
    m.recs.forEach((r) => { if (r.el === el && r.name === "aria-busy") r.before = null; });
  }

  function fail(message, ref) {
    console.error("vuka:", message);
    emit("vk:error", { message, ref });
  }

  // page puts the page's HTML (a whole document, or the body's content) into
  // the body.
  function page(html) {
    quiet(() => pageIn(html));
  }

  function pageIn(html) {
    if (typeof html !== "string") return pageScoped(html.sk);
    let next;
    if (/<(html|body)[\s>]/i.test(html)) {
      const doc = new DOMParser().parseFromString(html, "text/html");
      if (!hosted) head(doc); // a hosted page leaves the document's head to its host
      next = doc.body;
    } else {
      next = fragment(html);
    }
    listenIn(html);
    children(base(), next);
    bindIn(base(), html);
  }

  // head takes a page's title, and the elements of its head the document
  // lacks (a stylesheet, a script — run once added — a meta tag).
  function head(doc) {
    if (doc.querySelector("title") && (inID ? nav : doc.title !== document.title)) setTitle(doc.title); // in an element, the document's own title stays but for a navigation
    const have = new Set(Array.from(document.head.children, (e) => e.outerHTML));
    for (const e of Array.from(doc.head.children)) {
      if (e.tagName === "TITLE" || have.has(e.outerHTML)) continue;
      let n = document.importNode(e, true);
      if (e.tagName === "SCRIPT") {
        n = document.createElement("script");
        for (const a of e.attributes) n.setAttribute(a.name, a.value);
        n.textContent = e.textContent;
      }
      document.head.appendChild(n);
    }
  }

  const byID = (id) => id === "c0" ? base() : document.querySelector('[data-vk-id="' + id + '"]');

  // apply morphs an instance into its new HTML and returns its element.
  function apply(u) {
    if (u.id === "c0") return page(u.html), base();
    return quiet(() => applyIn(u));
  }

  function applyIn(u) {
    const el = byID(u.id);
    if (typeof u.html !== "string") return applyScoped(u, el);
    const next = fragment(u.html).firstElementChild;
    listenIn(u.html);
    if (el && next) morph(el, next);
    const now = el && el.isConnected ? el : byID(u.id);
    bindIn(now, u.html);
    return now;
  }

  function fragment(html) {
    const t = document.createElement("template");
    t.innerHTML = html;
    return t.content;
  }

  // Events: one capturing listener on the document per event type the pages
  // name, finding the nearest element whose data-vk-js-<type> (JS commands)
  // or data-vk-on-<type> (a handler on the server) handles it. An element
  // with both runs its commands first; a confirm the user declines among
  // them keeps the event from the server.
  function listenIn(html) {
    for (const m of html.matchAll(/ data-vk-(?:on|js)-([\w-]+)=/g)) {
      if (listening.has(m[1])) continue;
      listening.add(m[1]);
      document.addEventListener(m[1], handle, true);
    }
  }

  function owner(el, type) {
    const on = "data-vk-on-" + type, js = "data-vk-js-" + type;
    if (!el) return null;
    if (nobubble.has(type)) return el.hasAttribute(on) || el.hasAttribute(js) ? el : null;
    return up(el, "[" + on + "],[" + js + "]");
  }

  // prevent keeps an event the server answers from doing what the browser
  // would: a submit, a link followed, a form's button submitting it.
  function prevent(el, e) {
    if (e.type === "submit" || e.type === "click" && (el.tagName === "A" ||
        el.tagName === "BUTTON" && el.form && !el.form.hasAttribute("data-vk-on-submit"))) e.preventDefault();
  }

  function handle(e) {
    const t = e.target instanceof Element ? e.target : e.target && e.target.parentElement;
    const el = owner(t, e.type);
    // A field's own handler (<input model={…} onChange={…}>, a <fieldset
    // for> with onChange) runs after its struct form's: the form takes the
    // new value first, as if the field had none.
    const vf = el && el.tagName !== "FORM" && t.closest && t.closest("form[data-vk-form]");
    if (vf && vf.contains(el) && e.type !== "submit" && vf.hasAttribute("data-vk-on-" + e.type)) handleAt(vf, t, e);
    handleAt(el, t, e);
  }

  function handleAt(el, t, e) {
    if (!el || el.hasAttribute("data-vk-js-" + e.type) && commands(el, e) === false) return;
    if (!el.hasAttribute("data-vk-on-" + e.type)) return;
    const vf = el.tagName === "FORM" && el.hasAttribute("data-vk-form") ? el : null;
    if (vf && e.type === "submit" && !joined) return; // no connection: the form posts to the page
    prevent(el, e);
    const keys = el.getAttribute("data-vk-key");
    if (keys && e.key !== undefined && !keys.split(/\s+/).includes(e.key)) return;
    if (!joined) return; // the join's render will replace what was clicked
    const msg = { type: "event", target: el.getAttribute("data-vk-on-" + e.type), event: e.type };
    if (typeof e.key === "string") msg.key = e.key;
    const v = edge(e.type) ? e.detail && e.detail.key : valueOf(el);
    if (v !== undefined) msg.value = v;
    if (vf) {
      if (!formEvent(vf, t, e, msg)) return;
      if (e.type !== "input" && e.type !== "submit") { // leaving a field, a choice: at once
        flush();
        return void send(msg);
      }
    } else if (e.type === "submit") msg.form = formOf(e.target.closest("form") || el, e.submitter);
    const wait = +el.getAttribute("data-vk-debounce");
    if (wait > 0 && e.type !== "submit") {
      const p = pending.get(el);
      if (p) clearTimeout(p.timer);
      pending.set(el, { msg, timer: setTimeout(() => { pending.delete(el); send(msg); }, wait) });
      return;
    }
    flush();
    const r = send(msg, el, e.type === "submit" ? e.target.closest("form") : null);
    if (r && edge(e.type)) edgeSent(el, e.type, r, msg.value);
  }

  // Struct forms (<ui.Form for>, data-vk-form): the server decides what
  // shows of their checks, from what the runtime tells it — which fields the
  // visitor used (left with something in them, or changed while showing an
  // error), kept in the form's _vk_used field, and a sequence number on each
  // change, so a change arriving after a submit can't undo its reply. A
  // model.lazy field (data-vk-lazy) syncs on change, not on input. A submit
  // sent while one is in flight is dropped (data-vk-submit="prevent", the
  // default), sent with the first's reply ignored ("abort"), or sent
  // ("allow").
  let formSeq = 0;
  const filled = (f) => checkable(f) ? f.checked : f.value !== "";

  function formEvent(form, t, e, msg) {
    const f = t && isField(t) && t.form === form ? t : null;
    if (e.type === "input" && f && f.hasAttribute("data-vk-lazy")) return false;
    if (e.type === "change" && f && !checkable(f) && f.tagName !== "SELECT" && !f.hasAttribute("data-vk-lazy")) return false; // focusout sends it
    if (f && f.name && (e.type === "focusout" && filled(f) || f.getAttribute("aria-invalid") === "true" || e.type === "change" && checkable(f))) {
      const used = form.querySelector('input[name="_vk_used"]');
      if (used) {
        const names = used.value ? used.value.split(",") : [];
        if (!names.includes(f.name)) used.value = names.concat(f.name).join(",");
      }
    }
    if (e.type === "submit") {
      const policy = form.getAttribute("data-vk-submit") || "prevent";
      for (const b of busy.values()) {
        if (b.form !== form) continue;
        if (policy === "prevent") return false;
        if (policy === "abort") b.aborted = true;
      }
    }
    msg.form = formOf(form, e.type === "submit" ? e.submitter : undefined);
    msg.form._vk_seq = [String(++formSeq)];
    return true;
  }

  // resetSent resets a form once its submit succeeded: all of it, or,
  // when the visitor changed fields since it was sent (typing the next
  // message), the other fields only.
  function resetSent(form, shows) {
    const els = form.elements ? Array.from(form.elements) : [];
    const changed = els.filter((c, i) => isField(c) && (!shows || shows[i] !== fieldShows(c)));
    if (!changed.length || !shows || shows.length !== els.length) return void form.reset();
    for (const c of els) {
      if (!isField(c) || changed.includes(c)) continue;
      if (checkable(c)) c.checked = c.defaultChecked;
      else if (c.tagName === "SELECT") {
        let any = false;
        for (const o of c.options) any = (o.selected = o.defaultSelected) || any;
        if (!any && !c.multiple && c.options.length) c.selectedIndex = 0;
      } else if (c.type !== "hidden" && c.value !== c.defaultValue) c.value = c.defaultValue;
    }
  }

  // submitted follows a struct form's submit reply: a failed submit moves
  // focus to the error summary (or the first field in error) and starts the
  // page's title with "Error: "; a successful one takes the prefix off.
  function submitted(form) {
    const id = form.getAttribute("data-vk-form");
    const bad = document.getElementById(id + "-summary") || form.querySelector('[aria-invalid="true"]');
    const t = document.title;
    // a stream row's form takes focus only from itself, or from nowhere: the
    // visitor may be typing in another row's while its reply comes
    const f = document.activeElement, mine = !form.hasAttribute("data-vk-row-form") || !f || f === document.body || form.contains(f);
    if (bad) {
      if (mine) bad.focus();
      if (!t.startsWith("Error: ")) document.title = "Error: " + t;
    } else if (t.startsWith("Error: ")) document.title = t.slice(7);
    // the form's onSuccess or onError commands (data-vk-js-vksuccess, -vkerror)
    form.dispatchEvent(new CustomEvent(bad ? "vkerror" : "vksuccess", { bubbles: true }));
  }

  // Reset: a struct form's reset (a <button type="reset">) is the
  // server's: the runtime sends it as a submit with the intent "reset",
  // the form's loaded values come back in the reply, and then its onReset
  // commands run (vkreset). Without a connection the browser resets it.
  document.addEventListener("reset", (e) => {
    const form = e.target;
    if (!joined || !form || form.tagName !== "FORM" || !form.hasAttribute("data-vk-form") || !form.hasAttribute("data-vk-on-submit")) return;
    e.preventDefault();
    const msg = { type: "event", target: form.getAttribute("data-vk-on-submit"), event: "submit", form: formOf(form) };
    msg.form._vk_intent = ["reset"];
    lastSubmitter = null;
    flush();
    const r = send(msg, form, form);
    const b = r && busy.get(r);
    if (b) b.reset = true;
  }, true);

  // An error summary's links move focus to the field, its label in view.
  document.addEventListener("click", (e) => {
    const a = e.target instanceof Element && e.target.closest("[data-vk-summary] a[href^='#']");
    if (!a || e.button || e.metaKey || e.ctrlKey || e.shiftKey) return;
    const el = document.getElementById(decodeURIComponent(a.getAttribute("href").slice(1)));
    if (!el) return;
    e.preventDefault();
    const label = el.id && document.querySelector('label[for="' + CSS.escape(el.id) + '"]');
    const legend = el.closest("fieldset") && el.closest("fieldset").querySelector("legend");
    (legend || label || el).scrollIntoView();
    el.focus({ preventScroll: true });
  });

  // Leaving with unsaved changes: a form with data-vk-confirm-leave has
  // changes not saved while the server says so (data-vk-dirty: its values
  // differ from the ones it was loaded with) or one of its fields shows
  // what the server didn't send it. The browser asks before the page goes
  // (beforeunload), and the runtime before a link or navigate moves it;
  // a form's own submit leaves without asking.
  let leaving = false;
  function differs(el) {
    if (checkable(el)) return el.checked !== el.hasAttribute("checked");
    if (el.tagName === "SELECT") {
      const marked = Array.from(el.options).filter((o) => o.hasAttribute("selected"));
      if (!marked.length && !el.multiple) return el.selectedIndex > 0;
      return Array.from(el.options).some((o) => o.selected !== o.hasAttribute("selected"));
    }
    return el.value !== (el.tagName === "TEXTAREA" ? el.textContent : el.getAttribute("value") || "");
  }
  function unsaved() {
    for (const f of document.querySelectorAll("form[data-vk-confirm-leave]")) {
      if (f.hasAttribute("data-vk-dirty")) return f;
      for (const el of f.elements) if (isField(el) && el.name && el.type !== "hidden" && !el.disabled && differs(el)) return f;
    }
    return null;
  }
  // confirmLeave asks the visitor whether to leave a form's changes; true
  // to go on.
  function confirmLeave() {
    const f = unsaved();
    if (!f || window.confirm(f.getAttribute("data-vk-confirm-leave"))) {
      if (f) leaving = true;
      return true;
    }
    return false;
  }
  // The browser's own prompt listens only while a form asks for it (or a
  // field of one is edited): a beforeunload listener keeps a page out of
  // some browsers' back/forward cache.
  const onLeave = (e) => {
    if (leaving || !unsaved()) return;
    e.preventDefault();
    e.returnValue = "";
  };
  let guarding = false;
  function guardLeave(on) {
    if (on === guarding) return;
    guarding = on;
    window[on ? "addEventListener" : "removeEventListener"]("beforeunload", onLeave);
  }
  const leaveForms = () => { if (document.querySelector) guardLeave(!!document.querySelector("form[data-vk-confirm-leave]")); };
  document.addEventListener("vk:patched", leaveForms);
  const leaveField = (e) => { if (!guarding && e.target instanceof Element && e.target.closest("form[data-vk-confirm-leave]")) guardLeave(true); };
  document.addEventListener("input", leaveField, true);
  document.addEventListener("change", leaveField, true);
  leaveForms();
  window.addEventListener("pageshow", () => { leaving = false; });
  document.addEventListener("submit", (e) => { if (!e.defaultPrevented) leaving = true; }); // a form posting: the page goes on purpose

  // Saved: a form saved in the last 2s (data-vk-saved, the ms left) asks
  // the server again once the time is up, so what Saved showed goes.
  document.addEventListener("vk:patched", () => {
    document.querySelectorAll("form[data-vk-saved]").forEach((f) => {
      const ms = f.getAttribute("data-vk-saved");
      if (f.vkSaved && f.vkSaved.ms === ms) return;
      if (f.vkSaved) clearTimeout(f.vkSaved.timer);
      f.vkSaved = { ms, timer: setTimeout(() => {
        f.vkSaved = null;
        if (f.isConnected && f.hasAttribute("data-vk-saved")) f.dispatchEvent(new CustomEvent("vksaved", { bubbles: true }));
      }, +ms) };
    });
  });

  // Shown: a form rendered hidden (data-vk-init) waiting for its form
  // type's Init, and a lazy region (<vk-lazy>, ui.Lazy) waiting for its
  // content, ask for it once the browser first shows them — opened, their
  // tab chosen — busy until the reply: a vkinit event on a live page; on one
  // that isn't, a GET of the page with Vk-Lazy naming the region
  // (data-vk-region), whose reply takes its place. An event sent while one
  // shows carries it (shown) instead: its reply renders it, and no vkinit
  // follows. While an event is unanswered they wait: its reply may render
  // them ready (a Load in the event that showed the form). A region with
  // data-vk-each asks again each time it shows after being hidden. They are
  // looked at when they may have shown: an attribute changed, a patch, in
  // view.
  const waits = new Map(); // element → the elements watched in view for it
  const inView0 = typeof IntersectionObserver === "function" ? new IntersectionObserver((es) => es.forEach((e) => {
    for (const [el, ts] of waits) if (ts.includes(e.target)) ask(el);
  })) : null;
  const changes = typeof MutationObserver === "function" ? new MutationObserver(() => checkShown()) : null;
  let watchingShown = false;
  function shows(el) {
    if (el.getClientRects().length) return true; // a <vk-lazy> is display: contents: its content's boxes
    if (typeof document.createRange !== "function") return false;
    const r = document.createRange();
    r.selectNodeContents(el);
    return r.getClientRects().length > 0;
  }
  function unwait(el) {
    if (inView0) (waits.get(el) || []).forEach((t) => inView0.unobserve(t));
    if (seenIO) (waits.get(el) || []).forEach((t) => seenIO.unobserve(t));
    waits.delete(el);
  }
  // seenOf: a region marked data-vk-when-seen (ui.Lazy's seen) isn't due
  // until it scrolls near the viewport, which the seen observer notes on
  // it; without IntersectionObserver it is due as soon as it shows.
  const seenOf = (el) => !el.hasAttribute("data-vk-when-seen") || !seenIO || el.vkSeen === true;
  // due reports whether el asks now, noting what it saw.
  function due(el) {
    if (!el.isConnected) return void unwait(el);
    if (el.hasAttribute("data-vk-init")) return !el.vkInit && shows(el) && seenOf(el);
    if (!el.hasAttribute("data-vk-each")) return void unwait(el);
    if (!shows(el)) {
      if (el.vkShown) el.vkHid = true;
      return false;
    }
    el.vkShown = true;
    return !!el.vkHid;
  }
  const claimShown = (el) => { el.vkInit = true; el.vkHid = false; };
  function ask(el) {
    if (!due(el)) return;
    if (live) {
      if (!joined || ref > answered || !el.hasAttribute("data-vk-on-vkinit")) return; // looked at again once the reply is in
      claimShown(el);
      return void el.dispatchEvent(new CustomEvent("vkinit", { bubbles: true }));
    }
    const id = el.getAttribute("data-vk-region");
    if (id === null || typeof fetch !== "function") return;
    claimShown(el);
    region(el, id);
  }
  // shownWith is the vkinit handlers of the elements showing as an event is
  // sent, which it carries.
  function shownWith() {
    const out = [];
    for (const el of Array.from(waits.keys())) if (el.hasAttribute("data-vk-on-vkinit") && due(el)) { claimShown(el); out.push(el.getAttribute("data-vk-on-vkinit")); }
    return out;
  }
  function checkShown() {
    Array.from(waits.keys()).forEach(ask);
    if (!changes) return;
    if (waits.size && !watchingShown) changes.observe(document.documentElement, { attributes: true, subtree: true, attributeFilter: ["hidden", "style", "class", "open"] });
    else if (!waits.size && watchingShown) changes.disconnect();
    watchingShown = waits.size > 0;
  }
  function watchShown() {
    if (!document.querySelectorAll) return;
    document.querySelectorAll("[data-vk-init], vk-lazy[data-vk-each]").forEach((el) => {
      if (waits.has(el)) return;
      const ts = [el, ...Array.from(el.children)];
      waits.set(el, ts);
      if (inView0) ts.forEach((t) => inView0.observe(t));
      if (seenIO && el.hasAttribute("data-vk-when-seen") && !el.vkSeen) ts.forEach((t) => seenIO.observe(t));
    });
    checkShown();
  }
  // region asks a page that isn't live for one of its regions, and puts
  // the reply in its place; a failure shows in the region (a form stays as
  // it is, without its Init).
  function region(el, id) {
    const failed = () => quiet(() => {
      el.removeAttribute("aria-busy");
      if (el.tagName === "VK-LAZY") el.innerHTML = partFailed;
    });
    fetch(location.pathname + location.search, { headers: { "Vk-Lazy": id }, credentials: "same-origin", cache: "no-store" }).then((res) => {
      if (res.status !== 200 || !res.headers.get("Vk-Lazy")) return failed();
      return res.text().then((html) => {
        if (!el.isConnected) return;
        const p = el.parentNode;
        quiet(() => {
          listenIn(html);
          el.replaceWith(fragment(html));
          bindIn(p, html);
        });
        unwait(el);
        watchShown();
        emit("vk:region", { id });
      });
    }).catch(failed);
  }
  document.addEventListener("vk:patched", watchShown);

  // Checks before a submit sent without a connection: the rules a control's
  // data-vk-check lists — the field's own, in the server's order, with the
  // server's messages — run in the browser, and a submit breaking one shows
  // its errors and summary as the server's 422 would, without the round
  // trip. Only what the browser decides exactly as the server is checked:
  // a value it can't read the same way (letters in a number, a character
  // not a digit where only digits go) is the server's to judge, and the
  // server judges every submit that goes.
  const goSpace = new RegExp("^[\\t\\n\\v\\f\\r \\u0085\\u00a0\\u1680\\u2000-\\u200a\\u2028\\u2029\\u202f\\u205f\\u3000]+|[\\t\\n\\v\\f\\r \\u0085\\u00a0\\u1680\\u2000-\\u200a\\u2028\\u2029\\u202f\\u205f\\u3000]+$", "g");
  function checkValue(form, el, name, spec) {
    const all = Array.from(form.elements).filter((x) => x.name === name && !x.disabled);
    const clean = (v) => spec.t ? v.replace(goSpace, "") : v;
    if (spec.k === "b") return all.some((x) => checkable(x) && x.checked);
    if (spec.k === "l") {
      const out = [];
      for (const x of all) {
        if (checkable(x)) { if (x.checked) out.push(clean(x.value)); }
        else if (x.tagName === "SELECT") for (const o of x.selectedOptions) out.push(clean(o.value));
      }
      return out.filter((v) => v !== "");
    }
    const choices = all.filter(checkable);
    if (choices.length) {
      const c = choices.find((x) => x.checked);
      return clean(c ? c.value : "");
    }
    return all.length ? clean(all[all.length - 1].value) : "";
  }
  const numberRe = { i: /^[+-]?\d+$/, u: /^\+?\d+$/, f: /^[+-]?(\d+\.?\d*|\.\d+)([eE][+-]?\d+)?$/ };
  // verdict is the first rule of spec the value breaks, null when it breaks
  // none, undefined when the browser can't tell.
  function verdict(form, el, name, spec) {
    const v = checkValue(form, el, name, spec);
    let size = 0, zero = false;
    switch (spec.k) {
      case "b": zero = !v; break;
      case "l": size = v.length; zero = !size; break;
      case "s":
        if (spec.d && !/^[\p{Nd} ]*$/u.test(v)) return undefined;
        size = Array.from(v).length;
        zero = v === "";
        break;
      default: {
        const t = v.replace(/,/g, "");
        if (t === "") { size = 0; zero = true; break; }
        if (!numberRe[spec.k] || !numberRe[spec.k].test(t)) return undefined;
        size = Number(t);
        if (spec.k !== "f" && !Number.isSafeInteger(size)) return undefined;
        zero = size === 0;
      }
    }
    for (const r of spec.r || []) {
      const p = r[1];
      switch (r[0]) {
        case "omitempty": if (zero) return null; break;
        case "required": if (zero) return r; break;
        case "email": {
          if (v === "") break;
          const at = v.lastIndexOf("@");
          if (at <= 0 || !v.slice(at + 1).includes(".")) return r;
          break;
        }
        case "oneof": if (!p.includes(v)) return r; break;
        case "min": if (spec.k !== "b" && size < p) return r; break;
        case "max": if (spec.k !== "b" && size > p) return r; break;
        case "len": if (spec.k !== "b" && size !== p) return r; break;
        default: return undefined;
      }
    }
    return null;
  }
  const formWords = (form) => { try { return JSON.parse(form.getAttribute("data-vk-words") || "{}"); } catch (_) { return {}; } };
  // the control a check's element stands for (a group's first) and where
  // its error goes: before the control, or the group's choices
  function checkSite(el) {
    if (isField(el)) return { ctl: el, before: el.closest(".vk-check") || el, link: el };
    const ctl = el.querySelector("input,select,textarea");
    return { ctl, before: el.querySelector(".vk-choices") || el, link: el };
  }
  function clientErrors(form) {
    form.querySelectorAll("[data-vk-client]").forEach((p) => dropClient(p));
  }
  function dropClient(p) { return quiet(() => dropClientIn(p)); }
  function dropClientIn(p) {
    const at = p.vkAt || {};
    if (at.described) {
      const ids = (at.described.getAttribute("aria-describedby") || "").split(/\s+/).filter((id) => id && id !== p.id);
      ids.length ? at.described.setAttribute("aria-describedby", ids.join(" ")) : at.described.removeAttribute("aria-describedby");
    }
    if (at.invalid) at.invalid.removeAttribute("aria-invalid");
    if (at.group) at.group.classList.remove("vk-field--invalid");
    if (at.server) p.replaceWith(at.server);
    else p.remove();
  }
  function showClient(form, el, rule) { return quiet(() => showClientIn(form, el, rule)); }
  function showClientIn(form, el, rule) {
    const site = checkSite(el);
    if (!site.ctl || !site.before.parentNode) return null;
    const id = site.ctl.id || "";
    const p = document.createElement("p");
    p.className = "vk-field__error";
    p.id = id + "-error";
    p.setAttribute("data-vk-error", rule[3] || "");
    p.setAttribute("data-vk-client", "");
    const sr = document.createElement("span");
    sr.className = "vk-sr-only";
    sr.textContent = formWords(form).error || "Error:";
    p.append(sr, " " + rule[2]);
    const at = p.vkAt = {};
    const old = id && document.getElementById(id + "-error");
    if (old && form.contains(old)) {
      at.server = old;
      old.replaceWith(p);
    } else {
      site.before.parentNode.insertBefore(p, site.before);
      const d = isField(el) ? site.ctl : el;
      const ids = (d.getAttribute("aria-describedby") || "").split(/\s+/).filter(Boolean);
      if (!ids.includes(p.id)) { d.setAttribute("aria-describedby", ids.concat(p.id).join(" ")); at.described = d; }
    }
    if (isField(el) && site.ctl.getAttribute("aria-invalid") !== "true") { site.ctl.setAttribute("aria-invalid", "true"); at.invalid = site.ctl; }
    const g = el.closest(".vk-field");
    if (g && !g.classList.contains("vk-field--invalid")) { g.classList.add("vk-field--invalid"); at.group = g; }
    return { id, text: rule[2] };
  }
  function precheck(form) { return quiet(() => precheckIn(form)); }
  function precheckIn(form) {
    clientErrors(form);
    const shown = [];
    for (const el of form.querySelectorAll("[data-vk-check]")) {
      let spec;
      try { spec = JSON.parse(el.getAttribute("data-vk-check")); } catch (_) { continue; }
      const name = el.getAttribute("data-vk-name") || el.name;
      const r = name && verdict(form, el, name, spec);
      if (!r) continue;
      const s = showClient(form, el, r);
      if (s) shown.push(s);
    }
    if (!shown.length) return true;
    const id = form.getAttribute("data-vk-form"), w = formWords(form);
    const old = document.getElementById(id + "-summary");
    const sum = document.createElement("div");
    sum.className = "vk-summary";
    sum.id = id + "-summary";
    sum.tabIndex = -1;
    sum.setAttribute("data-vk-summary", "");
    sum.setAttribute("data-vk-client", "");
    const alert = document.createElement("div"), h = document.createElement("h2"), ul = document.createElement("ul");
    alert.setAttribute("role", "alert");
    h.className = "vk-summary__title";
    h.textContent = w.problem || "There is a problem";
    ul.className = "vk-summary__list";
    for (const s of shown) {
      const li = document.createElement("li"), a = document.createElement("a");
      a.href = "#" + s.id;
      a.textContent = s.text;
      li.append(a);
      ul.append(li);
    }
    alert.append(h, ul);
    sum.append(alert);
    if (old && form.contains(old)) {
      sum.vkAt = { server: old };
      old.replaceWith(sum);
    } else {
      let at = form.firstChild;
      while (at && (at.nodeType !== 1 || at.tagName === "INPUT" && at.type === "hidden")) at = at.nextSibling;
      form.insertBefore(sum, at);
    }
    sum.focus();
    if (!document.title.startsWith("Error: ")) document.title = "Error: " + document.title;
    form.dispatchEvent(new CustomEvent("vkinvalid", { bubbles: true })); // the form's onInvalid commands
    return false;
  }
  document.addEventListener("submit", (e) => {
    const form = e.target;
    if (joined || !form || form.tagName !== "FORM" || !form.hasAttribute("data-vk-form")) return;
    if (e.submitter && e.submitter.name === "_vk_intent") return;
    if (precheck(form)) return;
    e.preventDefault();
    e.stopImmediatePropagation();
    // the browser's checks answer this submit: a field's check waiting or
    // on its way (sent as the field was left for the button) would put
    // back what they replaced
    clearTimeout(form.vkCheckTimer);
    form.vkSeq = (form.vkSeq || 0) + 1;
  }, true);
  // a field showing a check's error drops it once it passes
  const recheck = (e) => {
    const t = e.target;
    if (joined || !(t instanceof Element) || !isField(t) || !t.form || !t.form.hasAttribute("data-vk-form")) return;
    const el = t.hasAttribute("data-vk-check") ? t : t.closest("[data-vk-check]");
    const site = el && checkSite(el);
    const err = site && site.ctl && document.getElementById(site.ctl.id + "-error");
    if (!err || !err.hasAttribute("data-vk-client")) return;
    let spec;
    try { spec = JSON.parse(el.getAttribute("data-vk-check")); } catch (_) { return; }
    if (verdict(t.form, el, el.getAttribute("data-vk-name") || el.name, spec) === null) dropClient(err);
  };
  document.addEventListener("input", recheck, true);
  document.addEventListener("change", recheck, true);

  // Forms over HTTP (data-vk-http): a struct form on a page that isn't
  // live posts to its page with fetch. Its checks run as on a live page —
  // a field left filled, typing in one showing an error, a choice made —
  // sending the form with _vk_check (nothing saved), and its submit sends
  // it as a plain POST would. The page answers JSON (Vk-Form): the form's
  // errors, which go in place — each field's error, aria-invalid, the
  // summary — without a field's value, focus or caret touched; or, the
  // submit succeeded, where to go, a navigation as a link's. Any other
  // reply is shown as the page it is.
  const httpForm = (f) => f instanceof Element && f.tagName === "FORM" && f.hasAttribute("data-vk-http");
  const fieldError = (form, ctl) => { const p = ctl && ctl.id && document.getElementById(ctl.id + "-error"); return p && form.contains(p) ? p : null; };
  function markUsed(form, f) {
    const used = form.querySelector('input[name="_vk_used"]');
    if (!used || !f.name) return;
    const names = used.value ? used.value.split(",") : [];
    if (!names.includes(f.name)) used.value = names.concat(f.name).join(",");
  }
  function httpCheck(e) {
    const f = e.target;
    if (!(f instanceof Element) || !isField(f) || !f.name || f.type === "hidden" || !httpForm(f.form) || !f.form.hasAttribute("data-vk-checks")) return;
    const form = f.form, shows = f.getAttribute("aria-invalid") === "true" || !!fieldError(form, f);
    if (e.type === "input" && !(shows && !f.hasAttribute("data-vk-lazy"))) return;
    if (e.type === "change" && !checkable(f) && f.tagName !== "SELECT") return; // focusout sends it
    if (e.type === "focusout" && !filled(f) && !shows) return;
    markUsed(form, f);
    clearTimeout(form.vkCheckTimer);
    const wait = e.type === "input" ? +(form.getAttribute("data-vk-debounce") || 250) : 0;
    form.vkCheckTimer = setTimeout(() => postForm(form, "check"), wait);
  }
  document.addEventListener("focusout", httpCheck);
  document.addEventListener("input", httpCheck);
  document.addEventListener("change", httpCheck);
  document.addEventListener("submit", (e) => {
    const form = e.target;
    if (!httpForm(form) || e.defaultPrevented || e.submitter && e.submitter.name === "_vk_intent" || typeof fetch !== "function") return;
    e.preventDefault();
    leaving = false; // the form posts in place: the page stays until its reply says where to go
    if (form.vkBusy && (form.getAttribute("data-vk-submit") || "prevent") === "prevent") return;
    postForm(form, "submit", e.submitter);
  });
  // File fields (ui.File, data-vk-file): a chosen file is sent at once to
  // the app's upload route with its field's ticket, a progress bar showing
  // how far it got. The reference the answer carries goes in the field's
  // hidden input, which the form sends instead of the file, and the field
  // shows the file's name; a refusal ("max", "accept", "failed") goes in
  // its _vk_file_err input instead. Either way the server is told, as a
  // field's change. A submit waits for its form's uploads.
  const uploading = new Map(), held = new Map(); // form → uploads in flight, the submit waiting for them
  document.addEventListener("change", (e) => {
    const t = e.target;
    if (t && t.tagName === "INPUT" && t.type === "file" && (t.name || "").startsWith("_vk_file.") && t.files && t.files.length) uploadFile(t);
  });
  document.addEventListener("submit", (e) => {
    const form = e.target;
    if (!form || form.tagName !== "FORM" || !uploading.get(form)) return;
    e.preventDefault();
    e.stopImmediatePropagation();
    held.set(form, e.submitter || null);
  }, true);
  function uploadFile(input) {
    const box = input.closest("[data-vk-file]"), form = input.form, file = input.files[0];
    if (!box || !form) return;
    const path = box.getAttribute("data-vk-file");
    const field = (name) => Array.from(box.querySelectorAll('input[type="hidden"]')).find((i) => i.name === name);
    const ref = field(path), err = field("_vk_file_err." + path), ticket = field("_vk_upload." + path);
    const bar = box.querySelector("progress"), shown = box.querySelector(".vk-file__held"), csrf = form.querySelector('input[name="_vk_csrf"]');
    if (!ref || !err || !ticket) return;
    if (input.vkUpload) {
      const old = input.vkUpload;
      input.vkUpload = null;
      old.abort();
    }
    const xhr = input.vkUpload = new XMLHttpRequest();
    uploading.set(form, (uploading.get(form) || 0) + 1);
    if (bar) { bar.hidden = false; bar.removeAttribute("value"); }
    const settle = (refusal, up) => {
      if (input.vkUpload === xhr) {
        input.vkUpload = null;
        if (bar) bar.hidden = true;
        ref.value = up ? up.ref : "";
        err.value = refusal || "";
        input.value = "";
        input.classList.toggle("vk-file__input--held", !!up);
        if (shown) {
          shown.hidden = !up;
          const name = shown.querySelector(".vk-file__name");
          if (name && up) name.textContent = up.name;
        }
        markUsed(form, ref);
        if (httpForm(form)) { if (form.hasAttribute("data-vk-checks")) postForm(form, "check"); }
        else ref.dispatchEvent(new Event("change", { bubbles: true }));
      }
      const n = (uploading.get(form) || 1) - 1;
      if (n > 0) return void uploading.set(form, n);
      uploading.delete(form);
      if (!held.has(form)) return;
      const s = held.get(form);
      held.delete(form);
      form.requestSubmit(s && s.isConnected && s.form === form ? s : undefined);
    };
    xhr.upload.onprogress = (e) => { if (bar && e.lengthComputable) bar.value = Math.round(e.loaded / e.total * 100); };
    xhr.onload = () => {
      let body = null;
      try { body = JSON.parse(xhr.responseText); } catch (_) {}
      if (xhr.status === 200 && body && body.ref) settle("", body);
      else settle(body && body.error || "failed");
    };
    xhr.onerror = xhr.ontimeout = () => settle("failed");
    xhr.onabort = () => settle("failed");
    xhr.open("POST", new URL("upload", script.src).href);
    xhr.setRequestHeader("Vk-Upload", ticket.value);
    xhr.setRequestHeader("Vk-Upload-Name", encodeURIComponent(file.name));
    if (csrf && csrf.value) xhr.setRequestHeader("X-CSRF-Token", csrf.value);
    else for (const [k, v] of Object.entries(frameworkCSRF({}))) xhr.setRequestHeader(k, v);
    if (file.type) xhr.setRequestHeader("Content-Type", file.type);
    xhr.send(file);
  }
  function postForm(form, mode, submitter) {
    let fd;
    try { fd = new FormData(form, submitter || undefined); } catch (_) { fd = new FormData(form); }
    for (const k of [...fd.keys()]) if (k.startsWith("_vk_file.")) fd.delete(k); // sent ahead (uploadFile)
    if (mode === "check") {
      if (form.vkBusy) return; // the submit's reply decides
      fd.set("_vk_check", form.hasAttribute("data-vk-submitted") ? "submitted" : "1");
    }
    const seq = form.vkSeq = (form.vkSeq || 0) + 1;
    let held = null;
    if (mode === "submit") {
      clearTimeout(form.vkCheckTimer);
      form.vkBusy = true;
      form.setAttribute("aria-busy", "true");
      held = holdForm(form, submitter);
    }
    const done = () => {
      if (mode !== "submit") return;
      form.vkBusy = false;
      form.removeAttribute("aria-busy");
      if (held) held();
      held = null;
    };
    const action = httpURL(form.getAttribute("action") || location.href);
    if (!action || action.origin !== location.origin) return done();
    fetch(action.href, { method: "POST", body: fd, headers: frameworkCSRF({ "Vk-Form": mode }), credentials: "same-origin" }).then((res) => {
      const json = /^application\/json/i.test(res.headers.get("Content-Type") || "");
      return (json ? res.json() : res.text()).then((body) => ({ res, json, body }));
    }).then(({ res, json, body }) => {
      done();
      if (seq !== form.vkSeq && mode === "check") return; // a later check or the submit stands
      if (!json) return showReply(res, body);
      if (body.location) { if (mode === "submit") go(body.location).catch(() => {}); return; }
      applyReport(form, body, mode === "submit");
    }, (err) => {
      done();
      if (mode === "submit") fail("live: the form couldn't be sent: " + (err && err.message || "the fetch failed"));
    });
  }
  // showReply shows a reply that isn't a form's answer (an error page) as the
  // page it is.
  function showReply(res, html) {
    if (/^text\/html/i.test(res.headers.get("Content-Type") || "")) {
      document.open();
      document.write(html);
      document.close();
    } else fail("live: the form's reply is " + res.status + " " + (res.headers.get("Content-Type") || ""));
  }
  function applyReport(form, rep, submit) { return quiet(() => applyReportIn(form, rep, submit)); }
  function applyReportIn(form, rep, submit) {
    clientErrors(form);
    const want = new Set((rep.errors || []).map((e) => e.id + "-error"));
    for (const p of Array.from(form.querySelectorAll(".vk-field__error[id]"))) if (!want.has(p.id)) dropError(p);
    for (const e of rep.errors || []) putError(form, e, rep.words || {});
    const sid = rep.form + "-summary", old = document.getElementById(sid);
    // the summary takes its place: where a <ui.Summary/> is (-slot), else
    // the form's top (-at); going, it leaves the place behind. A row's form
    // rendered with NoSummary shows none.
    if (rep.summary && !form.hasAttribute("data-vk-no-summary")) {
      const sum = summaryOf(sid, rep.summary);
      const at = old || document.getElementById(sid + "-slot") || document.getElementById(sid + "-at");
      sum.setAttribute("data-vk-from", old ? old.getAttribute("data-vk-from") || sid + "-at" : at ? at.id : sid + "-at");
      if (old && old.innerHTML === sum.innerHTML) { /* the same: kept as it is */ }
      else if (at) at.replaceWith(sum);
      else {
        let first = form.firstChild;
        while (first && (first.nodeType !== 1 || first.tagName === "INPUT" && first.type === "hidden")) first = first.nextSibling;
        form.insertBefore(sum, first);
      }
    } else if (old) {
      const slot = document.createElement("div");
      slot.id = old.getAttribute("data-vk-from") || sid + "-at";
      slot.hidden = true;
      old.replaceWith(slot);
    }
    // the choices of the fields depending on what changed (depends:)
    for (const [name, list] of Object.entries(rep.choices || {})) {
      const sel = form.elements.namedItem(name);
      if (sel instanceof Element && sel.tagName === "SELECT" && Array.isArray(list)) setOptions(sel, list, false);
    }
    const idem = form.querySelector('input[name="_vk_idem"]');
    if (idem && rep.idem) idem.value = rep.idem;
    if (submit) {
      form.setAttribute("data-vk-submitted", "");
      submitted(form);
    }
    emit("vk:form", { form, errors: rep.errors || [], submit });
  }
  // rowReport puts a stream row's form's report in place: the row isn't
  // rendered again (the server forgets it), so its errors come as the
  // form's report, which applyReport places without touching a field. The
  // form is the one the report names, the submit's own when it is still
  // there.
  function rowReport(el, rep) {
    const own = el && el.closest && up(el, "form[data-vk-form]");
    const form = own && own.getAttribute("data-vk-form") === rep.form ? own : document.getElementById(rep.form);
    if (!form || form.tagName !== "FORM" || !form.hasAttribute("data-vk-row-form")) return;
    applyReport(form, rep, true);
  }
  function summaryOf(id, s) {
    const sum = document.createElement("div"), alert = document.createElement("div"), h = document.createElement("h2"), ul = document.createElement("ul");
    sum.className = "vk-summary";
    sum.id = id;
    sum.tabIndex = -1;
    sum.setAttribute("data-vk-summary", "");
    alert.setAttribute("role", "alert");
    h.className = "vk-summary__title";
    h.textContent = s.title;
    ul.className = "vk-summary__list";
    for (const it of s.items || []) {
      const li = document.createElement("li");
      if (it.href) {
        const a = document.createElement("a");
        a.href = it.href;
        a.textContent = it.text;
        li.append(a);
      } else li.textContent = it.text;
      ul.append(li);
    }
    alert.append(h, ul);
    sum.append(alert);
    return sum;
  }
  // the elements a field's error marks: its control (a group's first), the
  // group's fieldset, the field's wrapper
  function errorSite(id) {
    const ctl = document.getElementById(id);
    if (!ctl) return null;
    const set = ctl.closest("fieldset.vk-field");
    return { ctl, set, group: ctl.closest(".vk-field"), described: set || ctl, before: set && set.querySelector(".vk-choices") || ctl.closest(".vk-check") || ctl };
  }
  const controlClasses = ["vk-input", "vk-select", "vk-textarea"];
  function describe(el, id, on) {
    const ids = (el.getAttribute("aria-describedby") || "").split(/\s+/).filter((x) => x && x !== id);
    if (on) ids.push(id);
    ids.length ? el.setAttribute("aria-describedby", ids.join(" ")) : el.removeAttribute("aria-describedby");
  }
  function markField(site, on) {
    if (!site.set) {
      on ? site.ctl.setAttribute("aria-invalid", "true") : site.ctl.removeAttribute("aria-invalid");
      for (const c of controlClasses) if (site.ctl.classList.contains(c)) site.ctl.classList.toggle(c + "--invalid", on);
    }
    if (site.group) {
      site.group.classList.toggle("vk-field--invalid", on);
      on ? site.group.setAttribute("data-invalid", "") : site.group.removeAttribute("data-invalid");
    }
  }
  function putError(form, e, words) {
    const site = errorSite(e.id);
    let p = document.getElementById(e.id + "-error");
    if (p && form.contains(p)) {
      if (p.getAttribute("data-vk-error") !== e.key) p.setAttribute("data-vk-error", e.key);
      const text = " " + e.text;
      if (p.lastChild && p.lastChild.nodeType === 3) { if (p.lastChild.nodeValue !== text) p.lastChild.nodeValue = text; }
      else p.append(text);
    } else {
      if (!site || !site.before.parentNode) return;
      p = document.createElement("p");
      p.className = "vk-field__error";
      p.id = e.id + "-error";
      p.setAttribute("data-vk-error", e.key);
      const sr = document.createElement("span");
      sr.className = "vk-sr-only";
      sr.textContent = words.error || "Error:";
      p.append(sr, " " + e.text);
      site.before.parentNode.insertBefore(p, site.before);
    }
    if (site) {
      describe(site.described, p.id, true);
      markField(site, true);
    }
  }
  function dropError(p) {
    const site = errorSite(p.id.replace(/-error$/, ""));
    p.remove();
    if (site) {
      describe(site.described, p.id, false);
      markField(site, false);
    }
  }

  function flush() {
    pending.forEach((p) => { clearTimeout(p.timer); send(p.msg); });
    pending.clear();
  }

  function send(msg, el, form) {
    if (!ws || !joined || nav) return; // a page on its way out sends nothing
    const shown = shownWith();
    if (shown.length) msg.shown = shown;
    if (msg.type === "event") {
      // the dirty synced states ride first, so the handler reads the truth
      // as of the event; they stay dirty until their echo adopts them back
      const carry = syncCarry();
      if (carry) msg.states = carry;
    }
    msg.ref = ++ref;
    const f = document.activeElement;
    sentField = f && isField(f) ? { el: f, shows: fieldShows(f), ref: msg.ref, edit: msg.event === "input" || msg.event === "change" } : null;
    if (el && (form || msg.event === "click" || edge(msg.event))) {
      const held = form && msg.event === "submit" && form.hasAttribute("data-vk-form") ? holdForm(form, lastSubmitter) : null;
      busy.set(msg.ref, { el, form, held, vf: !!(form && form.hasAttribute("data-vk-form")), shows: form && form.elements && Array.from(form.elements, (c) => isField(c) ? fieldShows(c) : null) });
      el.setAttribute("aria-busy", "true");
    }
    ws.send(JSON.stringify(msg));
    return msg.ref;
  }

  // A struct form's submit in flight: the button that sent it — inside the
  // form, or outside it naming it (form="…") — busy (aria-busy,
  // data-vk-busy), the form's other controls aria-disabled (not disabled,
  // which would leave them out of the post) until its reply. The returned
  // function puts back what it changed.
  let lastSubmitter = null;
  document.addEventListener("submit", (e) => { lastSubmitter = e.submitter || null; }, true);
  function holdForm(form, submitter) {
    const undo = [];
    const mark = (el, name, v) => {
      if (el.hasAttribute(name)) return;
      el.setAttribute(name, v);
      undo.push(() => el.removeAttribute(name));
    };
    const btn = submitter && submitter.form === form ? submitter : null;
    if (btn) { mark(btn, "aria-busy", "true"); mark(btn, "data-vk-busy", ""); }
    for (const c of form.elements) {
      if (c !== btn && c.type !== "hidden" && (isField(c) || c.tagName === "BUTTON")) mark(c, "aria-disabled", "true");
    }
    return () => undo.forEach((f) => f());
  }

  const isField = (el) => el.tagName === "INPUT" || el.tagName === "TEXTAREA" || el.tagName === "SELECT";
  const checkable = (el) => el.tagName === "INPUT" && (el.type === "checkbox" || el.type === "radio");

  function valueOf(el) {
    if (el.tagName === "INPUT" && el.type === "checkbox") return el.checked ? "true" : "false";
    if (isField(el) || el.tagName === "BUTTON" || el.tagName === "OPTION") return el.value;
  }

  function formOf(form, submitter) {
    let fd;
    try { fd = new FormData(form, submitter || undefined); } catch (_) { fd = new FormData(form); }
    const out = {};
    for (const [k, v] of fd) if (typeof v === "string") (out[k] ||= []).push(v);
    return out;
  }

  // morph makes el match next in place: attributes and children are updated,
  // children matched by id or data-vk-id, else by position and tag. A field
  // takes the server's value when that changed since the last render; one
  // with focus only when it still shows what it showed when the page last
  // sent an event (a form cleared once sent), else it keeps what the user
  // is typing.
  function morph(el, next) {
    placed.add(el);
    if (el.tagName !== next.tagName || branchChanged(el, next)) return el.replaceWith(place(document.importNode(whole(next), true)));
    if (el.tagName === "VK-AWAIT" && awaits.has(el) && holdAwait(el, next)) return;
    if (el.hasAttribute("data-vk-ignore") && el.id && el.id === next.id) return;
    if (keptOnce(el, next)) return;
    if (instanceChanged(el, next)) disown(el);
    // An island host owns its children (the client-mounted component). Update
    // its attributes — a changed data-vk-props drives the island's update() —
    // but never morph into its subtree.
    if (el.hasAttribute("data-vk-island")) return attrs(el, next);
    // A stream's container owns its rows: it applies each batch once.
    if (el.hasAttribute("data-vk-stream") && next.hasAttribute("data-vk-stream")) return stream(el, whole(next));
    if (!isField(el)) {
      if (el.tagName === "FORM" && next.hasAttribute("data-vk-gen") && el.getAttribute("data-vk-gen") !== next.getAttribute("data-vk-gen")) {
        // the form was loaded or reset: its fields take the server's values
        const was = regen;
        regen = el;
        try {
          attrs(el, next);
          return keptText(el, next) || keptKids(el, next) || children(el, next);
        } finally { regen = was; }
      }
      attrs(el, next);
      const mk = unreached.get(next);
      if (mk) return loop(el, next, mk);
      return keptText(el, next) || keptKids(el, next) || children(el, next);
    }
    const seen = fieldState(el), before = serverValue(el), fresh = regen && regen.contains(el);
    const shown = !fresh && el === document.activeElement && el !== composing && sentField && sentField.el === el && sentField.shows === fieldShows(el);
    const unanswered = shown && sentField.ref > answered;
    const typing = !fresh && el === document.activeElement && (!shown || unanswered);
    attrs(el, next);
    if (el.tagName === "TEXTAREA") {
      if (el.textContent !== next.textContent) el.textContent = next.textContent;
    } else if (!(el.tagName === "SELECT" && keptKids(el, next))) {
      children(el, next); // a select keeps the options a script (an Options command) put in it while the server renders the ones it did
    }
    if (typing) {
      restore(el, seen);
      // a value the server changed before it had the field's event: taken
      // with the answer, if the field still shows what it sent
      if (unanswered && serverValue(el) !== before) { heldServer.add(el); heldEls.add(el); }
      else if (!unanswered) unhold(el);
    } else if (fresh || serverValue(el) !== before || heldServer.has(el)) {
      // a focused field's value is never overwritten by a patch: the answer
      // to its own event (or a value already held) that renders another
      // value than the field shows — a trimmed search term — waits for the
      // field to lose the focus
      if (!fresh && textual(el) && el === document.activeElement && shown && sentField.edit && (replying === sentField.ref || heldServer.has(el)) && serverText(el) !== el.value) {
        restore(el, seen);
        heldServer.add(el);
        heldEls.add(el);
        return;
      }
      takeServer(el);
      unhold(el);
    } else unhold(el);
  }
  // A branch's root (data-vk-br) says which branch of an {if} or {match}
  // rendered it: the render tree writes it on the roots of a branch that
  // just replaced another, and a server may write it on every render. An
  // element is never morphed into one of another branch, or of a branch
  // that just came: it is replaced, its scripts' instances with it.
  const branchChanged = (el, next) => {
    const br = next.getAttribute("data-vk-br");
    return br !== null && br !== el.getAttribute("data-vk-br");
  };
  // A component instance's root (data-vk-id, data-vk-s) paired with the markup of
  // another instance (a navigation, a reload, a patch that renders other
  // instances there: all new ids) is the same element, so what the page
  // and the user hold in it — a typed value, the focus — carries over, but
  // what the old instance's scripts did to its elements (the attributes
  // and children they own) belongs to that instance and is dropped: the
  // new one gets the server's render, and its scripts mount fresh. A patch
  // of the same instance keeps its id and what its scripts wrote.
  // An instance is a script root's scope (data-vk-s) and, for the root of a
  // live component, its id (data-vk-id): the loader remounts when either
  // differs, and so the morph drops what the old one owned.
  const instanceChanged = (el, next) => {
    const id = next.getAttribute("data-vk-id");
    return id !== null && el.hasAttribute("data-vk-id") && id !== el.getAttribute("data-vk-id") || next.getAttribute("data-vk-s") !== el.getAttribute("data-vk-s");
  };
  function disown(el) {
    owned.delete(el);
    ownedKids.delete(el);
    for (const c of el.querySelectorAll("*")) { owned.delete(c); ownedKids.delete(c); }
  }
  // Sections (ui.Await with a Delay or MinShow): a <vk-await> holds a
  // deferred group's fallback, then its content, in place. While it is
  // pending the server renders it invisible (visibility: hidden, its space
  // kept) for data-vk-delay ms, which the runtime counts from the section
  // appearing, then shows it; and once the fallback is visible, content
  // that arrives sooner than data-vk-min ms after waits: only that
  // section's morph is held, the rest of the patch applies. When the time
  // is up the instance is morphed again with the newest markup the server
  // sent (a later patch for the section replaces the held one). The runtime
  // owns a tracked section's style while it is pending.
  const awaits = new WeakMap(); // pending <vk-await> → { min, shown, timer, flush, held, flushing }
  function awaitsIn() {
    const els = document.getElementsByTagName("vk-await");
    if (!els.length) return;
    for (const el of Array.from(els)) {
      if (awaits.has(el) || el.getAttribute("data-vk-await") !== "pending") continue;
      const delay = +el.getAttribute("data-vk-delay") || 0, st = { min: +el.getAttribute("data-vk-min") || 0, shown: delay ? null : performance.now(), timer: 0, flush: 0, held: null, flushing: false };
      awaits.set(el, st);
      if (delay) st.timer = setTimeout(() => {
        st.timer = 0;
        st.shown = performance.now();
        quiet(() => el.style.removeProperty("visibility"));
      }, delay);
    }
  }
  // holdAwait reports whether el's morph into next is held: next shows the
  // content while the fallback has not been visible for data-vk-min yet.
  function holdAwait(el, next) {
    const st = awaits.get(el);
    if (next.getAttribute("data-vk-await") === "pending") {
      clearTimeout(st.flush);
      st.flush = 0;
      st.held = null;
      return false;
    }
    const left = st.shown === null || st.flushing ? 0 : st.shown + st.min - performance.now();
    if (left > 0) {
      st.held = next;
      clearTimeout(st.flush);
      st.flush = setTimeout(() => flushAwait(el, st), left);
      return true;
    }
    clearTimeout(st.timer);
    clearTimeout(st.flush);
    awaits.delete(el);
    return false;
  }
  function flushAwait(el, st) {
    st.flush = 0;
    const next = st.held;
    st.held = null;
    if (!el.isConnected || !next) return;
    st.flushing = true;
    try {
      const root = el.closest("[data-vk-id]"), id = root ? root.getAttribute("data-vk-id") : "c0";
      if (trees) apply({ id, html: trees.html(id) });
      else quiet(() => { morph(el, next); bindIn(el, next.outerHTML); });
      emit("vk:patched", { ids: [id] });
    } finally { st.flushing = false; }
  }

  // A value shown once (ui.ShowOnce) stays as the browser has it while the
  // page renders its place with no value, or with the one it shows; another
  // value replaces it. A move to another page (leavingPage) takes it off.
  const keptOnce = (el, next) => {
    if (leavingPage || !el.id || el.id !== next.id || !el.hasAttribute("data-vk-once") || !next.hasAttribute("data-vk-once")) return false;
    const k = next.getAttribute("data-vk-once");
    return !k || k === el.getAttribute("data-vk-once");
  };
  let leavingPage = false;
  const toPage = (fn) => {
    const was = leavingPage;
    leavingPage = true;
    try { return fn(); } finally { leavingPage = was; }
  };
  const unhold = (el) => { heldServer.delete(el); heldEls.delete(el); };
  const heldServer = new WeakSet(); // fields whose server value changed while their event was unanswered

  // regen is a form being morphed whose generation changed.
  let regen = null;

  // sentField is the focused field when the page last sent an event, what
  // it showed and the event's ref; answered is the latest ref the server
  // replied to. A patch rendered before the server had the event (the
  // reply to an earlier keystroke, a broadcast) renders a value the field
  // showed before: a field showing what it sent takes the server's value
  // only once the server answered that event.
  let sentField = null, answered = 0;

  // composing is the field an input method is composing text in: a patch
  // never touches what it shows until the composition ends.
  let composing = null;
  document.addEventListener("compositionstart", (e) => { composing = e.target; }, true);
  document.addEventListener("compositionend", () => { composing = null; }, true);
  const fieldShows = (el) => checkable(el) || el.tagName === "SELECT" ? JSON.stringify(fieldState(el)) : el.value;

  // An element's key: its id, an instance's data-vk-id, or the key of a
  // keyed loop's element (data-vk-key on an element with no keyboard
  // handler, whose data-vk-key lists the keys it takes) while the
  // children being matched have one each (loopKeys). A key is an
  // element's identity, in a loop or not: one the server no longer
  // renders there is gone, never morphed into another's.
  const keyOf = (n) => n.nodeType === 1 ? (minted.has(n) ? "" : n.id) || n.getAttribute("data-vk-id") || (loopKeys ? loopKey(n) : "") : "";
  const loopKey = (n) => {
    const k = n.getAttribute("data-vk-key");
    if (k === null) return "";
    for (const a of n.attributes) if (/^data-vk-(on|js)-key/.test(a.name)) return "";
    return "\0" + k;
  };
  let loopKeys = false;
  const uniqueLoopKeys = (p) => {
    const ks = new Set();
    for (const c of p.children) {
      const k = loopKey(c);
      if (k && ks.has(k)) return false;
      ks.add(k);
    }
    return true;
  };
  const same = (a, b) => a.nodeType === b.nodeType && (a.nodeType !== 1 || a.tagName === b.tagName);

  // ahead is an unkeyed node of n's kind past cur, when cur isn't the next
  // node's: the nodes before it are gone (a branch that changed element),
  // so the nodes after — a field with focus — stay the same elements.
  function ahead(cur, n, kept) {
    if (keyOf(cur) || (n.nextSibling && same(cur, n.nextSibling))) return null;
    for (let c = cur.nextSibling; c && !keyOf(c); c = c.nextSibling) if (!kept(c) && same(c, n)) return c;
    return null;
  }

  const keysOf = (next) => new Set(Array.from(next.childNodes, keyOf).filter(Boolean));

  function children(el, next) {
    const was = loopKeys;
    loopKeys = uniqueLoopKeys(el) && uniqueLoopKeys(next);
    try { childrenIn(el, next); } finally { loopKeys = was; }
  }

  function childrenIn(el, next) {
    // Elements a script added beside the server's (a popup's backdrop and
    // focus guards) stay where it put them, the server's matched past
    // them, so a script's references to either stay good; children a
    // script replaced go once the server renders others.
    const beside = Array.from(el.children).some((c) => placed.has(c) && !added.has(c));
    const kept = (c) => foreign.has(c) || beside && added.has(c);
    const skip = (c) => { while (c && kept(c)) c = c.nextSibling; return c; };
    const outs = awayFrom(el), used = new Set();
    let cur = skip(el.firstChild), last = null, nextKeys = null, byKey = null;
    // keyed is el's child of key k and tag: the first in el's order. byKey
    // holds every child of el under the key it has — the element, or a Set
    // of the elements when several had it — read once when first asked and
    // kept as this morph puts children in el or changes one's key (index):
    // a key it doesn't hold is held by no child. An entry may be stale (a
    // child gone, moved off, its key changed), so each is checked.
    const index = (c) => {
      const ck = byKey && c.nodeType === 1 && keyOf(c);
      if (!ck) return;
      const h = byKey.get(ck);
      if (!h) byKey.set(ck, c);
      else if (h instanceof Set) h.add(c);
      else if (h !== c) byKey.set(ck, new Set([h, c]));
    };
    const keyed = (k, tag) => {
      if (!byKey) {
        byKey = new Map();
        for (const c of el.children) index(c);
      }
      const h = byKey.get(k), ok = (c) => c.parentNode === el && !foreign.has(c) && keyOf(c) === k && c.tagName === tag;
      if (!(h instanceof Set)) return h && ok(h) ? h : null;
      let first = null;
      for (const c of h) if (ok(c) && (!first || first.compareDocumentPosition(c) & Node.DOCUMENT_POSITION_PRECEDING)) first = c;
      return first;
    };
    for (const n of Array.from(next.childNodes)) {
      let match = null;
      const k = keyOf(n);
      if (outs.length && n.nodeType === 1) {
        // an element of this place a script moved elsewhere: patched there
        const m = outs.find((o) => {
          const h = homes.get(o);
          return !used.has(o) && same(o, n) && (k ? keyOf(o) === k :
            h.prev === last || !(h.prev && h.prev.parentNode === el) && !(cur && same(cur, n)));
        });
        if (m) {
          used.add(m);
          homes.get(m).prev = last;
          morph(m, n);
          continue;
        }
      }
      // A keyed node matches its key, else a keyed element whose key the
      // server no longer renders here (its id changed); an unkeyed one an
      // unkeyed element only. An element appearing or going with an id (a
      // form's error summary) never pairs with its unkeyed neighbour,
      // shifting the elements after it — fields keeping what was typed — by one.
      if (k) {
        match = keyed(k, n.tagName);
        if (!match && cur && same(cur, n) && keyOf(cur) && !keyOf(cur).startsWith("\0") && !(nextKeys || (nextKeys = keysOf(next))).has(keyOf(cur))) match = cur;
      } else if (cur) {
        let at = cur; // past the keyed elements here: matched by their keys, or gone
        while (at && (kept(at) || keyOf(at))) at = at.nextSibling;
        if (at && same(at, n)) match = at;
        else if (at && (match = ahead(at, n, kept))) {
          for (let c = at; c !== match;) {
            const gone = c;
            c = c.nextSibling;
            if (!kept(gone)) el.removeChild(gone);
          }
          if (!cur.parentNode) cur = skip(match);
        }
      }
      if (match) {
        if (match !== cur) {
          const f = document.activeElement;
          if (cur && f && f !== document.body && match.contains(f) && match.parentNode === el && (cur.compareDocumentPosition(match) & Node.DOCUMENT_POSITION_FOLLOWING)) {
            // moving the element with the focus would blur it: the nodes
            // between go after it instead, matched from there
            const after = match.nextSibling;
            for (let c = cur; c && c !== match;) {
              const x = c;
              c = c.nextSibling;
              if (!kept(x)) el.insertBefore(x, after);
            }
          } else el.insertBefore(match, cur);
        }
        if (n.nodeType === 1 && branchChanged(match, n)) {
          // another branch's element: this one goes, the new one takes its place
          const after = match.nextSibling;
          last = place(document.importNode(whole(n), true));
          el.replaceChild(last, match);
          index(last);
          cur = skip(after);
          continue;
        }
        if (n.nodeType === 1) { morph(match, n); index(match); }
        else if (match.nodeValue !== n.nodeValue) match.nodeValue = n.nodeValue;
        cur = skip(match.nextSibling);
        last = match;
        continue;
      }
      const moved = elsewhere(whole(n));
      if (moved) {
        home(moved, el, last);
        used.add(moved);
        morph(moved, n);
        continue;
      }
      last = place(document.importNode(whole(n), true));
      el.insertBefore(last, cur);
      index(last);
    }
    while (cur) {
      const gone = cur;
      cur = cur.nextSibling;
      if (!kept(gone)) el.removeChild(gone);
    }
    for (const o of outs) if (!used.has(o)) { leave(o); o.remove(); } // no longer rendered here
  }

  // Browser-owned state. foreign holds the nodes the page's scripts put
  // where the server's markup doesn't have them: the body's children they
  // add — a component's teleported content and its anchors, a date picker's
  // calendar — and elements of the page they moved, a dialog portalled to
  // the body. A morph leaves them where they are, and the elements they
  // add beside the server's (a popup's backdrop, focus guards) where they
  // put them, matching the server's past them; a moved element is
  // patched where it is, matched at the place the server renders it (its
  // home) and never put back, and goes when the server stops rendering it
  // there. An attribute a script changed (open, aria-expanded, data-open, a
  // position) keeps the script's value, and an element whose children a
  // script changed (a select's shown value) keeps them, while the server
  // renders what it rendered before; once the server renders something
  // else it wins, as a form field's value does. The runtime's own changes
  // (quiet) aren't the page's.
  const foreign = new WeakSet();
  const placed = new WeakSet(); // the elements a morph put or kept: the server's
  const added = new WeakSet(); // the elements a script added to the server's
  const homes = new WeakMap(); // a moved element → { parent, prev }: its place in the server's markup
  const away = new WeakMap(); // an element → the Set of its children moved elsewhere
  const owned = new WeakMap(); // an element → Map: attribute → the server's value a script changed
  const ownedKids = new WeakMap(); // an element → the server's children, as HTML, a script changed
  const runtimeAttr = /^data-vk-|^aria-busy$/;
  const watch = typeof MutationObserver === "function" ? new MutationObserver(note) : null;
  let quieted = 0, seeding = false, joinedOnce = false;
  const adoptForeign = () => watch && note(watch.takeRecords());

  // quiet runs fn, a change of the runtime's own: what the page's scripts
  // did before it is noted first, and what it does isn't theirs.
  function quiet(fn) {
    if (!watch || quieted) return fn();
    adoptForeign();
    quieted++;
    try { return fn(); } finally { quieted--; watch.takeRecords(); }
  }

  function place(n) {
    if (n.nodeType !== 1) return n;
    placed.add(n);
    for (const c of n.querySelectorAll("*")) placed.add(c);
    for (const c of n.matches("[data-vk-stream]") ? [n] : n.querySelectorAll("[data-vk-stream]")) met(c);
    return n;
  }

  // Streams (ui.Stream). A container (data-vk-stream) holds rows the
  // server sent and forgot, each with its key in data-vk-row; the server
  // renders, with each batch of operations, the batch's number
  // (data-vk-batch, <generation>.<n>), its operations (data-vk-ops) and the
  // rows they insert. The runtime keeps the batch each container applied
  // and applies a batch only when it is the next one: one it applied (the
  // container morphed again because something else in its instance
  // changed) leaves the rows alone; another generation's (a fresh mount)
  // starts with a reset; one further ahead is out of step, and the page
  // joins again.
  const streams = new WeakMap(); // container → { gen, n }: the batch it applied
  let outOfStep = false, replying = 0; // the ref of the reply being applied
  const carried = new Set(); // the batches the reply being applied carries (v2: decoded by tree)
  const batchOf = (el) => {
    const [gen, n] = (el.getAttribute("data-vk-batch") || "").split(".");
    return { gen, n: +n || 0 };
  };
  const rowKey = (c) => c.nodeType === 1 ? c.getAttribute("data-vk-row") : null;
  const rowsOf = (el) => Array.from(el.children).filter((c) => rowKey(c) !== null);
  const rowFrom = (c, step) => { while (c && rowKey(c) === null) c = c[step]; return c; };
  const firstRow = (el) => rowFrom(el.firstElementChild, "nextElementSibling");
  const lastRow = (el) => rowFrom(el.lastElementChild, "previousElementSibling");

  // met records a container the runtime meets for the first time — in the
  // page as it loaded, or put by a morph — as holding its batch.
  function met(el) {
    if (streams.has(el)) return;
    streams.set(el, batchOf(el));
    counted(el);
    setTimeout(() => viewport(el)); // once it is in the page
  }

  function stream(el, next) {
    met(el);
    const had = streams.get(el), b = batchOf(next);
    attrs(el, next);
    if (b.gen === had.gen && b.n <= had.n) {
      // applied: the container morphed again. A batch the reply carried
      // (every one v1 sends) no later than the one it applied is the
      // server's mistake, or a reply delivered twice.
      const nb = next.getAttribute("data-vk-batch");
      if (next.hasAttribute("data-vk-ops") && (!trees || carried.has(nb))) streamProblem(el, b, had, "ignored");
      return counted(el), viewport(el);
    }
    if (b.gen === had.gen && b.n > had.n + 1) {
      outOfStep = true;
      warn("stream " + el.getAttribute("data-vk-stream") + ": batch " + b.gen + "." + b.n + " after " + had.gen + "." + had.n + ", out of step");
      streamProblem(el, b, had, "out of step");
      return counted(el);
    }
    let ops = [];
    try { ops = JSON.parse(next.getAttribute("data-vk-ops") || "[]"); } catch (_) { warn("bad data-vk-ops"); }
    const v = edges.get(el);
    const anchor = ops.length ? anchorOf(el, v && v.wait.top) : null, focus = focusedRow(el);
    batch(el, next, ops, +next.getAttribute("data-vk-limit") || 0);
    streams.set(el, b);
    counted(el);
    if (anchor) anchored(el, anchor);
    if (focus) handOff(el, focus);
    if (v && ops.length && ops[0][0] === "reset") v.fired = {}; // its edges may come again
    viewport(el);
  }

  // batch applies a batch's operations, in order, with next's rows. An
  // insert of a key the container holds morphs that row in place; a reset
  // keeps the rows whose keys the batch inserts, morphed and moved into
  // its order. A limit trims from the end away from where rows went in.
  function batch(el, next, ops, limit) {
    const fresh = new Map(), held = new Map();
    // the end the limit trims: data-vk-trim's (TrimStart, TrimEnd), else the
    // end away from where a row went in
    const fixed = next.getAttribute("data-vk-trim"), trimmed = (away) => (fixed === "start" ? firstRow : fixed === "end" ? lastRow : away)(el);
    for (const c of Array.from(next.children)) if (rowKey(c) !== null) fresh.set(rowKey(c), c);
    for (const c of rowsOf(el)) held.set(rowKey(c), c);
    const drop = (c) => { if (c) { held.delete(rowKey(c)); c.remove(); } };
    let resetting = false, prev = null;
    ops.forEach((op, i) => {
      const k = op[1] === undefined ? "" : String(op[1]);
      switch (op[0]) {
        case "reset": {
          resetting = true;
          const keep = new Set(ops.slice(i + 1).filter((o) => o[0] === "insert").map((o) => String(o[1])));
          held.forEach((c, key) => { if (!keep.has(key)) drop(c); });
          break;
        }
        case "delete":
          drop(held.get(k));
          break;
        case "insert": {
          const n = fresh.get(k);
          if (!n) {
            streamProblem(el, batchOf(next), streams.get(el), "inserts " + k + " without its row");
            return warn("stream " + el.getAttribute("data-vk-stream") + ": a batch inserts " + k + " and doesn't carry it");
          }
          let c = held.get(k);
          if (c && !resetting) return morph(c, n); // in place: it stays, nothing trimmed
          if (c) morph(c, n);
          else held.set(k, (c = place(document.importNode(n, true))));
          if (op[2] === "start") {
            const first = firstRow(el);
            if (first !== c) el.insertBefore(c, first);
            if (limit && held.size > limit) drop(trimmed(lastRow));
          } else if (typeof op[2] === "number") {
            // before the row at that position (InsertAt), past the rows at the end
            const at = rowsOf(el).filter((r) => r !== c)[Math.max(0, op[2])];
            if (at) el.insertBefore(c, at);
            else if (c !== lastRow(el)) el.insertBefore(c, lastRow(el) ? lastRow(el).nextSibling : null);
            if (limit && held.size > limit) drop(trimmed(lastRow));
          } else if (resetting) {
            // after the row the reset put before it: kept rows already in
            // order aren't moved, keeping their focus
            const want = prev ? rowFrom(prev.nextElementSibling, "nextElementSibling") : firstRow(el);
            if (want !== c) el.insertBefore(c, want || (prev ? prev.nextSibling : null));
            if (limit && held.size > limit) drop(trimmed(firstRow));
          } else {
            const last = lastRow(el);
            if (last !== c) el.insertBefore(c, last ? last.nextSibling : null);
            if (limit && held.size > limit) drop(trimmed(firstRow));
          }
          if (resetting) prev = c;
          break;
        }
      }
    });
    while (limit && held.size > limit) drop(trimmed(firstRow));
  }

  // streamProblem tells the page (and the development toolbar, vk:stream)
  // of a batch the container ignored — one no later than the one it
  // applied, which the server should never send — or found out of step, or
  // that inserts a row it doesn't carry: the reply carrying it is ref's.
  function streamProblem(el, b, had, problem) {
    const root = up(el, "[data-vk-id]");
    emit("vk:stream", {
      id: root ? root.getAttribute("data-vk-id") : "c0", stream: el.getAttribute("data-vk-stream"),
      batch: b.gen + "." + b.n, applied: had ? had.gen + "." + had.n : "", problem, ref: replying,
    });
  }

  // counted sets what only the browser knows of a container: how many rows
  // it holds, and whether none.
  function counted(el) {
    const n = rowsOf(el).length;
    if (el.getAttribute("data-vk-rows") !== String(n)) el.setAttribute("data-vk-rows", n);
    if (n) el.removeAttribute("data-vk-empty");
    else if (!el.hasAttribute("data-vk-empty")) el.setAttribute("data-vk-empty", "");
  }

  // Scroll anchoring: a batch adding, trimming or changing rows above what
  // the reader sees would move it. Before the batch the runtime measures
  // the first rows fully in view of the container's scroller, and after it
  // scrolls by however far the first of them still there moved — nothing,
  // where the browser's own scroll anchoring (overflow-anchor) already kept
  // it. A scroller at its top isn't anchored (new rows at the start of a
  // newest-first feed show), unless the batch answers the container's
  // onViewportTop: the rows it loads go above the reader.
  function scrollerOf(el) {
    for (let e = el; e && e !== document.body && e !== document.documentElement; e = e.parentElement) {
      const o = getComputedStyle(e).overflowY;
      if (o === "auto" || o === "scroll" || o === "overlay") return e;
    }
    return null;
  }

  function anchorOf(el, top) {
    const sc = scrollerOf(el) || document.scrollingElement || document.documentElement;
    if (!sc.scrollTop && !top) return null;
    const box = sc === document.scrollingElement || sc === document.documentElement ? { top: 0, bottom: innerHeight } : sc.getBoundingClientRect();
    const rows = [];
    let part = null;
    for (const r of rowsOf(el)) {
      const b = r.getBoundingClientRect();
      if (b.top >= box.bottom) break;
      if (b.bottom <= box.top || !b.height) continue;
      if (b.top >= box.top) rows.push({ row: r, top: b.top });
      else if (!part) part = { row: r, top: b.top };
      if (rows.length === 4) break;
    }
    if (part) rows.push(part); // rows taller than the view: the one across its top
    return rows.length ? { sc, rows } : null;
  }

  function anchored(el, a) {
    const r = a.rows.find((r) => r.row.parentNode === el);
    if (!r) return;
    const d = r.row.getBoundingClientRect().top - r.top;
    if (Math.abs(d) >= 0.5) a.sc.scrollTop += d;
  }

  // Focus: a row the batch removed (deleted, trimmed, left out of a reset)
  // that held focus hands it to the nearest row still there, the next
  // else the previous, else the container; a row isn't focusable by
  // itself, so it gets tabindex="-1". Focus anywhere else is left alone.
  function focusedRow(el) {
    const f = document.activeElement;
    if (!f || f === el || !el.contains(f)) return null;
    let r = f;
    while (r.parentNode !== el) r = r.parentNode;
    return rowKey(r) === null ? null : { row: r, was: f, order: rowsOf(el) };
  }

  function handOff(el, { row, was, order }) {
    const f = document.activeElement;
    const lost = !f || f === document.body || f === document.documentElement;
    if (row.parentNode === el) { // kept: a row a reset moved into order loses focus as it moves
      if (lost && was.isConnected && row.contains(was)) was.focus({ preventScroll: true });
      return;
    }
    if (!lost && !row.contains(f)) return; // focus moved on meanwhile
    const i = order.indexOf(row);
    const to = order.slice(i + 1).find((r) => r.parentNode === el) || order.slice(0, i).reverse().find((r) => r.parentNode === el) || el;
    if (to.tabIndex < 0 && !to.hasAttribute("tabindex")) {
      to.setAttribute("tabindex", "-1");
      let own = owned.get(to);
      if (!own) owned.set(to, (own = new Map()));
      own.set("tabindex", null); // the runtime's while the server renders none
    }
    to.focus({ preventScroll: true });
  }

  // Infinite scroll: a container's onViewportTop and onViewportBottom
  // (data-vk-on-viewporttop, -bottom) fire when its first or last row
  // comes within the margin (data-vk-viewport-margin, 400px) of its
  // scroller's edge — an IntersectionObserver on the edge rows, the root the
  // nearest scrolling ancestor (the container itself when it scrolls), else
  // the viewport. The event's value is the edge row's key. An edge waits
  // for its reply (the container aria-busy meanwhile), then fires again
  // only for another edge row: a reply adding none at that end is the end
  // of the list. Checks are throttled to one per container per 100ms.
  const edges = new WeakMap(); // container → its observer and what each edge fired
  const edgeRefs = new Map(); // ref → { el, edge }: an edge's event waiting for its reply
  const edge = (type) => type === "viewporttop" || type === "viewportbottom";

  function viewport(el) {
    let v = edges.get(el);
    const want = ["top", "bottom"].filter((e) => el.hasAttribute("data-vk-on-viewport" + e) || el.hasAttribute("data-vk-js-viewport" + e));
    if (!want.length || typeof IntersectionObserver !== "function" || !el.isConnected) {
      if (v && !want.length) { v.io.disconnect(); edges.delete(el); }
      return;
    }
    const root = scrollerOf(el), margin = el.getAttribute("data-vk-viewport-margin") || "400px";
    if (v && (v.root !== root || v.margin !== margin)) { v.io.disconnect(); v = null; }
    if (!v) {
      v = { root, margin, seen: new Set(), on: [], fired: {}, wait: {}, timer: 0, at: 0 };
      const cb = (es) => { for (const e of es) e.isIntersecting ? v.seen.add(e.target) : v.seen.delete(e.target); edgeSoon(el, v); };
      try { v.io = new IntersectionObserver(cb, { root, rootMargin: margin }); } catch (_) { v.io = new IntersectionObserver(cb, { root, rootMargin: "400px" }); }
      edges.set(el, v);
    }
    v.want = want;
    const on = [firstRow(el), lastRow(el)].filter(Boolean);
    for (const r of v.on) if (!on.includes(r)) { v.io.unobserve(r); v.seen.delete(r); }
    for (const r of on) if (!v.on.includes(r)) v.io.observe(r); // reports where it is at once
    v.on = on;
    edgeSoon(el, v);
  }

  function edgeSoon(el, v) {
    if (v.timer) return;
    v.timer = setTimeout(() => { v.timer = 0; edgeCheck(el, v); }, Math.max(0, v.at + 100 - Date.now()));
  }

  function edgeCheck(el, v) {
    if (!el.isConnected || edges.get(el) !== v) return;
    for (const e of v.want) {
      const row = e === "top" ? firstRow(el) : lastRow(el);
      if (!row || !v.seen.has(row) || v.wait[e] || v.fired[e] === rowKey(row)) continue;
      v.at = Date.now();
      if (!el.hasAttribute("data-vk-on-viewport" + e)) v.fired[e] = rowKey(row); // commands only: no reply to wait for
      el.dispatchEvent(new CustomEvent("viewport" + e, { detail: { key: rowKey(row) } }));
    }
  }

  function edgeSent(el, type, r, key) {
    const v = edges.get(el), e = type.slice(8);
    if (!v) return;
    v.fired[e] = key;
    v.wait[e] = r;
    edgeRefs.set(r, { el, e });
  }

  function edgeReplied(r) {
    const w = edgeRefs.get(r);
    if (!w) return;
    edgeRefs.delete(r);
    const v = edges.get(w.el);
    if (!v || v.wait[w.e] !== r) return;
    v.wait[w.e] = 0;
    edgeSoon(w.el, v);
  }

  function home(n, parent, prev) {
    homeEls.add(n);
    homes.set(n, { parent, prev });
    let s = away.get(parent);
    if (!s) away.set(parent, (s = new Set()));
    s.add(n);
    foreign.add(n);
  }

  function leave(n) {
    const h = homes.get(n);
    if (h && away.has(h.parent)) away.get(h.parent).delete(n);
    homes.delete(n);
    homeEls.delete(n);
    foreign.delete(n);
  }

  // Teleports (ui.Teleport): a <vk-teleport data-vk-teleport="body|#id">
  // renders its content where it is written, and the runtime moves it to
  // the end of its target, out of reach of the ancestors that would clip a
  // fixed overlay (mask-image, transform, filter, contain). It is a moved
  // element as a script's are: homed at its place in the server's markup,
  // patched where it is, never put back, gone when the server stops
  // rendering it there — or when its place leaves the page. For the
  // runtime it is still where it was written: an event in it finds its
  // handler, instance and form there (up), a command's targets in an
  // instance include its teleported content (rootsOf), and its fields
  // belong to the form it was written in (form=, an id minted for a form
  // the server rendered without one). The DOM's own bubbling follows where
  // the content is. A <vk-teleport> that is all of an instance's root
  // (<vk-c>, a component whose markup starts with it) moves with the root,
  // so the component's script finds its markup under its root.
  const teleported = new Set(); // the moved elements, in the order they moved
  const carries = new WeakMap(); // a <vk-teleport> → the element moved for it
  const minted = new WeakSet(); // forms given an id for their teleported fields
  let mints = 0;
  const parentOf = (n) => teleported.has(n) && homes.has(n) ? homes.get(n).parent : n.parentElement;
  // up is el's closest element matching sel, through teleports to where
  // their content was written.
  function up(el, sel) {
    for (let x = el; x; x = parentOf(x)) if (x.nodeType === 1 && x.matches(sel)) return x;
    return null;
  }
  // inside reports whether n is a, or in a where the server rendered it.
  function inside(a, n) {
    for (let x = n; x; x = parentOf(x)) if (x === a) return true;
    return false;
  }
  // rootsOf is root and the teleported content rendered inside it.
  function rootsOf(root) {
    const out = [root];
    for (const t of teleported) if (t !== root && !root.contains(t) && inside(root, t)) out.push(t);
    return out;
  }
  function formAt(el) {
    return el.form && el.form.tagName === "FORM" ? el.form : up(el, "form");
  }
  const controls = "button,fieldset,input,object,output,select,textarea";
  // carrierOf is what moves for a <vk-teleport>: itself, or the instance
  // root (<vk-c>) it is all of — a component whose markup's root is a
  // teleport moves whole, its script's root with it.
  function carrierOf(v) {
    let t = v;
    for (let p = t.parentElement; p && p.tagName === "VK-C" && Array.from(p.childNodes).every((n) => n === t || n.nodeType === 8 || n.nodeType === 3 && !n.data.trim()); p = t.parentElement) t = p;
    return t;
  }
  // teleport, once html is in the page, moves the teleports not yet moved,
  // forgets the ones whose place is gone (removing them) and keeps their
  // fields in their forms.
  function teleport(html) {
    if (!teleported.size && !/<vk-teleport\b/.test(html)) return;
    if (html.includes('data-vk-teleport="#vk-overlays"')) overlays();
    quiet(() => {
      for (let again = true; again;) {
        again = false;
        for (const t of teleported) {
          const h = homes.get(t);
          if (t.isConnected && h && h.parent.isConnected) continue;
          teleported.delete(t);
          leave(t);
          t.remove();
          again = true;
        }
      }
      for (const v of Array.from(document.querySelectorAll("vk-teleport[data-vk-teleport]"))) {
        if (teleported.has(carries.get(v))) continue;
        const t = carrierOf(v), to = v.getAttribute("data-vk-teleport") || "body";
        const at = to === "body" ? document.body : to[0] === "#" ? document.getElementById(to.slice(1)) : null;
        if (!at || t.contains(at) || t.parentNode === at) continue; // no target (yet), or there already: it stays in place
        const f = document.activeElement, keep = f && f !== document.body && t.contains(f) ? fieldState(f) : null;
        home(t, t.parentNode, t.previousSibling);
        teleported.add(t);
        carries.set(v, t);
        at.appendChild(t);
        if (keep) {
          try { f.focus({ preventScroll: true }); } catch (_) {}
          if (isField(f)) restore(f, keep);
        }
      }
      for (const t of teleported) associate(t);
    });
  }
  // associate gives the fields of t written in a form outside it form=,
  // and takes back the ones it gave that no longer are.
  function associate(t) {
    const form = up(parentOf(t), "form");
    for (const c of t.querySelectorAll(controls)) {
      const own = c.parentElement.closest("form, vk-teleport");
      if (own && (own.tagName === "FORM" || carries.get(own) !== t)) continue; // in a form, or another teleport
      const mine = c.hasAttribute("data-vk-formed");
      if (c.hasAttribute("form") && !mine) continue; // the server's
      if (!form) {
        if (mine) { c.removeAttribute("form"); c.removeAttribute("data-vk-formed"); }
        continue;
      }
      if (!form.id) { form.id = "vk-form-" + ++mints; minted.add(form); }
      if (c.getAttribute("form") !== form.id) c.setAttribute("form", form.id);
      if (!mine) c.setAttribute("data-vk-formed", "");
    }
  }

  // awayFrom is el's children a script moved elsewhere, still there.
  function awayFrom(el) {
    const s = away.get(el);
    if (!s) return [];
    const out = [];
    for (const o of Array.from(s)) {
      if (!o.isConnected || o.parentNode === el) leave(o);
      else out.push(o);
    }
    return out;
  }

  // elsewhere is the element a script moved n to before the runtime saw it
  // (a dialog open as the page loads): the foreign element where n's first
  // element with an id is.
  function elsewhere(n) {
    if (n.nodeType !== 1) return null;
    const inner = n.id ? n : n.querySelector("[id]");
    const d = inner && document.getElementById(inner.id);
    if (!d) return null;
    let m = d;
    for (let x = inner; x !== n && m; x = x.parentNode) m = m.parentElement;
    return m && m.tagName === n.tagName && foreign.has(m) && !homes.has(m) ? m : null;
  }

  // note reads what the page's scripts changed: the elements they moved,
  // the body's children they added, the attributes and children of the
  // server's elements they changed.
  function note(records) {
    const kids = new Map(), texts = new Map();
    for (const r of records) {
      const t = r.target;
      if (r.type === "characterData") {
        const p = t.parentNode;
        if (!texts.has(t)) texts.set(t, r.oldValue);
        if (p && p.nodeType === 1 && placed.has(p) && !ownedKids.has(p) && !kids.has(p)) kids.set(p, []);
        continue;
      }
      if (r.type === "attributes") {
        if (!placed.has(t) || runtimeAttr.test(r.attributeName)) continue;
        let m = owned.get(t);
        if (!m) owned.set(t, (m = new Map()));
        if (!m.has(r.attributeName)) m.set(r.attributeName, r.oldValue);
        continue;
      }
      let script = false;
      r.removedNodes.forEach((n) => {
        if (n.nodeType === 1 && placed.has(n) && n.isConnected && n.parentNode !== t) {
          if (!homes.has(n)) home(n, t, r.previousSibling);
        } else script = true;
      });
      r.addedNodes.forEach((n) => {
        if (t === base()) foreign.add(n);
        if (!homes.has(n)) script = true;
        if (n.nodeType === 1 && !homes.has(n) && !placed.has(n)) added.add(n);
      });
      if (script && t !== base() && placed.has(t) && !ownedKids.has(t)) {
        if (!kids.has(t)) kids.set(t, []);
        kids.get(t).push(r);
      }
    }
    kids.forEach((rs, t) => ownedKids.set(t, before(t, rs, texts)));
  }

  // before is t's children, as HTML, before records rs changed them.
  function before(t, rs, texts) {
    const nodes = Array.from(t.childNodes);
    for (const r of rs.reverse()) {
      r.addedNodes.forEach((n) => { const i = nodes.indexOf(n); if (i >= 0) nodes.splice(i, 1); });
      let at = r.previousSibling ? nodes.indexOf(r.previousSibling) + 1 : 0;
      if (r.previousSibling && !at) at = r.nextSibling && nodes.includes(r.nextSibling) ? nodes.indexOf(r.nextSibling) : nodes.length;
      nodes.splice(at, 0, ...r.removedNodes);
    }
    const tpl = document.createElement("template");
    nodes.forEach((n) => tpl.content.appendChild(texts.has(n) ? document.createTextNode(texts.get(n)) : n.cloneNode(true)));
    return tpl.innerHTML;
  }

  // keptKids keeps the children a script changed while the server renders
  // what it rendered before.
  function keptKids(el, next) {
    const was = ownedKids.get(el);
    if (was === undefined) return false;
    if (whole(next).innerHTML === was) return true;
    ownedKids.delete(el);
    return false;
  }

  function attrs(el, next) {
    let waiting = false;
    busy.forEach((b) => { waiting = waiting || b.el === el; });
    let own = owned.get(el);
    if (own) own.forEach((server, name) => { if (next.getAttribute(name) !== server) own.delete(name); });
    // hidden belongs to the element's own show binding, put back after the
    // morph anyway: writing the server's here is a set-then-undo
    const vis = next.hasAttribute("data-vk-v") || next.hasAttribute("data-vk-show");
    // the page's first join: what differs from the server's render, the
    // same as the page's HTTP one, is the scripts' that ran before this one
    const seed = (name) => {
      if (!seeding || runtimeAttr.test(name)) return false;
      if (!own) owned.set(el, (own = new Map()));
      own.set(name, next.getAttribute(name));
      return true;
    };
    const sty = awaits.has(el);
    for (const a of Array.from(el.attributes)) {
      if (sty && a.name === "style" || next.hasAttribute(a.name) || a.name === "id" && minted.has(el) || own && own.has(a.name) || vis && a.name === "hidden" || waiting && a.name === "aria-busy" || /^data-vk-(pending|failed)$/.test(a.name) || seed(a.name)) continue;
      el.removeAttribute(a.name);
    }
    for (const a of Array.from(next.attributes)) {
      if (sty && a.name === "style" || own && own.has(a.name) || vis && a.name === "hidden" || el.getAttribute(a.name) === a.value || seed(a.name)) continue;
      el.setAttribute(a.name, a.value);
    }
    if (own && !own.size) owned.delete(el);
    if (next.hasAttribute("id")) minted.delete(el);
    keep(el, next);
    if (checkable(el)) el.indeterminate = el.hasAttribute("data-vk-mixed");
  }

  function serverValue(el) {
    if (checkable(el)) return el.hasAttribute("checked") ? "1" : "";
    if (el.tagName === "TEXTAREA") return el.textContent;
    if (el.tagName === "SELECT") return Array.from(el.options).filter((o) => o.hasAttribute("selected")).map((o) => o.value).join("\0");
    return el.getAttribute("value");
  }

  const textual = (el) => !checkable(el) && el.tagName !== "SELECT";
  const serverText = (el) => (el.tagName === "TEXTAREA" ? el.textContent : el.getAttribute("value")) || "";
  // a field that held a server value takes it when it loses the focus
  document.addEventListener("focusout", (e) => {
    const el = e.target;
    if (!heldServer.has(el)) return;
    unhold(el);
    if (el.isConnected && el !== document.activeElement && textual(el) && el.value !== serverText(el)) takeServer(el);
  }, true);

  function takeServer(el) {
    if (checkable(el)) {
      el.checked = el.hasAttribute("checked");
    } else if (el.tagName === "SELECT") {
      let any = false;
      for (const o of el.options) any = (o.selected = o.hasAttribute("selected")) || any;
      if (!any && !el.multiple && el.options.length) el.selectedIndex = 0;
    } else {
      const v = (el.tagName === "TEXTAREA" ? el.textContent : el.getAttribute("value")) || "";
      if (el.value !== v) el.value = v;
    }
  }

  function fieldState(el) {
    if (checkable(el)) return el.checked;
    if (el.tagName === "SELECT") return Array.from(el.options).map((o) => o.selected ? o.value : null);
    return { value: el.value, start: el.selectionStart, end: el.selectionEnd };
  }

  // restore puts back what a focused field showed: its value and caret.
  function restore(el, seen) {
    if (checkable(el)) {
      el.checked = seen;
    } else if (el.tagName === "SELECT") {
      const chosen = new Set(seen.filter((v) => v !== null));
      for (const o of el.options) o.selected = chosen.has(o.value);
    } else if (el.value !== seen.value) {
      el.value = seen.value;
      try { el.setSelectionRange(seen.start, seen.end); } catch (_) {}
    }
  }

  // Frame-scoped morph. A v2 patch names what changed in an instance's
  // tree; a loop that is all of its container's content (a tbody of rows,
  // a ul of items) and whose rows were mapped to their items by the last
  // morph needs only its changed rows parsed and morphed: the rest stand
  // as that morph left them, which a morph of the same markup leaves alone.
  // The instance's markup goes out with such loops' unchanged rows left out
  // and the container marked; the morph reaching the container morphs the
  // changed rows into theirs. Anything it can't be sure of — the container
  // or its rows changed by anyone but a morph since (loopWatch), rows come,
  // gone or moved, a key that changed, a field holding a server value, a
  // form being reset, a moved element homed inside — morphs the whole
  // container, its left-out rows parsed back in (whole), as before.
  const XHTML = "http://www.w3.org/1999/xhtml";
  const unreached = new Map(); // a parsed container → its loop (scoped's mark), until the morph reaches it
  const loops = new WeakSet(); // containers whose rows a morph mapped to their items, watched
  const stirred = new WeakMap(); // of those, the ones a mutation reached since → the items of the rows it reached, or true: the container itself
  const rowAt = new WeakMap(); // a mapped row → its item (the item frame it renders, which a reorder or a removal keeps)
  const heldEls = new Set(), homeEls = new Set(); // heldServer's fields and homes' elements, to look for inside a container
  let scopedRuns = 0, fastEls = []; // containers morphed row by row, for the verify mode
  let fastRows = new Map(); // this apply's containers morphed row by row → the rows morphed: what bindIn reads
  const loopWatch = typeof MutationObserver === "function" ? new MutationObserver(stir) : null;
  const scopes = () => !!loopWatch && !window.__vkNoScope;
  function stir(records) {
    for (const r of records) {
      for (let n = r.target, row = null; n; row = n, n = n.parentNode) {
        if (!loops.has(n)) continue;
        const s = stirred.get(n), i = row ? rowAt.get(row) : undefined; // the row's item
        if (s === true) break;
        if (i === undefined || row.parentNode !== n) stirred.set(n, true);
        else if (s) s.add(i);
        else stirred.set(n, new Set([i]));
        break;
      }
    }
  }
  // loopTouched is the items of the rows of a mapped container something
  // changed since the last morph, which a morph puts back as it would
  // whole; null when it changed the container itself (rows came or went),
  // or isn't mapped.
  const none = new Set();
  function loopTouched(el) {
    if (!el.isConnected || !loops.has(el)) return null;
    stir(loopWatch.takeRecords());
    const s = stirred.get(el);
    return s === true ? null : s || none;
  }

  // loopShape is the container of a loop between markup out and after: an
  // element of one of these whose start tag ends out and whose end tag
  // starts after; null when it is anything else.
  const loopTags = { tbody: "table", thead: "table", tfoot: "table", tr: "row", ul: "list", ol: "list", div: "block",
    section: "block", article: "block", aside: "block", nav: "block", main: "block", header: "block", footer: "block" };
  // A loop may also sit between fixed siblings (a header row, an empty
  // state): the frame's statics around it, before (whose start tag must be
  // all in before) and after, holding nothing but whole elements and text
  // (rowScan's multi), counted as lead and trail. at is the index in out of
  // the container's start tag's >.
  const alone = { ok: true, nodes: 0, els: 0 };
  function loopShape(out, before, after) {
    if (out[out.length - 1] === ">") {
      const st = out.slice(out.lastIndexOf("<")), m = /^<([a-z][a-z0-9]*)[\t\n\f\r >]/.exec(st);
      if (m && loopTags[m[1]] && st.indexOf(">") === st.length - 1 && after.startsWith("</" + m[1] + ">"))
        return /[\t\n\f\r ]data-vk-(stream|island|ignore|loop)[\t\n\f\r =>]/.test(st) ? null :
          { tag: m[1], cat: loopTags[m[1]], lead: alone, trail: alone, at: out.length - 1 };
    }
    for (let k = before.lastIndexOf("<"); k >= 0; k = k ? before.lastIndexOf("<", k - 1) : -1) {
      const m = /^<([a-z][a-z0-9]*)(?:[\t\n\f\r ][^<>]*)?>/.exec(before.slice(k, k + 512));
      if (!m || !loopTags[m[1]] || /data-vk-(stream|island|ignore|loop)/.test(m[0])) continue;
      const tag = m[1], lead = rowScan(before.slice(k + m[0].length), tag, true);
      if (!lead.ok) continue;
      for (let e = after.indexOf("</" + tag + ">"); e >= 0; e = after.indexOf("</" + tag + ">", e + 1)) {
        const trail = rowScan(after.slice(0, e), tag, true);
        if (trail.ok) return { tag, cat: loopTags[tag], lead, trail, at: out.length - before.length + k + m[0].length - 1 };
      }
      return null;
    }
    return null;
  }

  // rowScan reads a row's markup as the parser will inside a container of
  // the tag: ok when it is one element, written whole, that parses the same
  // apart as in place — no tag the parser closes, moves or reopens by what
  // is around it. mask names the tags whose parse an ancestor of the
  // container could change (fillSafe). Anything it doesn't know is not ok.
  const M = { a: 1, button: 2, form: 4, list: 8, table: 16 };
  const VOID = new Set("area base br col embed hr img input link meta source track wbr".split(" "));
  const RAWTEXT = new Set("script style textarea title iframe noembed noframes".split(" "));
  const HTMLTAGS = new Set(("a abbr address area article aside audio b bdi bdo blockquote br button canvas caption cite code col colgroup " +
    "data dd del details dfn dialog div dl dt em embed fieldset figcaption figure footer form h1 h2 h3 h4 h5 h6 header hgroup hr i " +
    "iframe img input ins kbd label legend li link main map mark menu meta meter nav ol output p picture pre progress q s samp " +
    "script search section slot small source span strong style sub summary sup table tbody td textarea tfoot th thead time title " +
    "tr track u ul var video wbr").split(" "));
  const SVGTAGS = new Set(("svg g path circle rect line polyline polygon ellipse use defs symbol text tspan lineargradient " +
    "radialgradient stop clippath mask pattern image marker").split(" "));
  const PCLOSE = new Set(("address article aside blockquote details dialog div dl fieldset figcaption figure footer form h1 h2 h3 " +
    "h4 h5 h6 header hgroup hr main menu nav ol p pre search section summary table ul li dd dt").split(" "));
  const TABLEKIDS = { table: ["caption", "colgroup", "tbody", "thead", "tfoot", "script", "style"], tbody: ["tr", "script", "style"],
    thead: ["tr", "script", "style"], tfoot: ["tr", "script", "style"], tr: ["td", "th", "script", "style"], colgroup: ["col"] };
  const PARENT = { caption: ["table"], colgroup: ["table"], tbody: ["table"], thead: ["table"], tfoot: ["table"],
    tr: ["tbody", "thead", "tfoot"], td: ["tr"], th: ["tr"], col: ["colgroup"] };
  const blank = /^[\t\n\f\r ]*$/;
  function rowScan(h, container, multi) {
    const no = { ok: false };
    if (h === null || !multi && !h.startsWith("<")) return no;
    const st = [container], len = h.length;
    let i = 0, svg = 0, root = "", mask = 0, nodes = 0, els = 0; // multi: the top-level nodes and elements
    const on = (t) => st.lastIndexOf(t) > 0;
    // tag reads the attributes of the tag whose name ended at i: the index
    // after its >, and whether it ended with />; -1 when the markup ends first
    const tag = () => {
      for (;;) {
        while (i < len && " \t\n\f\r".includes(h[i])) i++;
        if (i >= len) return -1;
        if (h[i] === ">") return i++, 0;
        if (h[i] === "/") { if (h[i + 1] === ">") return i += 2, 1; i++; continue; }
        i++; // an attribute's name: its first character may be anything
        while (i < len && !" \t\n\f\r/>=".includes(h[i])) i++;
        while (i < len && " \t\n\f\r".includes(h[i])) i++;
        if (h[i] !== "=") continue;
        i++;
        while (i < len && " \t\n\f\r".includes(h[i])) i++;
        if (h[i] === '"' || h[i] === "'") {
          const e = h.indexOf(h[i], i + 1);
          if (e < 0) return -1;
          i = e + 1;
        } else while (i < len && !" \t\n\f\r>".includes(h[i])) i++;
      }
    };
    while (i < len) {
      const lt = h.indexOf("<", i), text = h.slice(i, lt < 0 ? len : lt);
      if (text) {
        if (st.length === 1 && !multi || text.includes("\0")) return no; // outside the row
        if (!svg && TABLEKIDS[st[st.length - 1]] && !blank.test(text)) return no; // fostered
        if (st.length === 1) nodes++;
      }
      if (lt < 0) {
        if (multi && st.length === 1) break;
        return no; // the row isn't closed
      }
      i = lt;
      const c = h[i + 1];
      if (c === "!") {
        if (!h.startsWith("<!--", i) || h.startsWith("<!-->", i) || h.startsWith("<!--->", i)) return no;
        const e = h.indexOf("-->", i + 4);
        if (e < 0 || h.slice(i + 4, e).includes("--!>")) return no;
        if (st.length === 1) return no;
        i = e + 3;
        continue;
      }
      const end = c === "/", n0 = i + (end ? 2 : 1);
      if (!/[a-zA-Z]/.test(h[n0] || "")) {
        if (end || c === "?") return no;
        i++; // a < of text
        if (st.length === 1) return no;
        if (!svg && TABLEKIDS[st[st.length - 1]]) return no;
        continue;
      }
      i = n0;
      while (i < len && !" \t\n\f\r/>".includes(h[i])) i++;
      const name = h.slice(n0, i).toLowerCase();
      if (!/^[a-z][a-z0-9]*$/.test(name)) return no;
      const self = tag();
      if (self < 0) return no;
      if (end) {
        if (st.length === 1 || st[st.length - 1] !== name) return no;
        st.pop();
        if (svg && name === "svg") svg--;
        if (st.length === 1 && i !== len && !multi) return no; // a second root
        continue;
      }
      if (st.length === 1 && lt !== 0 && !multi) return no;
      if (st.length === 1) { nodes++; els++; }
      const top = st[st.length - 1];
      if (svg) {
        if (!SVGTAGS.has(name)) return no;
        if (!self) st.push(name);
        if (name === "svg" && !self) svg++;
      } else {
        if (!HTMLTAGS.has(name) && name !== "svg") return no;
        if (TABLEKIDS[top] && !TABLEKIDS[top].includes(name)) return no;
        if (PARENT[name] && !PARENT[name].includes(top)) return no;
        if (PCLOSE.has(name) && on("p")) return no;
        if (/^h[1-6]$/.test(name) && /^h[1-6]$/.test(top)) return no;
        if ((name === "a" || name === "button" || name === "form") && on(name)) return no;
        if (name === "li") for (let k = st.length - 1; k > 0; k--) { if (st[k] === "li") return no; if (/^(ul|ol|menu)$/.test(st[k])) break; }
        if (name === "dd" || name === "dt") for (let k = st.length - 1; k > 0; k--) { if (st[k] === "dd" || st[k] === "dt") return no; if (st[k] === "dl") break; }
        if (name === "a") mask |= M.a;
        else if (name === "button") mask |= M.button;
        else if (name === "form") mask |= M.form;
        else if (name === "li" || name === "dd" || name === "dt") mask |= M.list;
        else if (PARENT[name]) mask |= M.table;
        if (name === "svg") { if (self) return no; svg++; st.push(name); }
        else if (VOID.has(name)) { /* no end tag */ }
        else if (self) return no; // /> doesn't end an HTML element
        else {
          st.push(name);
          if (RAWTEXT.has(name)) {
            const re = new RegExp("</" + name + "[\\t\\n\\f\\r />]", "ig");
            re.lastIndex = i;
            const m = re.exec(h);
            if (!m || name === "script" && h.slice(i, m.index).includes("<!--")) return no;
            i = m.index;
          }
        }
      }
      if (multi) continue;
      if (st.length === 1 && root) return no;
      if (!root) root = name;
      if (st.length === 1 && i !== len) return no; // a void root, and more after it
    }
    if (multi) return st.length === 1 ? { ok: true, nodes, els, mask } : no;
    return st.length === 1 && root ? { ok: true, root: root.toUpperCase(), mask } : no;
  }

  // fillSafe: a container's left-out rows can be parsed apart (whole) and
  // come out as in place: nothing above it in the instance's markup changes
  // how they parse.
  function fillSafe(c, mk) {
    const cat = mk.shape.cat, m = mk.mask;
    let divs = c.tagName === "DIV";
    for (let a = c.parentNode; a && a.nodeType === 1; a = a.parentNode) {
      const t = a.tagName;
      if (a.namespaceURI !== XHTML || /^(SELECT|OPTION|OPTGROUP|DATALIST|TEMPLATE|OBJECT|APPLET|MARQUEE|TEXTAREA|NOSCRIPT|P)$/.test(t)) return false;
      if (t === "FORM" && m & M.form) return false;
      if (cat === "list" || cat === "block") {
        if (t === "A" && m & M.a || t === "BUTTON" && m & M.button || t === "NOBR") return false;
        if (/^(TD|TH|CAPTION)$/.test(t) && m & M.table) return false;
        if (divs && /^(LI|DD|DT)$/.test(t) && m & M.list) return false;
        if (!/^(DIV|ADDRESS)$/.test(t)) divs = false;
      }
    }
    return true;
  }

  // scopedNext parses scoped markup and registers its containers; null
  // when the parse isn't what the markup promised, for the whole markup.
  function scopedNext(id, sk, parse) {
    const keep = new Set();
    for (let tries = 0; sk && tries < 3; tries++) {
      const p = parse(sk.html), root = p.next;
      if (!root) return null;
      const nodes = Array.from(root.querySelectorAll("[data-vk-loop]"));
      if (root.nodeType === 1 && root.hasAttribute("data-vk-loop")) nodes.unshift(root);
      if (nodes.length !== sk.marks.length) return null;
      const got = new Map();
      let again = false;
      for (const c of nodes) {
        const n = +c.getAttribute("data-vk-loop"), mk = sk.marks[n];
        if (!mk || got.has(n) || c.namespaceURI !== XHTML || c.tagName !== mk.shape.tag.toUpperCase()) return null;
        got.set(n, c);
        const { lead, trail } = mk.shape, rows = mk.rows ? mk.rows.length : mk.block.c.length;
        if (c.childNodes.length !== lead.nodes + rows + trail.nodes || c.children.length !== lead.els + rows + trail.els) return null;
        if (mk.rows && !fillSafe(c, mk)) { keep.add(n); again = true; }
      }
      if (again) { sk = trees.scoped(id, keep); continue; }
      for (const [n, c] of got) { c.removeAttribute("data-vk-loop"); unreached.set(c, sk.marks[n]); }
      return { html: sk.html, bind: sk.bind, next: root, doc: p.doc };
    }
    return null;
  }

  // whole puts back the left-out rows of the scoped containers in n: what
  // copies or reads n's markup sees all of it.
  function whole(n) {
    if (unreached.size) for (const [c, mk] of unreached) if (n === c || n.contains(c)) fillRows(c, mk);
    return n;
  }
  function fillRows(c, mk) {
    unreached.delete(c);
    if (!mk.rows) return;
    const t = document.createElement("template");
    t.innerHTML = mk.infos.map((x) => x.h).join("");
    const off = mk.shape.lead.nodes;
    for (let k = 0; k < mk.rows.length; k++) c.removeChild(c.childNodes[off]);
    c.insertBefore(t.content, c.childNodes[off] || null);
    mk.rows = null;
  }

  // loop morphs a scoped container: row by row when its rows stand as the
  // last morph left them, else whole.
  function loop(el, next, mk) {
    if (keptText(el, next) || keptKids(el, next)) return void (mk.block.at = null);
    const at = mk.block.at;
    if (mk.rows && unreached.get(next) === mk && rowsStill(el, next, mk, at) && (!mk.perm || arrange(el, mk, at))) { // the rows the last morph left: only the changed ones
      unreached.delete(next);
      const off = mk.shape.lead.nodes, pairs = mk.rows.map((i, j) => [el.childNodes[off + i], next.childNodes[off + j]]), was = loopKeys;
      loopKeys = at.unique;
      try { for (const [a, b] of pairs) morph(a, b); } finally { loopKeys = was; }
      for (const i of mk.rows) rowAt.set(el.childNodes[off + i], mk.block.c[i]); // a row a morph replaced is its item's
      // a morph sets every checkbox's indeterminate from the server's markup
      const inputs = at.inputs || pairs.some(([a]) => a.querySelector("input"));
      if (inputs) for (const c of el.querySelectorAll("input")) if (checkable(c)) c.indeterminate = c.hasAttribute("data-vk-mixed");
      scopedRuns++;
      fastEls.push(el);
      fastRows.set(el, mk.rows.map((i) => off + i));
      if (window.__vkVerify) { const by = window.__vkScoped ||= {}; by[el.id] = (by[el.id] || 0) + 1; } // for the tests: each container's row-by-row morphs
      return settled(el, mk, { keys: mk.perm ? mk.perm.map((i) => at.keys[i]) : at.keys, unique: at.unique, inputs });
    }
    whole(next);
    children(el, next);
    settled(el, mk, null);
  }

  function rowsStill(el, next, mk, at) {
    // what is waiting to be noted now is this morph's own: the scripts' was noted before it began
    loopWatch.takeRecords();
    const s = stirred.get(el), perm = mk.perm;
    if (!at || at.el !== el || seeding || regen && regen.contains(el) || !el.isConnected || !loops.has(el) || s === true) return false;
    if (s && s.size) { // each touched row is morphed, or gone
      const k = placesOf(mk.block.c);
      for (const it of s) if (k.has(it) && !mk.rows.includes(k.get(it))) return false;
    }
    const off = mk.shape.lead.nodes;
    if (el.childNodes.length !== off + at.items.length + mk.shape.trail.nodes || awayFrom(el).length) return false;
    for (const h of heldEls) if (!h.isConnected) heldEls.delete(h); else if (el.contains(h)) return false;
    for (const m of homeEls) { const h = homes.get(m); if (h && h.parent && el.contains(h.parent)) return false; }
    const was = loopKeys;
    loopKeys = at.unique;
    try {
      for (let j = 0; j < mk.rows.length; j++) {
        const i = perm ? perm[mk.rows[j]] : mk.rows[j], live = el.childNodes[off + i], n = next.childNodes[off + j];
        if (!live || live.nodeType !== 1 || n.nodeType !== 1 || live.tagName !== n.tagName || foreign.has(live) || added.has(live) ||
          keyOf(live) !== at.keys[i] || keyOf(n) !== at.keys[i]) return false;
      }
    } finally { loopKeys = was; }
    return true;
  }

  // arrange puts a reordered loop's rows, as the last morph left them, in
  // the new order (perm: each row's old index), moving the fewest: the rows
  // of a longest run already in order stay. The rows perm doesn't take (at:
  // the rows the last morph left) go first. false, changing nothing, when
  // a row that would move holds the focus, which a move would blur.
  function arrange(el, mk, at) {
    const off = mk.shape.lead.nodes, perm = mk.perm, inOrder = perm.every((i, j) => !j || perm[j - 1] < i);
    const kids = Array.from(el.childNodes); // read in order once: a NodeList read out of order walks to each index
    const rows = inOrder ? null : perm.map((i) => kids[off + i]), stay = inOrder ? null : increasing(perm);
    const f = document.activeElement;
    if (!inOrder && f && f !== document.body && rows.some((r, j) => !stay[j] && r.contains(f))) return false;
    if (perm.length < at.items.length) {
      const taken = new Set(perm);
      for (let i = 0; i < at.items.length; i++) if (!taken.has(i)) el.removeChild(kids[off + i]);
    }
    if (!inOrder) for (let j = perm.length - 1, ref = el.childNodes[off + perm.length] || null; j >= 0; ref = rows[j--]) if (!stay[j]) el.insertBefore(rows[j], ref);
    return true;
  }
  // placesOf maps each item of a block to its index.
  const placesOf = (items) => { const m = new Map(); items.forEach((it, k) => m.set(it, k)); return m; };
  // increasing marks a longest increasing run of xs, its negative values
  // left out.
  function increasing(xs) {
    const tails = [], prev = [];
    xs.forEach((x, j) => {
      if (x < 0) return;
      let lo = 0, hi = tails.length;
      while (lo < hi) { const m = (lo + hi) >> 1; if (xs[tails[m]] < x) lo = m + 1; else hi = m; }
      prev[j] = lo ? tails[lo - 1] : -1;
      tails[lo] = j;
    });
    const out = xs.map(() => false);
    for (let j = tails.length ? tails[tails.length - 1] : -1; j >= 0; j = prev[j]) out[j] = true;
    return out;
  }

  // settled maps a morphed container's rows to its items, when they are
  // one element each, in order, the server's; else it forgets them.
  function settled(el, mk, kept) {
    const b = mk.block, n = b.c.length, off = mk.shape.lead.nodes, all = el.childNodes;
    b.at = null;
    if (!loopWatch || all.length !== off + n + mk.shape.trail.nodes || ownedKids.has(el) || awayFrom(el).length) return;
    // row by row (kept), the rows are the ones checked last time: a row's morph keeps its element
    if (!kept) {
      for (let i = 0; i < n; i++) {
        const c = all[off + i];
        if (c.nodeType !== 1 || c.tagName !== mk.scans[i].root || foreign.has(c) || added.has(c)) return;
      }
      for (let i = 0; i < all.length; i++) if (foreign.has(all[i]) || added.has(all[i])) return; // the fixed siblings too
    }
    let at = kept;
    if (!at) {
      const unique = uniqueLoopKeys(el), was = loopKeys;
      loopKeys = unique;
      try { at = { keys: Array.from({ length: n }, (_, i) => keyOf(all[off + i])), unique, inputs: !!el.querySelector("input") }; } finally { loopKeys = was; }
    }
    b.at = { el, items: b.c, keys: at.keys, unique: at.unique, inputs: at.inputs };
    if (!kept) for (let i = 0; i < n; i++) rowAt.set(all[off + i], b.c[i]);
    if (!loops.has(el)) { loops.add(el); loopWatch.observe(el, { subtree: true, childList: true, attributes: true, characterData: true }); }
    stirred.delete(el);
  }

  // applyScoped is applyIn for scoped markup, pageScoped pageIn's.
  function applyScoped(u, el) {
    stir(loopWatch.takeRecords());
    const parse = (h) => ({ next: fragment(h).firstElementChild });
    const p = scopedNext(u.id, u.html.sk, parse);
    if (!p) { unreached.clear(); return applyIn({ id: u.id, html: trees.html(u.id) }); }
    const runs = scopedRuns;
    fastEls = [];
    fastRows = new Map();
    listenIn(p.html);
    try { if (el && p.next) morph(el, p.next); } finally { unreached.clear(); loopWatch.takeRecords(); }
    const now = el && el.isConnected ? el : byID(u.id);
    bindIn(now, p.html + (p.bind ? " data-vk-b" : ""), fastRows);
    if (scopedRuns !== runs && window.__vkVerify && now) verify(u.id, now, () => {
      const html = trees.html(u.id);
      morph(now, parse(html).next);
      bindIn(now, html);
    });
    return now;
  }
  function pageScoped(sk) {
    stir(loopWatch.takeRecords());
    const parse = (h) => {
      if (!/<(html|body)[\s>]/i.test(h)) return { next: fragment(h) };
      const doc = new DOMParser().parseFromString(h, "text/html");
      return { doc, next: doc.body };
    };
    const p = scopedNext("c0", sk, parse);
    if (!p) { unreached.clear(); return pageIn(trees.html("c0")); }
    const runs = scopedRuns;
    fastEls = [];
    fastRows = new Map();
    if (p.doc && !hosted) head(p.doc);
    listenIn(p.html);
    try { children(base(), p.next); } finally { unreached.clear(); loopWatch.takeRecords(); }
    bindIn(base(), p.html + (p.bind ? " data-vk-b" : ""), fastRows);
    if (scopedRuns !== runs && window.__vkVerify) verify("c0", base(), () => {
      const html = trees.html("c0");
      children(base(), parse(html).next);
      bindIn(base(), html);
    });
  }

  // verify (window.__vkVerify, which the browser tests set) morphs what a
  // frame-scoped morph left with the whole markup: a morph that changes
  // anything — an attribute or a text it leaves other than it was, a node
  // it puts in or takes out, nodes in another order — means the two
  // differ. (A morph may take an attribute off and the runtime put it
  // back, a stream's row count: that is no change.)
  function verify(id, root, again) {
    // what differs can only be in the containers morphed row by row: the
    // rest went the same way (and a whole morph isn't always idempotent: a
    // script's moved elements)
    const fast = fastEls.filter((e) => e.isConnected), within = (n) => fast.some((e) => e === n || e.contains(n));
    const nodes = () => { const out = []; for (const e of fast) { const w = document.createTreeWalker(e); while (w.nextNode()) out.push(w.currentNode); } return out; };
    const rec = new MutationObserver(() => {}), before = nodes();
    rec.observe(root, { subtree: true, childList: true, attributes: true, characterData: true, attributeOldValue: true, characterDataOldValue: true });
    try { again(); } finally { loopWatch.takeRecords(); }
    const rs = rec.takeRecords();
    rec.disconnect();
    const where = (n) => { const out = []; for (; n && n.nodeType === 1 && n !== document.body; n = n.parentNode) out.unshift(n.tagName.toLowerCase() + (n.id ? "#" + n.id : "")); return out.join(">") || "body"; };
    const first = new Map(), gone = new Set(), came = new Set(), what = [];
    for (const r of rs) {
      if (!within(r.target)) continue;
      if (r.type === "childList") {
        r.removedNodes.forEach((n) => { if (came.has(n)) came.delete(n); else gone.add(n); });
        r.addedNodes.forEach((n) => { if (gone.has(n)) gone.delete(n); else came.add(n); });
        continue;
      }
      const k = r.type === "attributes" ? r.attributeName : "";
      let m = first.get(r.target);
      if (!m) first.set(r.target, (m = new Map()));
      if (!m.has(k)) m.set(k, r.oldValue);
    }
    first.forEach((m, t) => m.forEach((old, k) => {
      const now = k ? t.getAttribute(k) : t.nodeValue;
      if (now !== old) what.push((k ? "attribute " + k + " of " + where(t) : "text in " + where(t.parentNode)) + ": " + JSON.stringify(old) + " → " + JSON.stringify(now));
    }));
    gone.forEach((n) => what.push("took out " + (n.nodeType === 1 ? where(n) || n.tagName : JSON.stringify(n.nodeValue))));
    came.forEach((n) => what.push("put in " + (n.nodeType === 1 ? n.tagName.toLowerCase() + " in " + where(n.parentNode) : JSON.stringify(n.nodeValue))));
    const after = nodes();
    if (!what.length && (after.length !== before.length || after.some((n, i) => n !== before[i]))) what.push("nodes moved");
    if (!what.length) return;
    const msg = "frame-scoped morph of " + id + " differs from the whole morph: " + what.slice(0, 5).join("; ");
    console.error("vuka: " + msg);
    (window.__vkDiverged ||= []).push(msg);
    if (typeof window.__vkVerifyFail === "function") window.__vkVerifyFail(msg);
  }

  // Protocol v2: the server sends each instance's render tree, frames of
  // statics (sent once per connection, by id) around dynamics (markup,
  // nested frames, blocks of item frames, instance references), then only
  // the changes to it. tree() keeps a connection's trees and turns them back
  // into each changed instance's HTML for morph, as nexus and LiveView do.
  function tree() {
    const statics = new Map(), strs = new Map(), held = new Map(); // id → frame, or {html}
    let gen = 0; // the apply running: a block made or stepped by it has its g
    let marking = false; // an apply is writing the HTML of the instances it names
    const bad = (what) => { throw new Error("bad tree: " + what); };
    const frame = (o) => {
      if (o.s) statics.set(o.t, o.s);
      const s = statics.get(o.t);
      if (!s || !Array.isArray(o.d) || s.length !== o.d.length + 1) bad("statics " + o.t);
      return { t: o.t, d: o.d.map(dyn) };
    };
    const dyn = (v) => {
      if (typeof v === "string") {
        if (v.startsWith(' data-vk-stream="')) { const b = /data-vk-batch="([^"]*)"/.exec(v); if (b) carried.add(b[1]); }
        return v;
      }
      if (!v || typeof v !== "object") bad("dynamic");
      if (v.r !== undefined) {
        if (v.v !== undefined) strs.set(v.r, v.v);
        return strs.has(v.r) ? strs.get(v.r) : bad("string " + v.r);
      }
      if (v.c) return { c: v.c.map(frame), g: gen };
      if (v.id !== undefined) return { id: v.id };
      if (v.st) { carried.add(v.st.b); return streamAttrs(v.st); }
      return frame(v);
    };
    const update = (f, u) => {
      if (!f || !f.d) bad("change of a non-frame");
      for (const k in u) {
        if (!(+k < f.d.length)) bad("dynamic " + k);
        f.d[+k] = change(f.d[+k], u[k]);
      }
      f.info = undefined; // its markup changed
      return f;
    };
    // switched: the one item of an {if} or {match} block was replaced by
    // an item of other statics, another branch; it renders marked (brMark).
    const switched = (old, now) => {
      if (old && old.c && old.c.length === 1 && now.c.length === 1 && old.c[0] !== now.c[0] && old.c[0].t !== now.c[0].t) now.c[0].br = gen;
      return now;
    };
    const change = (old, x) => {
      if (x && x.u) return update(old, x.u);
      if (x && x.k) {
        if (!old || !old.c) bad("steps on a non-block");
        const out = [], dirty = [];
        // inPlace: only items changed where they are, no item came, went or
        // moved; perm: each new item's old index, while every item is an old
        // one, taken once (a reorder, a removal, or both)
        let i = 0, inPlace = true, perm = [];
        for (const st of x.k) {
          if (typeof st === "number") {
            if (st > 0) {
              if (i + st > old.c.length) bad("past the items");
              for (let n = 0; n < st; n++) { if (perm) perm.push(i); out.push(old.c[i++]); }
            } else { i -= st; inPlace = false; }
          } else if (st.m !== undefined) {
            if (!old.c[st.m]) bad("item " + st.m);
            if (st.u) dirty.push(out.length);
            if (perm) perm.push(st.m);
            out.push(st.u ? update(old.c[st.m], st.u) : old.c[st.m]);
            inPlace = false;
          } else if (st.u) {
            if (i >= old.c.length) bad("past the items");
            dirty.push(out.length);
            if (perm) perm.push(i);
            out.push(update(old.c[i++], st.u));
          } else { out.push(frame(st)); inPlace = false; perm = null; }
        }
        if (i !== old.c.length) inPlace = false;
        if (inPlace) return { c: out, g: gen, dirty, at: old.at };
        if (perm && perm.length <= old.c.length && new Set(perm).size === perm.length) return { c: out, g: gen, dirty, at: old.at, perm };
        return switched(old, { c: out, g: gen });
      }
      if (x && x.p) {
        if (typeof old !== "string") bad("token patch of a non-string");
        return patchText(old, x.p);
      }
      if (x && x.cp) {
        if (typeof old !== "string" || !old.startsWith(mountPre)) bad("props patch of a non-mount");
        return mountPatch(old, x.cp, bad);
      }
      const now = dyn(x);
      return now && now.c ? switched(old, now) : now;
    };
    const html = (id, seen) => {
      const h = held.get(id);
      if (!h || seen.has(id)) bad("instance " + id);
      if (h.html !== undefined) return h.html;
      seen.add(id);
      const out = frameHTML(h, seen);
      seen.delete(id);
      return out;
    };
    const frameHTML = (f, seen) => {
      const s = statics.get(f.t);
      let out = s[0];
      f.d.forEach((d, i) => {
        if (typeof d === "string") out += d;
        else if (d.c) d.c.forEach((it) => { out += itemHTML(it, seen); });
        else if (d.id !== undefined) out += html(d.id, seen);
        else out += frameHTML(d, seen);
        out += s[i + 1];
      });
      return out;
    };
    const itemHTML = (it, seen) => marking && it.br === gen ? brMark(frameHTML(it, seen), it.t) : frameHTML(it, seen);
    // apply takes a message's entries and returns the new HTML of each
    // instance they name; render (true) starts over.
    const apply = (entries, render) => {
      gen++;
      if (render) { statics.clear(); strs.clear(); held.clear(); }
      for (const e of entries) {
        if (e.html !== undefined) held.set(e.id, { html: e.html });
        else if (e.full) held.set(e.id, frame(e.tree));
        else if (held.has(e.id) && held.get(e.id).d) update(held.get(e.id), e.tree && e.tree.u);
        else bad("change of instance " + e.id);
      }
      const out = {};
      marking = true;
      try {
        for (const e of entries) {
          const sk = scopes() ? scoped(e.id, new Set()) : null;
          out[e.id] = sk ? { sk } : html(e.id, new Set());
        }
      } finally { marking = false; }
      if (render || entries.some((e) => e.full)) prune();
      return out;
    };
    // prune drops the instances c0 no longer reaches.
    const prune = () => {
      const keep = new Set(), walk = (d) => {
        if (!d || typeof d !== "object") return;
        if (d.id !== undefined) { if (!keep.has(d.id)) { keep.add(d.id); walk(held.get(d.id)); } }
        else (d.c || d.d || []).forEach(walk);
      };
      keep.add("c0");
      walk(held.get("c0"));
      for (const id of held.keys()) if (!keep.has(id)) held.delete(id);
    };
    // item is what a loop's item frame renders, kept until the item
    // changes: its markup (none when it shows another instance, which can
    // change without it) and, per container, how it parses (rowScan).
    const item = (f) => {
      if (f.info) return f.info;
      let refs = false;
      const walk = (x) => {
        if (!x || typeof x !== "object") return;
        if (x.id !== undefined) refs = true;
        else (x.c || x.d || []).forEach(walk);
      };
      walk(f);
      const h = refs ? null : frameHTML(f, new Set());
      return (f.info = { h, scans: {}, bind: h !== null && / data-vk-(b|show|v)/.test(h) });
    };
    const scanOf = (inf, tag) => inf.scans[tag] || (inf.scans[tag] = rowScan(inf.h, tag));
    // scoped is an instance's markup for a frame-scoped morph: each loop
    // that is all of its container's content marks the container
    // (data-vk-loop); a loop whose rows still stand as the last morph left
    // them is left out but for its changed rows (omit). keep holds the
    // loops not to leave out. null when there is no loop to mark.
    const scoped = (id, keep) => {
      const h = held.get(id);
      if (!h || h.html !== undefined) return null;
      const marks = [], seen = new Set([id]);
      let bind = false;
      const fr = (f) => {
        const s = statics.get(f.t);
        let out = s[0];
        f.d.forEach((d, i) => {
          if (typeof d === "string") out += d;
          else if (d.c && marking && d.c.some((it) => it.br === gen)) d.c.forEach((it) => { out += itemHTML(it, seen); });
          else if (d.c) {
            const shape = d.c.length ? loopShape(out, s[i], s[i + 1]) : null;
            const infos = shape && d.c.map(item);
            const scans = infos && !infos.some((x) => x.h === null) && infos.map((x) => scanOf(x, shape.tag));
            if (!scans || scans.some((x) => !x.ok)) {
              d.c.forEach((it) => { out += frameHTML(it, seen); });
            } else {
              // a reorder or a removal (perm) leaves out its rows too: the
              // morph drops the rows gone and moves the rows the last morph
              // left into the new order; a touched row gone goes with them
              const n = marks.length, at = d.at, perm = d.g === gen && d.perm || null;
              const touched = !keep.has(n) && (d.g !== gen || d.dirty) && at && (perm || at.items.length === d.c.length) &&
                d.c.every((x, k) => x === at.items[perm ? perm[k] : k]) ? loopTouched(at.el) : null;
              const k = touched && touched.size ? placesOf(d.c) : null;
              const rows = touched && [...new Set([...(d.g === gen ? d.dirty : []), ...(k ? [...touched].filter((it) => k.has(it)).map((it) => k.get(it)) : [])])].sort((a, b) => a - b);
              out = out.slice(0, shape.at) + ' data-vk-loop="' + n + '"' + out.slice(shape.at);
              if (rows) rows.forEach((k) => { out += infos[k].h; });
              else infos.forEach((x) => { out += x.h; });
              if (rows) bind = bind || infos.some((x) => x.bind);
              marks.push({ block: d, shape, scans, mask: scans.reduce((m, x) => m | x.mask, 0), rows, infos, perm: rows ? perm : null });
            }
          } else if (d.id !== undefined) out += html(d.id, seen);
          else out += fr(d);
          out += s[i + 1];
        });
        return out;
      };
      const out = fr(h);
      return marks.length ? { html: out, marks, bind } : null;
    };
    return { apply, page: () => html("c0", new Set()), html: (id) => html(id, new Set()), scoped };
  }

  // brMark is the markup h of a branch with data-vk-br="id" on each of its
  // top-level elements.
  function brMark(h, id) {
    const at = [];
    let depth = 0, i = 0;
    while (i < h.length) {
      const lt = h.indexOf("<", i);
      if (lt < 0) break;
      if (h.startsWith("<!--", lt)) { const e = h.indexOf("-->", lt + 4); i = e < 0 ? h.length : e + 3; continue; }
      const m = /^<(\/?)([a-zA-Z][^\s/>]*)/.exec(h.slice(lt, lt + 64));
      if (!m) { i = lt + 1; continue; }
      const name = m[2].toLowerCase();
      if (m[1]) { depth--; i = h.indexOf(">", lt) + 1 || h.length; continue; }
      let j = lt + m[0].length, q = "";
      for (; j < h.length; j++) {
        const c = h[j];
        if (q) { if (c === q) q = ""; } else if (c === '"' || c === "'") q = c; else if (c === ">") break;
      }
      const selfClosed = h[j - 1] === "/";
      if (!depth) at.push(lt + m[0].length);
      i = j + 1;
      if (VOID.has(name) || selfClosed) continue;
      if (RAWTEXT.has(name)) {
        const e = h.toLowerCase().indexOf("</" + name, i);
        i = e < 0 ? h.length : h.indexOf(">", e) + 1 || h.length;
        continue;
      }
      depth++;
    }
    let out = "", from = 0;
    for (const p of at) { out += h.slice(from, p) + ' data-vk-br="' + id + '"'; from = p; }
    return out + h.slice(from);
  }

  // streamAttrs writes a stream container's attributes back from their
  // compact form ({"st":…}): what the server renders for the HTTP render, v1
  // and a join without the extension. Operations are one letter — "r" a
  // reset, "d" a delete, "e" and "s" an insert at the end or the start, a
  // number one before that row — and a batch starting with a reset counts
  // its rows as the server does.
  const attrText = (s) => String(s).replace(/&/g, "&amp;").replace(/</g, "&lt;").replace(/>/g, "&gt;").replace(/"/g, "&#34;").replace(/'/g, "&#39;");
  function streamAttrs(st) {
    const a = (name, v) => " " + name + '="' + attrText(v) + '"';
    let out = a("data-vk-stream", st.n) + a("data-vk-batch", st.b);
    if (st.l) out += a("data-vk-limit", st.l);
    if (st.tr) out += a("data-vk-trim", st.tr === "s" ? "start" : "end");
    if (!Array.isArray(st.o) || !st.o.length) return out;
    let rows = 0;
    const ops = st.o.map((o) => {
      if (o[0] === "r") return ["reset"];
      if (o[0] === "d") return ["delete", o[1]];
      rows++;
      return ["insert", o[1], typeof o[0] === "number" ? o[0] : o[0] === "s" ? "start" : "end"];
    });
    out += a("data-vk-ops", JSON.stringify(ops));
    if (ops[0][0] === "reset") {
      if (st.l) rows = Math.min(rows, st.l);
      out += a("data-vk-rows", rows) + (rows ? "" : " data-vk-empty");
    }
    return out;
  }

  // patchText applies a token patch: both strings cut before every "<" and
  // after every ">", '"' and "&#34;"; n copies the next n old tokens, -n
  // skips them, a string is inserted, [p, n] copies n old tokens from p.
  // mountPatch applies a live parent's patch of a client component's props
  // ({"cp": {prop: {"v": value} | {"k": steps}}}, ui's ClientMountPatch) to
  // its mount attribute, a tree's dynamic: the props it names take their
  // new values, a keyed list's steps applied to it (stepValues), no diff:
  // the rows of the range over it come in the same patch, moved by the
  // tree's own steps.
  const mountPre = ' data-vk-c="';
  function mountPatch(old, cp, bad) {
    let m;
    try { m = JSON.parse(unattr(old.slice(mountPre.length, -1))); } catch (_) { bad("mount"); }
    if (!m.p) bad("props patch of a mount with none");
    for (const k in cp) {
      const ch = cp[k];
      if (!(k in m.p) || !ch) bad("props patch of prop " + k);
      if (ch.k) {
        try { m.p[k] = stepValues(m.p[k] || [], ch.k); } catch (_) { bad("steps of prop " + k); }
      } else m.p[k] = ch.v;
    }
    return mountPre + attrText(JSON.stringify(m)) + '"';
  }
  const unattr = (s) => s.replace(/&(#\d+|#x[0-9a-f]+|amp|lt|gt|quot|apos);/gi, (e, c) => c[0] === "#" ? String.fromCodePoint(c[1] === "x" || c[1] === "X" ? parseInt(c.slice(2), 16) : +c.slice(1)) : { amp: "&", lt: "<", gt: ">", quot: '"', apos: "'" }[c.toLowerCase()]);
  function patchText(old, steps) {
    const toks = old.split(/(?=<)|(?<=>|"|&#34;)/);
    let out = "", i = 0;
    for (const st of steps) {
      if (typeof st === "string") out += st;
      else if (Array.isArray(st)) out += toks.slice(st[0], st[0] + st[1]).join("");
      else if (st > 0) { out += toks.slice(i, i + st).join(""); i += st; }
      else i -= st;
    }
    return out;
  }

  // JS commands: data-vk-js-<event>='[[name, args], …]' changes the page in
  // the browser, in order; a render or patch may carry commands to run once
  // it is applied ("js": [{"id", "ops"}]), on that instance's root.
  const warned = new Set();
  const warn = (what) => { if (!warned.has(what)) { warned.add(what); console.warn("vuka: " + what); } };

  function commands(el, e) {
    let ops;
    try { ops = JSON.parse(el.getAttribute("data-vk-js-" + e.type)); } catch (_) {}
    if (!Array.isArray(ops)) return warn("bad JS commands in data-vk-js-" + e.type);
    if (ops.some((o) => o[0] === "push" || o[0] === "open")) prevent(el, e); // else a submit goes on: a plain form post
    return run(el, ops, e);
  }

  function pushed(list) {
    for (const p of list || []) {
      const root = byID(p.id);
      serverWrite = true;
      if (root) try { run(root, p.ops || [], null, []); } catch (err) { fail("live: a pushed command failed: " + err.message); } finally { serverWrite = false; }
    }
  }

  // run runs ops on behalf of el (this) for event e (null when pushed); false
  // means a confirm was declined or a call stopped the chain. A chain records
  // what its steps change (rec) until a push takes the record as its
  // predictions; a chain run from inside one (exec) shares its record, and r
  // starts a record of its own (or carries one across a call it waits for).
  function run(el, ops, e, r) {
    const was = writer;
    if (e && e.type) writer = e.type + (el && el.id ? " #" + el.id : el && el.tagName ? " <" + el.tagName.toLowerCase() + ">" : "");
    try {
      if (rec && !r) return steps(el, ops, e);
      const outer = rec;
      rec = r || [];
      try { return steps(el, ops, e); } finally { rec = outer; }
    } finally { if (dirty.size) flushStates(); writer = was; }
  }

  function steps(el, ops, e) {
    for (let i = 0; i < ops.length; i++) {
      const [name, a = {}] = ops[i];
      if (dirty.size && !/^state_/.test(name)) flushStates(); // the chain's writes land before its next other step
      if (name === "call") {
        const out = call(el, a, e), rest = ops.slice(i + 1), r = rec;
        if (out === false) return false;
        if (out === stop) return refuse(el, rest, r), false;
        if (out && typeof out.then === "function") {
          out.then((v) => { if (v !== false) run(el, rest, e, r); },
            (err) => { failed(el, a.fn, err); refuse(el, rest, r); });
          return;
        }
      } else if (name === "if" || name === "else_if" || name === "else") {
        const j = name === "if" ? branch(el, ops, i) : end(ops, i);
        if (rec && ops.slice(i + 1, j).some((o) => o[0] === "push")) { // a skipped push still ends a segment
          (rec.skipped ||= []).push(...rec.filter((o) => o.removed)); // a Before that stops puts these back
          rec.length = 0;
          if (rec.fx) rec.fx.length = 0;
        }
        i = j;
      }
      else if (name === "debounce" || name === "throttle") {
        const rest = ops.slice(i + 1), r = rec;
        return pace(name, el, e, a.ms || 0, () => run(el, rest, e, r));
      } else if (name === "key") {
        if (!e || !(a.keys || []).some((k) => keyMatches(e, k))) return;
      } else if (name === "optimistic") {
        if (rec) {
          if (a.states !== false) rec.opt = true; // uigen.Effects' leaves the chain's state writes as they are
          if (a.fx) {
            const fx = fireVal(el, a.fx);
            if (fx === unread) rec.unread = true;
            else (rec.fx ||= []).push({ at: a.to ? targets(el, a.to)[0] : el, fx, src: a.src });
          }
        }
      } else if (name === "once") {
        if (!e || ran(el, e.type)) return;
      } else if (name === "prevent") {
        if (e) e.preventDefault();
      } else if (name === "stop") {
        if (e) stopAt(el, e);
      } else if (name === "confirm") {
        if (styled(el, a, e)) { // a ConfirmBox: the chain goes on once answered
          const rest = ops.slice(i + 1), r = rec;
          askConfirm(a).then((yes) => {
            if (yes) run(el, rest, e, r);
            else rest.forEach((o) => { if (o[0] === "vk_stopped") o[1].fn(); }); // a Before stopped
          });
          return;
        }
        if (!window.confirm(a.msg)) return false;
      } else if (name === "busy") {
        busyOn(el, a, ops.slice(i + 1).some((o) => (o[0] === "push" || o[0] === "open") && ((o[1] || {}).h || (o[1] || {}).m || (o[1] || {}).t)));
      } else if (name === "vk_stopped") {
        a.fn();
      } else if (name !== "end") {
        if (jsOps[name]) jsOps[name](el, a, e);
        else warn("unknown JS command " + name);
      }
    }
  }

  // keyMatches reports whether a key press is k: a key as KeyboardEvent.key
  // names it, after the modifiers it needs held, joined by + (ctrl+Enter).
  const mods = { ctrl: "ctrlKey", shift: "shiftKey", alt: "altKey", meta: "metaKey" };
  function keyMatches(e, k) {
    const parts = String(k).split("+"), key = parts.pop();
    return (e.key === key || key.length === 1 && String(e.key).toLowerCase() === key.toLowerCase()) &&
      parts.every((m) => mods[m.toLowerCase()] && e[mods[m.toLowerCase()]]);
  }

  // ran reports whether an element's once step has run for an event type,
  // and marks it run.
  const onceRan = new WeakMap();
  function ran(el, type) {
    let s = onceRan.get(el);
    if (!s) onceRan.set(el, (s = new Set()));
    if (s.has(type)) return true;
    s.add(type);
    return false;
  }

  // stopAt stops the event once it has reached el: the element's own
  // listeners run, its ancestors' don't (the runtime's are on the document,
  // capturing, so stopping it here would keep it from the element too).
  function stopAt(el, e) {
    const halt = (ev) => {
      el.removeEventListener(e.type, halt);
      if (ev === e) ev.stopPropagation();
    };
    el.addEventListener(e.type, halt);
  }

  // Calling JavaScript: a method of the component's own script (the
  // component loader's), a function registered with vuka.register, else
  // one at a dotted path on window, called as fn(ctx, ...args) — never
  // eval'd.
  const fns = new Map(), stop = {};
  function call(el, a, e) {
    const path = String(a.fn || "");
    const own = window.vukaComponents && window.vukaComponents.method(el, path);
    let fn = own || fns.get(path), self = window;
    if (!fn && /^[A-Za-z_$][\w$]*(\.[A-Za-z_$][\w$]*)*$/.test(path)) {
      fn = window;
      for (const k of path.split(".")) { self = fn; fn = fn == null ? undefined : fn[k]; }
    }
    if (typeof fn !== "function") {
      warn("no JavaScript function " + path);
      return failed(el, path, "no such function");
    }
    const ctx = { el: a.to ? targets(el, a.to)[0] || null : el, event: e,
      root: el && up(el, "[data-vk-id]") || document, target: (to) => targets(el, to) };
    try {
      return fn.apply(own || fns.has(path) ? undefined : self, [ctx, ...(a.args || []).map((v) => arg(el, v))]);
    } catch (err) {
      return failed(el, path, err);
    }
  }
  function failed(el, fn, err) {
    const error = String(err && err.message || err);
    console.error("vuka:", fn + ": " + error);
    (el && el.isConnected ? el : document).dispatchEvent(new CustomEvent("vk:error", { bubbles: true, detail: { error, fn } }));
    return stop;
  }
  // arg resolves a read — {"$read": a condition} — to what the browser
  // holds now: a value, checked state or attribute, else whether it holds.
  function arg(el, v) {
    if (isFire(v)) { const sc = scopeOf(el); return sc ? cev(sc.m, v.$x, sc.env) : null; }
    if (!v || typeof v !== "object" || Object.keys(v).length !== 1 || !v.$read) return v;
    const c = v.$read;
    if ("error" in c) return loadError == null ? "" : loadError;
    if ("result" in c) return !loadResult ? null : "value" in loadResult ? loadResult.value : loadResult.fields || null;
    if (c.and || c.or || c.not) return holds(el, c);
    const t = targets(el, c.to)[0];
    if ("exists" in c) return !!t === !!c.exists;
    if (!t) return null;
    if ("value_eq" in c || "is" in c) return holds(el, c);
    if ("checked" in c) return !!t.checked;
    if ("attr" in c) return t.getAttribute(c.attr);
    return read(t);
  }
  // refuse ends a chain a call stopped: the next push's predictions (what
  // the chain changed since its last push) are undone and the push fails
  // without being sent.
  function refuse(el, rest, r) {
    const p = rest.find((o) => o[0] === "push" || o[0] === "open");
    if (p) settle(track(el, p[1] || {}, r ? r.splice(0) : [], 0, r && r.busy && r.busy.splice(0)), true);
  }

  // Optimistic updates: a sent push keeps what its chain changed before it
  // (its predictions) until its reply. A reply with an error, no reply in
  // time, or a lost connection undoes them (but not what the server has
  // changed since) and runs on_error; a reply without one runs on_ok.
  let local = 0;
  function track(el, a, recs, sent, marks) {
    const id = sent || "local" + ++local;
    const root = el && up(el, "[data-vk-id]");
    const p = { el, a, recs, marks: marks || [], root: root && root.getAttribute("data-vk-id") };
    preds.set(id, p);
    recs.forEach((r) => { if (r.removed) r.pending = id; });
    if (el) {
      el.removeAttribute("data-vk-failed");
      el.setAttribute("data-vk-pending", "");
    }
    if (sent) p.timer = setTimeout(() => { fail("live: no reply to event " + id, id); settle(id, true); }, a.timeout || 10000);
    return id;
  }
  // sendQueued sends an optimistic push queued while the page wasn't
  // joined, its record moving from its local id to the message's ref.
  function sendQueued(local, msg, el, form) {
    const p = preds.get(local);
    if (!p) return; // settled while it waited: a navigation
    flush();
    const id = send(msg, el, form);
    if (!id) return settle(local, true, null, "not connected");
    preds.delete(local);
    p.queued = false;
    preds.set(id, p);
    p.recs.forEach((r) => { if (r.pending === local) r.pending = id; });
    p.timer = setTimeout(() => { fail("live: no reply to event " + id, id); settle(id, true); }, p.a.timeout || 10000);
    claim(id, el, p.a);
  }
  // settle ends a push: error says it failed (msg its message, what
  // ui.LoadError reads in its on_error), else result is what its handler
  // returned, put into the push's targets. A target a later push claimed
  // is that push's: when every target is, neither the result nor the
  // hooks run.
  function settle(id, error, result, msg) {
    if (error) unpredict(id);
    const p = preds.get(id);
    if (!p) return;
    preds.delete(id);
    clearTimeout(p.timer);
    fxSettle(p, error);
    const el = p.el;
    if (el && ![...preds.values()].some((q) => q.el === el)) el.removeAttribute("data-vk-pending");
    if (error && !p.a.keep) for (let i = p.recs.length; i--;) undo(p.recs[i]);
    settledRemovals(p.recs, error);
    if (error && el) el.setAttribute("data-vk-failed", "");
    p.marks.forEach(unbusy); // usable again before its hooks run
    const into = p.into || [];
    const mine = into.filter((t) => t.vkPush === p.seq);
    mine.forEach((t) => { if (t.vkPush === p.seq) delete t.vkPush; t.removeAttribute("aria-busy"); });
    const at = el && el.isConnected ? el : p.root && byID(p.root) || base();
    const was = loadError;
    loadError = error ? String(msg || "the push failed") : null;
    const wasResult = loadResult;
    loadResult = error ? null : result || null;
    try {
      if (p.opening) opened(p.opening);
      if (into.length && !mine.length) return; // a later push into them wins: its result and hooks
      outcome(p, at, error, result, msg, mine);
    } finally {
      try { if (p.a.after) run(at, p.a.after, null, []); } finally { loadError = was; loadResult = wasResult; }
    }
  }
  // outcome applies a settled push's result and runs its on_ok or on_error.
  function outcome(p, at, error, result, msg, mine) {
    const el = p.el;
    if (!error && result && typeof result === "object") {
      try { applyResult(at, result, mine.filter((t) => t.isConnected), p.a.mode); } catch (err) { fail("vuka: a push's result: " + err.message); }
      if (Array.isArray(result.run)) run(at, result.run, null, []); // the components its method opened (ui.Call)
      if (result.close) closeFrom(at); // the one it came from (ui.Close)
    }
    const hooks = error ? p.a.on_error : p.a.on_ok;
    if (error && !hooks && msg) {
      console.error("vuka: push: " + msg);
      (el && el.isConnected ? el : document).dispatchEvent(new CustomEvent("vk:error", { bubbles: true, detail: { error: String(msg), fn: "push" } }));
    }
    if (hooks) run(at, hooks, null, []);
  }
  let loadError = null; // the failed push's message, while its on_error runs (ui.LoadError)
  let loadResult = null; // the settled push's result, while its on_ok runs (ui.Result)

  // claim makes a push the one whose result its targets take — a later
  // push into a target wins over an earlier one still on its way — and
  // marks them busy until it settles.
  let pushSeq = 0;
  function claim(id, el, a) {
    const p = preds.get(id);
    if (!p || !a.result) return; // an event's push: no result, nothing to claim
    p.seq = ++pushSeq;
    p.into = a.into ? targets(el, a.into) : el ? [el] : [];
    for (const t of p.into) {
      t.vkPush = p.seq;
      if (a.into) t.setAttribute("aria-busy", "true");
    }
  }

  // applyResult puts a push's result into its targets: options into a
  // select, markup into an element (morphed, keeping focus and typing, or
  // added with mode append/prepend), a value into a field or text into
  // any other element, a struct's fields into the controls of their
  // names, commands run. These changes are the browser's, as a script's
  // are: on a live page they stay until the server renders the place
  // differently.
  function applyResult(el, res, ts, mode) {
    if (Array.isArray(res.js)) return run(el, res.js, null, []);
    if (res.report && typeof res.report === "object") return rowReport(el, res.report);
    for (const t of ts) {
      if (Array.isArray(res.options)) {
        if (t.tagName === "SELECT") setOptions(t, res.options, true);
        else warn("a push's options target no select");
      } else if (typeof res.html === "string") intoHTML(t, res.html, mode);
      else if ("value" in res) intoValue(t, res.value);
      else if (res.fields && typeof res.fields === "object") fill(t, res.fields);
    }
  }
  function intoHTML(t, html, mode) {
    adoptForeign();
    listenIn(html);
    if (mode === "append" || mode === "prepend") {
      const was = t.innerHTML;
      t.insertAdjacentHTML(mode === "append" ? "beforeend" : "afterbegin", html);
      if (!ownedKids.has(t) && placed.has(t)) ownedKids.set(t, was);
    } else {
      const was = t.innerHTML, next = t.cloneNode(false);
      next.innerHTML = html;
      children(t, next);
      if (!ownedKids.has(t) && placed.has(t)) ownedKids.set(t, was);
    }
    if (watch) watch.takeRecords(); // the server's children were noted: these changes are the push's
    bindIn(t, html);
  }
  function intoValue(t, v) {
    if (isField(t)) return setField(t, timeValue(t, v));
    touch(t, TEXT, () => { t.textContent = v == null ? "" : String(v); });
  }
  // timeValue fits a time result ("2006-01-02" or "2006-01-02T15:04") to
  // a date, time or datetime-local input.
  function timeValue(t, v) {
    if (typeof v !== "string" || !/^\d{4}-\d\d-\d\d(T\d\d:\d\d)?$/.test(v)) return v;
    if (t.type === "date") return v.slice(0, 10);
    if (t.type === "time") return v.length > 10 ? v.slice(11) : "";
    if (t.type === "datetime-local" && v.length === 10) return v + "T00:00";
    return v;
  }
  // fill puts each of fields into the controls of its name inside t: a
  // list into a multiple select or a group of checkboxes, a bool into a
  // checkbox, a radio group checks the one of its value. A field with no
  // control is left out.
  function fill(t, fields) {
    const all = t.tagName === "FORM" ? Array.from(t.elements) : Array.from(t.querySelectorAll("[name]"));
    for (const [name, v] of Object.entries(fields)) {
      let ctl = all.filter((c) => c.name === name && isField(c));
      if (ctl.some((c) => c.type !== "hidden")) ctl = ctl.filter((c) => c.type !== "hidden"); // a checkbox's fallback
      if (!ctl.length) continue;
      if (ctl.length > 1 && ctl.every(checkable)) {
        const vs = (Array.isArray(v) ? v : [v]).map(String);
        for (const c of ctl) {
          const on = vs.includes(c.value) || ctl.length === 1 && v === true;
          if (c.checked !== on) { c.checked = on; c.dispatchEvent(new Event("input", { bubbles: true })); c.dispatchEvent(new Event("change", { bubbles: true })); }
        }
        continue;
      }
      for (const c of ctl) setField(c, Array.isArray(v) && !(c.tagName === "SELECT" && c.multiple) ? v.join(", ") : timeValue(c, v));
    }
  }
  // setField sets a field's value — a checkbox or radio checked when v is
  // true or its value, a multiple select's options from a list — and
  // fires input and change on it.
  function setField(t, v) {
    const r = rec && { el: t, field: true, before: fieldValue(t), server: serverValue(t) };
    if (r) rec.push(r);
    if (t.type === "checkbox" || t.type === "radio") t.checked = v === true || v === "true" || v != null && v !== false && v !== "" && String(v) === t.value;
    else if (t.tagName === "SELECT" && t.multiple) for (const o of t.options) o.selected = (Array.isArray(v) ? v.map(String) : [String(v == null ? "" : v)]).includes(o.value);
    else t.value = v == null ? "" : String(v);
    if (r) r.after = fieldValue(t);
    t.dispatchEvent(new Event("input", { bubbles: true }));
    t.dispatchEvent(new Event("change", { bubbles: true }));
  }
  // Region reloads (reload with sel, "#id"): the element with the id renders
  // again, the rest of the page as it is. On a live page the instance the
  // element is in gets a vkreload event: the session renders it and the
  // instances it renders again, mounted as they are, and the reply is the
  // patch of what changed. On a page that isn't live a GET of the page's
  // URL renders it once, and the element alone takes the reply's markup of
  // it. No element with the id is an error in development, else nothing.
  function reloadRegion(sel) {
    const id = sel.replace(/^#/, ""), t = document.getElementById(id);
    const missing = (where) => { if (dev) fail('live: Reload("' + sel + '"): no element has the id' + where); };
    if (!t) return missing("");
    if (live) {
      if (!joined) return void waiting.push(() => reloadRegion(sel));
      const root = up(t, "[data-vk-id]");
      if (!root) return;
      flush();
      send({ type: "event", target: root.getAttribute("data-vk-id") + ":vkreload", event: "vkreload" }, null, null);
      return;
    }
    const u = httpURL(location.href);
    if (!u || typeof fetch !== "function") return;
    u.hash = "";
    fetch(u.href, { credentials: "same-origin", cache: "no-cache" }).then(reply).then((r) => {
      if (!r.res.ok || !/^text\/html/i.test(r.res.headers.get("Content-Type") || "")) return fail('live: Reload("' + sel + '"): the page answered ' + r.res.status);
      const from = new DOMParser().parseFromString(r.html, "text/html").getElementById(id), now = document.getElementById(id);
      if (!from || !now) return missing(from ? "" : " in the page's new render");
      const html = from.outerHTML, next = fragment(html).firstElementChild;
      quiet(() => {
        listenIn(html);
        morph(now, next);
        bindIn(now.isConnected ? now : document.getElementById(id), html);
      });
      emit("vk:patched", { ids: [], region: sel });
    }, (err) => fail('live: Reload("' + sel + '"): ' + (err && err.message || "the fetch failed")));
  }

  // Removals (remove): an element taken off the page, with where it was and
  // how a render shows it again (its key, else its id, else its markup).
  // Taken by a push (track), it is that push's prediction (pending): put
  // back if the push fails, unless keep, dropped once it succeeds — before
  // the reply's render, which is then the page's. Until then, and for a
  // plain removal for as long as the server renders it, a render that
  // brings it back has it taken off again (keepRemoved).
  const removed = [];
  function removeEl(t) {
    const parent = t.parentNode;
    if (!parent || t === document.body || t === document.documentElement || t === document.head) return;
    const r = { removed: true, el: t, parent, next: t.nextElementSibling, prev: t.previousElementSibling, key: t.getAttribute("data-vk-key"), id: t.id || null, html: t.outerHTML, pending: null };
    quiet(() => t.remove());
    removed.push(r);
    if (rec) rec.push(r);
  }
  const unremove = (r) => { const i = removed.indexOf(r); if (i >= 0) removed.splice(i, 1); };
  function shownAgain(r) {
    for (const k of r.parent.children) {
      if (k === r.el || k.tagName !== r.el.tagName) continue;
      if (r.key != null ? k.getAttribute("data-vk-key") === r.key : r.id ? k.id === r.id : k.outerHTML === r.html) return k;
    }
    return null;
  }
  function putBack(r) {
    unremove(r);
    if (r.el.isConnected || !r.parent.isConnected || shownAgain(r)) return;
    const at = r.next && r.next.parentNode === r.parent ? r.next : r.prev && r.prev.parentNode === r.parent ? r.prev.nextElementSibling : null;
    r.parent.insertBefore(r.el, at);
  }
  function settledRemovals(recs, error) {
    for (const r of recs) if (r.removed && r.pending) {
      r.pending = null;
      if (!error) unremove(r);
    }
  }
  function confirmRemoved(id) {
    const p = preds.get(id);
    if (p) for (const r of p.recs) if (r.removed && r.pending === id) { r.pending = null; unremove(r); }
  }
  function keepRemoved(roots) {
    for (const r of removed.slice()) {
      if (!r.parent.isConnected) { if (!r.pending) unremove(r); continue; }
      if (!roots.some((x) => x && (x === r.parent || x.contains(r.parent)))) continue;
      const k = shownAgain(r);
      if (!k) { if (!r.pending) unremove(r); continue; }
      r.next = k.nextElementSibling;
      r.prev = k.previousElementSibling;
      r.el = k;
      r.html = k.outerHTML;
      quiet(() => k.remove());
    }
  }

  // undo puts back what a prediction changed where the server's value is
  // still the one recorded and the element still shows what it set.
  const fieldValue = (el) => checkable(el) ? el.checked : el.value;
  function undo(r) { return quiet(() => undoIn(r)); }
  function undoIn(r) {
    if (r.state) return undoState(r);
    if (r.removed) return putBack(r);
    const el = r.el, t = running.get(el);
    if (t) t.finish();
    if (r.field) {
      if (serverValue(el) !== r.server || fieldValue(el) !== r.after) return;
      if (checkable(el)) el.checked = r.before;
      else el.value = r.before;
      return;
    }
    const name = r.cls ? "class" : r.name, m = touched.get(el), k = m && m.get(name);
    if (!k || k.server !== r.server || (r.cls ? el.classList.contains(r.cls) : val(el, name)) !== r.after) return;
    if (r.cls) el.classList[r.before ? "add" : "remove"](r.cls);
    else if (name === TEXT) el.textContent = r.before;
    else if (r.before === null) el.removeAttribute(name);
    else el.setAttribute(name, r.before);
    k.value = val(el, name);
    if (k.value === k.server) m.delete(name);
    if (!m.size) touched.delete(el);
  }

  // unpredict puts back the states a failed push predicted (an optimistic
  // chain's writes), last first, before its error shows.
  function unpredict(id) {
    const p = id && preds.get(id);
    if (!p || p.a.keep || !p.recs.some((r) => r.state)) return;
    for (let i = p.recs.length; i--;) if (p.recs[i].state) undoState(p.recs[i]);
    p.recs = p.recs.filter((r) => !r.state);
    serverWrite = true;
    try { if (dirty.size) flushStates(); } finally { serverWrite = false; }
  }

  // undoState puts back a state an optimistic push predicted, when it still
  // holds what the chain wrote. When a later push has written it since, that
  // push's prediction starts from this one's value instead: a failure of it
  // then puts back what was there before either.
  function undoState(r) {
    if (!equal(store.get(r.state), r.after)) {
      for (const q of preds.values()) for (const o of q.recs) if (o.state === r.state && o !== r && equal(o.before, r.after)) o.before = r.before;
      return;
    }
    store.set(r.state, r.before);
    dirty.add(r.state);
  }

  // branch returns the index after which the branch of the if at i that
  // holds starts, or its end when none does; end, from an else_if or else
  // reached while running a branch, the end of its block.
  function branch(el, ops, i) {
    for (let j = i, depth = 0; j < ops.length; j++) {
      const n = ops[j][0];
      if (j > i && n === "if") depth++;
      else if (n === "end" && depth-- === 0) return j;
      else if (depth === 0 && (n === "else" || (n === "if" || n === "else_if") && holds(el, (ops[j][1] || {}).cond || {}))) return j;
    }
    return ops.length;
  }
  function end(ops, i) {
    for (let j = i + 1, depth = 0; j < ops.length; j++) {
      if (ops[j][0] === "if") depth++;
      else if (ops[j][0] === "end" && depth-- === 0) return j;
    }
    return ops.length;
  }

  // targets finds what a command acts on: el, or elements by ref (within
  // el's instance, not the instances inside it), by attribute (the same, or
  // the page's), selector, closest ancestor, or selector inside el. A ref,
  // sel or attribute of several parts finds what any part does, in page
  // order, each once.
  function targets(el, to) {
    if (!to) return el ? [el] : [];
    try {
      if (to.ref !== undefined) {
        const names = [].concat(to.ref).map(String);
        return scoped(el, "[data-vk-ref]", false).filter((x) => names.includes(x.getAttribute("data-vk-ref")));
      }
      if (to.attr) return scoped(el, attrSel(to.attr), !!to.attr.page);
      if (to.sel) return Array.from(document.querySelectorAll([].concat(to.sel).join(", ")));
      if (to.closest) { const c = el && up(el, to.closest); return c ? [c] : []; }
      if (to.inner) return el ? Array.from(el.querySelectorAll(to.inner)) : [];
    } catch (err) { warn(err.message); }
    return [];
  }
  // scoped is the elements matching sel in el's instance (or, with page or
  // on a static page, the document), the instance's root among them.
  function scoped(el, sel, page) {
    const scope = !page && el && up(el, "[data-vk-id]");
    if (!scope) return Array.from(document.querySelectorAll(sel));
    const all = [];
    for (const r of rootsOf(scope)) {
      if (r !== scope && r.matches(sel)) all.push(r);
      all.push(...r.querySelectorAll(sel));
    }
    if (scope.matches(sel)) all.unshift(scope);
    return all.filter((x) => x === scope || up(parentOf(x), "[data-vk-id]") === scope);
  }
  // attrSel is an attr target's selector, every name and value escaped: a
  // value is data, never selector syntax.
  const esc = (s) => window.CSS && CSS.escape ? CSS.escape(String(s)) : cssEscape(String(s));
  const matchOps = { prefix: "^=", suffix: "$=", contains: "*=", word: "~=" };
  function attrSel(a) {
    const name = esc(a.name), is = a.is || [];
    if (!is.length) return "[" + name + "]";
    return is.map((v) => {
      const [k, s] = v && typeof v === "object" ? Object.entries(v)[0] || [] : ["", v];
      if (k && (!matchOps[k] || !s)) return null; // an unknown or empty matcher matches nothing
      return "[" + name + (k ? matchOps[k] : "=") + '"' + esc(s) + '"]';
    }).filter(Boolean).join(", ") || ":not(*)";
  }
  // cssEscape is CSS.escape where a browser lacks it (CSSOM's algorithm).
  function cssEscape(s) {
    let out = "";
    for (let i = 0; i < s.length; i++) {
      const c = s.charCodeAt(i);
      if (c === 0) out += "\uFFFD";
      else if (c <= 0x1f || c === 0x7f || (c >= 0x30 && c <= 0x39 && (i === 0 || i === 1 && s[0] === "-"))) out += "\\" + c.toString(16) + " ";
      else if (i === 0 && s === "-") out += "\\-";
      else if (c >= 0x80 || c === 0x2d || c === 0x5f || c >= 0x30 && c <= 0x39 || c >= 0x41 && c <= 0x5a || c >= 0x61 && c <= 0x7a) out += s[i];
      else out += "\\" + s[i];
    }
    return out;
  }

  // holds tests a condition: and, or and not by their parts; a read by
  // every element its target names, or with some by at least one. A read
  // of no element fails, except exists.
  const read = (t) => isField(t) ? t.value : t.getAttribute("value") || "";
  function holds(el, c) {
    if (c.and) return c.and.every((k) => holds(el, k || {}));
    if (c.or) return c.or.some((k) => holds(el, k || {}));
    if (c.not) return !holds(el, c.not);
    const ts = targets(el, c.to);
    if ("exists" in c) return !!ts.length === !!c.exists;
    if (!ts.length) return false;
    return c.some ? ts.some((t) => passes(t, c)) : ts.every((t) => passes(t, c));
  }
  function passes(t, c) {
    if ("checked" in c) return t.tagName === "INPUT" && !!t.checked === !!c.checked;
    if ("value_eq" in c) return read(t) === String(c.value_eq);
    if ("value" in c) return !!read(t) === !!c.value;
    if ("is" in c) return t.matches(c.is);
    if ("attr" in c) return t.hasAttribute(c.attr);
    return true;
  }

  // Busy: an element marked busy (aria-busy) while what its event started
  // is under way; its fields readonly (still submitted), its buttons and
  // links aria-disabled and out of the tab order, and clicks and submits on
  // it ignored. Each change is recorded as a command's is, and put back
  // when it is undone: by the reply to a push of the chain (before its
  // hooks), its timeout, or the page coming back from the back/forward
  // cache.
  const marked = new Map(); // el → its mark: {recs, timer}
  const pressable = "button, a[href], input[type=submit], input[type=button], input[type=reset], input[type=image]";
  function busyOn(el, a, later) {
    const r = rec;
    for (const t of targets(el, a.to)) {
      if (marked.has(t)) continue;
      const m = { recs: [], fresh: true }; // fresh: the submit a click marking it goes on to is let through
      marked.set(t, m);
      setTimeout(() => { m.fresh = false; }, 0);
      rec = m.recs; // its changes are its own, no push's predictions
      try {
        const set = (x, name, v) => { if (x.getAttribute(name) !== v && !(name === "readonly" && x.hasAttribute(name))) touch(x, name, () => x.setAttribute(name, v)); };
        touch(t, "aria-busy", () => t.setAttribute("aria-busy", "true")); // recorded even when set: a reply's wait may have set it
        for (const x of [t, ...t.querySelectorAll("input, textarea, select, button, a[href]")]) {
          if (x.matches(pressable)) { set(x, "aria-disabled", "true"); set(x, "tabindex", "-1"); }
          else if (isField(x)) set(x, "readonly", "");
        }
      } finally { rec = r; }
      if (a.timeout > 0) m.timer = setTimeout(() => unbusy(m), a.timeout);
      if (!r) continue;
      const p = !later && r.sent && preds.get(r.sent);
      if (p) p.marks.push(m); // a push before it, still waiting
      else (r.busy ||= []).push(m); // the next push's
    }
  }
  function unbusy(m) {
    for (const [t, x] of marked) if (x === m) marked.delete(t);
    clearTimeout(m.timer);
    for (let i = m.recs.length; i--;) undo(m.recs[i]);
  }
  const unbusyAll = () => [...new Set(marked.values())].forEach(unbusy);
  const busyAt = (t, submit) => {
    for (; t; t = t.parentElement) if (marked.has(t) && !(submit && marked.get(t).fresh)) return true;
    return false;
  };
  for (const type of ["click", "submit"]) {
    document.addEventListener(type, (e) => {
      const t = e.target instanceof Element ? e.target : e.target && e.target.parentElement;
      if (!busyAt(t, type === "submit")) return;
      e.preventDefault();
      e.stopImmediatePropagation ? e.stopImmediatePropagation() : e.stopPropagation();
    }, true);
  }
  window.addEventListener("pageshow", (e) => { if (e.persisted) unbusyAll(); });

  // Reconciliation: per element, each attribute (or its text, TEXT) a
  // command changed, with the server's value then and the command's. A
  // morph that renders it as before puts the command's value back; one that
  // renders it differently wins, and it is the server's again. A running
  // chain also notes the value before each change (rec), for a push to undo.
  const touched = new WeakMap(), TEXT = "#text";
  const val = (el, name) => name === TEXT ? el.textContent : el.getAttribute(name);
  // A prediction's record: the value before, after, and the server's then.
  function touch(el, name, change, cls) {
    let m = touched.get(el);
    if (!m) touched.set(el, (m = new Map()));
    if (!m.has(name)) m.set(name, { server: val(el, name) });
    const server = m.get(name).server, has = (c) => el.classList.contains(c);
    const recs = !rec ? [] : cls ? cls.map((c) => ({ el, cls: c, before: has(c), server }))
      : [rec.find((r) => r.el === el && r.name === name) || { el, name, before: val(el, name), server }];
    recs.forEach((r) => { if (!rec.includes(r)) rec.push(r); });
    quiet(change);
    m.get(name).value = val(el, name);
    recs.forEach((r) => { r.after = r.cls ? has(r.cls) : val(el, name); });
  }
  function keptText(el, next) {
    const m = touched.get(el), r = m && m.get(TEXT);
    if (!r) return false;
    if (whole(next).textContent === r.server) {
      if (el.textContent !== r.value) el.textContent = r.value;
      return true;
    }
    m.delete(TEXT);
    if (!m.size) touched.delete(el);
    return false;
  }
  function keep(el, next) {
    const m = touched.get(el);
    if (m) {
      m.forEach((r, name) => {
        if (name === TEXT) return;
        if (next.getAttribute(name) !== r.server) return m.delete(name);
        if (r.value === null) el.removeAttribute(name);
        else if (el.getAttribute(name) !== r.value) el.setAttribute(name, r.value);
      });
      if (!m.size) touched.delete(el);
    }
    const t = running.get(el); // a transition's classes outlive a morph
    if (t) t.cls.forEach((c) => el.classList.add(c));
  }

  const words = (v) => Array.isArray(v) ? v.flatMap(words) : String(v || "").split(/\s+/).filter(Boolean);
  const classes = (op) => (el, a) => targets(el, a.to).forEach((t) => touch(t, "class", () => words(a.names).forEach((c) => t.classList[op](c)), words(a.names)));

  // Display: show and hide edit the style attribute's display (what a
  // morph re-renders and a command must keep); show also removes hidden.
  const displayRe = /(^|;)\s*display\s*:[^;]*;?/i;
  const display = (el) => (/(?:^|;)\s*display\s*:\s*([^;]*)/i.exec(el.getAttribute("style") || "") || [])[1] || "";
  function setDisplay(el, v) {
    touch(el, "style", () => {
      const rest = (el.getAttribute("style") || "").replace(displayRe, "$1").replace(/^\s*;|;\s*$/g, "").trim();
      const style = v ? (rest ? rest + "; " : "") + "display: " + v : rest;
      if (style) el.setAttribute("style", style);
      else el.removeAttribute("style");
    });
  }
  const shown = (el) => !el.hasAttribute("hidden") && display(el).trim() !== "none" &&
    (typeof getComputedStyle !== "function" || getComputedStyle(el).display !== "none");
  function show(el, a) {
    if (el.hasAttribute("hidden")) touch(el, "hidden", () => el.removeAttribute("hidden"));
    setDisplay(el, a.display || "");
    if (!a.display && typeof getComputedStyle === "function" && getComputedStyle(el).display === "none") setDisplay(el, "block");
  }
  const hide = (el) => setDisplay(el, "none");
  const visibly = (el, a, on) => {
    if (!a.transition) return on ? show(el, a) : hide(el);
    const r = !on && rec && { el, name: "style", before: val(el, "style") }; // hidden at the end
    if (r) rec.push(r);
    animate(el, a.transition, a.time, on ? () => show(el, a) : null, on ? null : () => {
      hide(el);
      if (r) Object.assign(r, { after: val(el, "style"), server: touched.get(el).get("style").server });
    });
  };

  // Transitions: during and from go on, a frame later from gives way to to,
  // and after time all three come off. Their classes are the browser's
  // alone; a new transition on an element finishes the one running there.
  const running = new WeakMap();
  const frame = (fn) => typeof requestAnimationFrame === "function"
    ? requestAnimationFrame(() => requestAnimationFrame(fn)) : setTimeout(fn, 16);
  function animate(el, tr, time, before, after) {
    const prev = running.get(el);
    if (prev) prev.finish();
    const [during, from, to] = [0, 1, 2].map((i) => words((tr || [])[i]));
    let done = false, timer = 0;
    const r = { cls: new Set([...during, ...from]), finish() {
      if (done) return;
      done = true;
      clearTimeout(timer);
      running.delete(el);
      [...during, ...from, ...to].forEach((c) => el.classList.remove(c));
      if (after) after();
    } };
    running.set(el, r);
    r.cls.forEach((c) => el.classList.add(c));
    if (before) before();
    frame(() => {
      if (done) return;
      from.forEach((c) => { el.classList.remove(c); r.cls.delete(c); });
      to.forEach((c) => { el.classList.add(c); r.cls.add(c); });
      timer = setTimeout(r.finish, time == null ? 200 : time);
    });
  }

  // Client state (ui.State): values the browser keeps, by key, each set
  // up from the initial value its references carry ("i"). The page's parts
  // bound to them — an attribute (data-vk-b-<name>), a <vk-t>'s text
  // (data-vk-b), a <vk-show>'s children (data-vk-show) — hold expressions of
  // states, evaluated again when a state they read changes (a struct
  // state's field changes only what reads it). A chain's writes are batched:
  // each binding they reach updates once, before the chain's next other
  // step and at its end. A morph renders the initial values back; the
  // bindings then put the browser's back.
  // A ui.Derived is a state the browser computes ("x", its expression) and
  // keeps by key: computed again when a state it reads changes, in a chain
  // when one Derived reads another, its readers following only when its
  // value changed.
  const store = new Map(), subs = new Map(), dirty = new Set(), bound = new WeakMap();
  const derivs = new Map(), dsubs = new Map(); // derived key → {x, deps}; a state's key → the derived keys reading it
  // One state: a synced state ("sy" on its references) is one the server's
  // Go code reads. The browser numbers its own writes of one (wn) and sends
  // the dirty ones with every event (msg.states), applied before the
  // handler; a reference whose version ("ver") advanced past the base held
  // here is adopted — a server's own write ("sw") whatever was written
  // since, an echo ("bn") once it covers the local writes, which also
  // settles the dirty mark.
  const synced = new Set(), wn = new Map(), sbase = new Map(), sdirty = new Set();
  function sadopt(r) {
    if (r.ver === undefined || r.x !== undefined || derivs.has(r.s)) return r;
    const base = sbase.get(r.s) || 0;
    if (r.ver <= base) return r;
    sbase.set(r.s, r.ver);
    const mine = wn.get(r.s) || 0;
    if (!r.sw && (r.bn || 0) < mine) return r; // an older echo: newer local writes are on their way
    sdirty.delete(r.s);
    const was = serverWrite;
    serverWrite = true;
    try { swrite({ s: r.s }, r.i === undefined ? null : r.i); } finally { serverWrite = was; }
    return r;
  }
  // syncCarry is the dirty synced states, for an event or an HTTP push to
  // carry; adoptPushStates adopts a push reply's states, each under the one
  // state held at its site when the reply names a site rather than a key.
  function syncCarry() {
    if (!sdirty.size) return null;
    const out = {};
    for (const k of sdirty) if (store.has(k)) out[k] = { v: store.get(k), n: wn.get(k) || 0 };
    return Object.keys(out).length ? out : null;
  }
  const siteOfKey = (k) => { const p = String(k).split(":"); return p.length === 2 && p[0] !== "g" ? p[0] : p.length === 3 ? p[1] : ""; };
  function adoptPushStates(states) {
    for (const k in states) {
      const e = states[k] || {};
      let key = store.has(k) ? k : null;
      if (!key) {
        const hits = [...store.keys()].filter((x) => siteOfKey(x) === k);
        if (hits.length !== 1) continue; // none, or several states share the site
        key = hits[0];
      }
      sadopt({ s: key, i: e.v === undefined ? null : e.v, ver: e.ver, sw: e.sw, bn: e.bn });
    }
    if (dirty.size) flushStates();
  }
  const sinit = (r) => {
    if (r.sy) synced.add(r.s);
    if (store.has(r.s)) return sadopt(r);
    if (r.ver !== undefined) sbase.set(r.s, r.ver);
    if (r.n) names.set(r.s, r.n);
    if (r.k || r.sh) metas.set(r.s, { k: r.k, sh: r.sh });
    if (r.sh) channel();
    if (r.x === undefined) store.set(r.s, r.k ? readKept(r.k, r.i === undefined ? null : r.i) : r.i === undefined ? null : r.i);
    else {
      const d = { x: r.x, deps: deps(r.x) };
      derivs.set(r.s, d);
      d.deps.forEach((p) => { if (!dsubs.has(p[0])) dsubs.set(p[0], new Set()); dsubs.get(p[0]).add(r.s); });
      store.set(r.s, ev(r.x));
    }
    return r;
  };
  const at = (v, p) => { for (const k of p || []) v = v == null ? undefined : v[k]; return v; };
  const sread = (r) => at(store.get(sinit(r).s), r.p);
  const equal = (a, b) => a === b || a !== null && b !== null && typeof a === "object" && typeof b === "object" && JSON.stringify(a) === JSON.stringify(b);
  function swrite(r, v) {
    if (!r.s || r.x !== undefined || equal(sread(r), v)) return;
    const pred = rec && rec.opt && !serverWrite ? { state: r.s, before: store.get(r.s) } : null;
    const p = r.p || [], put = (o, i) => i === p.length ? v : { ...(o && typeof o === "object" ? o : {}), [p[i]]: put(o && o[p[i]], i + 1) };
    store.set(r.s, put(store.get(r.s), 0));
    dirty.add([r.s, ...p].join("\0"));
    if (synced.has(r.s) && !serverWrite) { wn.set(r.s, (wn.get(r.s) || 0) + 1); sdirty.add(r.s); }
    if (pred) { pred.after = store.get(r.s); rec.push(pred); }
    if (r.w && !notifies.has(r.s)) notifies.set(r.s, r.w);
    if (!serverWrite) written.add(r.s);
    const m = metas.get(r.s);
    if (m) {
      if (m.k) saveKept(m.k, store.get(r.s));
      if (m.sh && !remoteWrite && channel()) channel().postMessage({ sh: m.sh, v: store.get(r.s) });
    }
  }
  // @ui.Keep: a state stored in localStorage under its key ("vuka:" and the
  // key), the stored value read when the state is set up and every write
  // stored; a browser refusing storage leaves it an ordinary state.
  // @ui.Shared: a state's writes posted on a BroadcastChannel, and applied
  // in the page's other tabs as their own writes (their watches and
  // notifications run), never posted again from there.
  const metas = new Map(); // state key → {k, sh}
  let remoteWrite = false, bc;
  function readKept(k, fallback) {
    try {
      const v = localStorage.getItem("vuka:" + k);
      return v === null ? fallback : JSON.parse(v);
    } catch (_) { return fallback; }
  }
  function saveKept(k, v) { try { localStorage.setItem("vuka:" + k, JSON.stringify(v)); } catch (_) {} }
  function channel() {
    if (bc === undefined) {
      bc = null;
      try {
        if (typeof BroadcastChannel === "function") {
          bc = new BroadcastChannel("vuka-states");
          bc.onmessage = (e) => {
            const d = e.data || {};
            remoteWrite = true;
            try { for (const [k, m] of metas) if (m.sh === d.sh) swrite({ s: k }, d.v); } finally { remoteWrite = false; }
            if (dirty.size) flushStates();
          };
        }
      } catch (_) {}
    }
    return bc;
  }
  // Watches: a script's state(name).watch(fn) and an island's, run with
  // the new value and the one before once a batch of writes is applied to
  // the page, never while it renders or a patch is. A state marked
  // @ui.Notify (w, its push) calls its handler with each value the browser
  // writes (not one the server sent). Writes a watch makes are applied
  // and watched in the next round; past 10 rounds the watches are cut, with
  // a warning naming the states they kept writing.
  const notifies = new Map(), written = new Set(), names = new Map(), watchQueue = [];
  let serverWrite = false, draining = false, writer = "a script";
  const observers = new Set(); // the dev toolbar's: each write's state, value and what wrote it
  const nameOf = (k) => names.get(k) || k;
  function drainWatches() {
    if (draining) return;
    draining = true;
    try {
      const keys = new Set();
      for (let round = 0; watchQueue.length; round++) {
        const batch = watchQueue.splice(0);
        if (round >= 10) {
          warn("watches keep writing " + [...keys].map(nameOf).join(", ") + ": cut a loop");
          break;
        }
        if (round >= 5) batch.forEach((w) => keys.add(w.key));
        for (const w of batch) {
          try { w.run(); } catch (err) { console.error("vuka: a watch of " + nameOf(w.key) + ":", err); }
          if (dirty.size) flushStates();
        }
      }
    } finally { draining = false; watchQueue.length = 0; }
  }
  function notify(key) {
    const ops = notifies.get(key), root = byID(String(key).split(":")[0]);
    if (!ops || !root || !live) return;
    const v = store.get(key), type = "vk-notify " + key;
    run(root, ops.map(([n, a]) => n === "push" ? [n, { ...a, event: "change", args: [v] }] : [n, a]), { type, preventDefault() {} }, []);
  }
  // Paths reach each other when one starts the other: a struct's write
  // reaches its fields' readers, a field's write the struct's.
  const reach = (a, b) => a.every((k, i) => i >= b.length || k === b[i]);
  function flushStates() {
    const ds = [...dirty].map((d) => d.split("\0")), todo = new Set();
    dirty.clear();
    for (let next = ds, round = 0; next.length; round++) {
      if (round > 100) { warn("derived states read each other"); break; }
      const keys = new Set(), changed = [];
      for (const d of next) (dsubs.get(d[0]) || []).forEach((k) => { if (derivs.get(k).deps.some((p) => p[0] === d[0] && reach(p, d))) keys.add(k); });
      for (const k of keys) {
        const v = ev(derivs.get(k).x);
        if (!equal(v, store.get(k))) { store.set(k, v); changed.push([k]); }
      }
      ds.push(...changed);
      next = changed;
    }
    for (const d of ds) (subs.get(d[0]) || []).forEach((b) => { if (b.deps.some((p) => p[0] === d[0] && reach(p, d))) todo.add(b); });
    if (observers.size) {
      const by = serverWrite ? "the server" : remoteWrite ? "another tab" : writer;
      for (const k of new Set(ds.map((d) => d[0]))) observers.forEach((fn) => { try { fn({ key: k, name: nameOf(k), value: store.get(k), by }); } catch (_) {} });
    }
    const watched = [];
    todo.forEach((b) => !b.el.isConnected ? unsub(b) : b.kind === "fn" ? watched.push(b) : put(b));
    for (const b of watched) {
      const was = b.last, now = ev(b.x);
      if (equal(now, was)) continue;
      b.last = now;
      watchQueue.push({ key: b.key, run: () => b.fn(now, was) });
    }
    for (const k of written) if (notifies.has(k)) watchQueue.push({ key: k, run: () => notify(k) });
    written.clear();
    drainWatches();
  }
  function ev(x) {
    if (x === null || typeof x !== "object") return x;
    if (!Array.isArray(x)) return "s" in x ? sread(x) : x.v;
    const [op, a, b] = x;
    switch (op) {
      case "!": return !ev(a);
      case "neg": return -ev(a);
      case "&&": return ev(a) && ev(b);
      case "||": return ev(a) || ev(b);
      case "==": return equal(ev(a), ev(b));
      case "!=": return !equal(ev(a), ev(b));
      case "<": return ev(a) < ev(b);
      case "<=": return ev(a) <= ev(b);
      case ">": return ev(a) > ev(b);
      case ">=": return ev(a) >= ev(b);
      case "+": return ev(a) + ev(b);
      case "-": return ev(a) - ev(b);
      case "*": return ev(a) * ev(b);
      case "len": return size(ev(a));
      case "class": { const out = {}; for (const k in a) out[k] = !!ev(a[k]); return out; }
      case "obj": { const out = {}; for (const k in a) out[k] = ev(a[k]); return out; }
      // a client component's (clientX): Go's integer division and
      // conversion, a field or an index with the zero Go reads where JSON
      // has nothing, fmt's text of a number, strconv's fixed precision, a
      // helper's twin
      case "/": return ev(a) / ev(b);
      case "idiv": return Math.trunc(ev(a) / ev(b));
      case "%": return ev(a) % ev(b);
      case "int": return Math.trunc(ev(a));
      case ".": case "idx": { const o = ev(a), k = ev(b); return own(o, k) ? o[k] : ev(x[3]); }
      case "itoa": return String(Math.trunc(ev(a)));
      case "ftoa": return goFloat(ev(a));
      case "fixed": return goFixed(ev(a), b);
      case "call": { const f = helpers.get(a); if (f) return f(...x.slice(2).map(ev)); warn("no helper " + a + ": its twin didn't load"); return undefined; }
      // a derived twin's branch, and Go's runes: []rune(s), string(rs),
      // string(r), a slice of a list
      case "?": return ev(a) ? ev(b) : ev(x[3]);
      case "runes": return Array.from(String(ev(a)), (c) => c.codePointAt(0));
      case "rstr": { let out = ""; for (const c of ev(a) || []) out += goRune(c); return out; }
      case "chr": return goRune(ev(a));
      case "slice": { const v = ev(a), lo = ev(b), hi = ev(x[3]); return (v || []).slice(lo, hi == null ? undefined : hi); }
    }
    warn("unknown state expression " + op);
  }
  const own = (o, k) => o !== null && typeof o === "object" && Object.prototype.hasOwnProperty.call(o, k);
  // goRune is string(r): U+FFFD for what isn't a code point of text.
  const goRune = (c) => String.fromCodePoint(Number.isInteger(c) && c >= 0 && c <= 0x10ffff && (c < 0xd800 || c > 0xdfff) ? c : 0xfffd);
  // derived is a helper's twin the compiler derived from its Go body
  // (a program's hd): [params, body], the body an expression over
  // ["l", param].
  const derived = ([ps, body]) => (...args) => {
    const env = {};
    ps.forEach((p, i) => { env[p] = args[i]; });
    return ev(clientX(null, body, env));
  };
  // goFloat is a float64 as fmt's %v prints it: its shortest digits, in
  // %e form when its exponent is below -4 or at least 6.
  function goFloat(v) {
    if (typeof v !== "number") return "";
    if (!isFinite(v)) return v > 0 ? "+Inf" : v < 0 ? "-Inf" : "NaN";
    if (v === 0) return Object.is(v, -0) ? "-0" : "0";
    const [m, e] = Math.abs(v).toExponential().split("e"), digs = m.replace(".", ""), exp = +e, sign = v < 0 ? "-" : "";
    if (exp < -4 || exp >= 6) return sign + digs[0] + (digs.length > 1 ? "." + digs.slice(1) : "") + "e" + (exp < 0 ? "-" : "+") + String(Math.abs(exp)).padStart(2, "0");
    if (exp < 0) return sign + "0." + "0".repeat(-exp - 1) + digs;
    return sign + (digs.length > exp + 1 ? digs.slice(0, exp + 1) + "." + digs.slice(exp + 1) : digs + "0".repeat(exp + 1 - digs.length));
  }
  // goFixed is strconv.FormatFloat(v, 'f', prec, 64): v's exact value
  // rounded half to even at prec decimals.
  function goFixed(v, prec) {
    if (typeof v !== "number") return "";
    if (!isFinite(v)) return v > 0 ? "+Inf" : v < 0 ? "-Inf" : "NaN";
    const dv = new DataView(new ArrayBuffer(8));
    dv.setFloat64(0, v);
    const hi = dv.getUint32(0), lo = dv.getUint32(4), bexp = (hi >>> 20) & 0x7ff;
    let mant = (BigInt(hi & 0xfffff) << 32n) | BigInt(lo), e = bexp - 1075;
    if (bexp) mant |= 1n << 52n; else e = -1074;
    let num = mant * 10n ** BigInt(prec), q;
    if (e >= 0) q = num << BigInt(e);
    else {
      const den = 1n << BigInt(-e), r = num % den;
      q = num / den;
      if (2n * r > den || 2n * r === den && q % 2n === 1n) q += 1n;
    }
    let digs = q.toString().padStart(prec + 1, "0");
    if (prec > 0) digs = digs.slice(0, -prec) + "." + digs.slice(-prec);
    return (hi >>> 31 ? "-" : "") + digs;
  }
  // size is Go's len: a string's UTF-8 bytes, a list's items, a map's keys.
  function size(v) {
    if (typeof v === "string") { let n = 0; for (const ch of v) { const c = ch.codePointAt(0); n += c < 0x80 ? 1 : c < 0x800 ? 2 : c < 0x10000 ? 3 : 4; } return n; }
    return v == null ? 0 : Array.isArray(v) ? v.length : typeof v === "object" ? Object.keys(v).length : 0;
  }
  // deps are the state paths an expression reads, each state set up.
  function deps(x, out = []) {
    if (Array.isArray(x)) x.slice(1).forEach((y) => deps(y, out));
    else if (x && typeof x === "object") {
      if ("s" in x) out.push([sinit(x).s, ...(x.p || [])]);
      else if (!("v" in x)) for (const k in x) deps(x[k], out);
    }
    return out;
  }
  const unsub = (b) => b.deps.forEach((d) => { const s = subs.get(d[0]); if (s) s.delete(b); });
  // Client components (@ui.Client): the component's root holds its mount,
  // data-vk-c — its program's hash (c), its helpers' tag (h) when it calls
  // any, its props (p) and its states' references (st) — and each spot of
  // its markup a binding naming a slot of the program, {"c": i}. The
  // program is data, loaded once by its hash: a list of slots, each tagged
  // with its kind — "x", an expression over the props (["p", key]), the
  // states (["st", name, field…]) and helpers (["call", name, args…]); a
  // frame kind is for structure. A spot binds the slot's expression with
  // the mount's inputs in place, its props one state of the mount's own
  // ("cp:" and a number), so a change of them — a patch's new mount,
  // vuka.client.props — reaches what reads them as a write of a state
  // does. Until the program and its helpers' twins load, a spot shows what
  // the server rendered.
  const programs = new Map(), mounts = new WeakMap(), helpers = new Map(), helperTags = new Map();
  const instances = new Map(); // an instance's place (its mount's i) → its mount
  const assetBase = src.origin + src.pathname.replace(/[^/]*$/, "");
  let mountSeq = 0;
  function mountOf(el) {
    const root = el.closest("[data-vk-c]"), attr = root && root.getAttribute("data-vk-c");
    if (!root) return null;
    let m = mounts.get(root);
    if (m && m.attr === attr) return m;
    let x;
    try { x = JSON.parse(attr); } catch (_) { warn("bad client mount"); return null; }
    if (!m) mounts.set(root, m = { id: "cp:" + ++mountSeq });
    Object.assign(m, { root, attr, hash: x.c, tag: x.h, st: x.st || {}, k: x.k || [], i: x.i, z: x.z || null });
    m.confirmed = x.p || {};
    m.layer ||= [];
    if (x.i) instances.set(x.i, m);
    if (!store.has(m.id)) store.set(m.id, layered(m));
    else relayer(m);
    return m;
  }
  // The pending layer (ui.JS.Optimistic's effects): a mount keeps its
  // confirmed props, the server's, and a queue of pending effects, each a
  // push's; its props state is what the effects make of the confirmed
  // props, computed again when either changes. A push settling takes its
  // effects off the queue (fxSettle): it never restores a snapshot, so
  // the server's props always win.
  function layered(m) {
    let v = m.confirmed;
    for (const l of m.layer) for (const f of l.fx) v = applyFx(v, f);
    return v;
  }
  function relayer(m) {
    const v = layered(m);
    if (equal(store.get(m.id), v)) return;
    const was = serverWrite;
    serverWrite = true;
    try { swrite({ s: m.id }, v); } finally { serverWrite = was; }
  }
  // applyFx is v with one effect applied, as ui.ApplyEffects applies it:
  // ["set"|"add"|"toggle"|"append"|"prepend"|"remove", path, arg]. Each
  // object and list on the path is copied; a path reaching nothing, or a
  // value of another kind than the op takes, leaves v as it is.
  function applyFx(v, eff) {
    const [op, path, arg] = Array.isArray(eff) ? eff : [];
    if (!Array.isArray(path) || !path.length) return v;
    const obj = (o) => o !== null && typeof o === "object" && !Array.isArray(o);
    const leaf = (cur) => {
      const none = cur === undefined || cur === null;
      switch (op) {
        case "set": return [arg === undefined ? null : arg];
        case "add": return none || typeof cur === "number" ? [(none ? 0 : cur) + (typeof arg === "number" ? arg : 0)] : null;
        case "toggle": return none || typeof cur === "boolean" ? [!cur] : null;
        case "append": case "prepend":
          if (!none && !Array.isArray(cur)) return null;
          return [op === "append" ? [...(cur || []), arg] : [arg, ...(cur || [])]];
      }
      return null;
    };
    const keyOf = (x) => x === undefined ? "null" : JSON.stringify(x);
    const at = (cur, i) => {
      const step = path[i], last = i === path.length - 1;
      if (obj(cur)) {
        if (typeof step !== "string") return null;
        const out = { ...cur };
        if (last) {
          if (op === "remove") { if (!own(cur, step)) return null; delete out[step]; return out; }
          const nv = leaf(own(cur, step) ? cur[step] : undefined);
          if (!nv) return null;
          out[step] = nv[0];
          return out;
        }
        const nv = at(own(cur, step) ? cur[step] : undefined, i + 1);
        if (!nv) return null;
        out[step] = nv;
        return out;
      }
      if (Array.isArray(cur)) {
        let j = -1;
        if (typeof step === "number") { if (Number.isInteger(step) && step >= 0 && step < cur.length) j = step; }
        else if (obj(step)) { const want = keyOf(step.v), k = keyPath(step.k); j = k ? cur.findIndex((it) => obj(it) && keyOf(dig(it, k)) === want) : -1; }
        if (j < 0) return null;
        const out = cur.slice();
        if (last) {
          if (op === "remove") { out.splice(j, 1); return out; }
          const nv = leaf(cur[j]);
          if (!nv) return null;
          out[j] = nv[0];
          return out;
        }
        const nv = at(cur[j], i + 1);
        if (!nv) return null;
        out[j] = nv;
        return out;
      }
      return null;
    };
    return at(v, 0) || v;
  }
  // takeFx is the effects the running chain declared for its next push,
  // each with the mount it changes.
  function takeFx() {
    const fx = rec && rec.fx ? rec.fx.splice(0) : [];
    return fx.flatMap(({ at, fx, src }) => {
      const m = at && at.closest ? mountOf(at) : null;
      if (!m) { warn("ui.JS.Optimistic: no client component around the element its effects change"); return []; }
      return [{ m, fx, src }];
    });
  }
  // layer puts a push's effects on their mounts' queues.
  function layer(p, fx) {
    if (!p || !fx.length) return;
    p.fx = fx;
    fx.forEach(({ m, fx }) => { m.layer.push({ p, fx }); relayer(m); });
    flushStates();
  }
  // fxSettle takes a settled push's effects off their queues: over the
  // socket the reply's patch has brought the server's props; over HTTP
  // (p.http), a success brings none, so its effects become the confirmed
  // props'.
  function fxSettle(p, error) {
    if (!p.fx) return;
    for (const m of new Set(p.fx.map((x) => x.m))) {
      const mine = m.layer.filter((l) => l.p === p);
      m.layer = m.layer.filter((l) => l.p !== p);
      if (!error && p.http) for (const l of mine) for (const f of l.fx) m.confirmed = applyFx(m.confirmed, f);
      relayer(m);
    }
    p.fx = null;
    flushStates();
  }
  // unlayer takes a replying push's effects off before its patch applies,
  // so the server's props aren't shown with the effects applied twice;
  // settling it renders what is left.
  function unlayer(p) {
    if (p && p.fx) p.fx.forEach(({ m }) => { m.layer = m.layer.filter((l) => l.p !== p); });
  }
  // In development (and under the dev verifier) an acked push's effects
  // are checked against the server's answer: predicted is what they make
  // of the confirmed props before its patch, and once the patch is in,
  // checkFx compares that with the server's props on each path an effect
  // wrote, warning once with the attribute's place (the effect's src) when
  // they differ — the handler doesn't do what the effect claims.
  function predicted(p) {
    if (!p || !p.fx || !(dev || window.__vkVerify)) return null;
    return p.fx.map(({ m, fx, src }) => ({ m, fx, src, want: fx.reduce(applyFx, m.confirmed) }));
  }
  function checkFx(checks) {
    for (const { m, fx, src, want } of checks || []) {
      if (!m.root || !m.root.isConnected) continue;
      mountOf(m.root);
      const got = m.confirmed;
      for (const f of fx) {
        const path = Array.isArray(f) && f[1];
        if (!Array.isArray(path)) continue;
        const w = valueAt(want, path), g = valueAt(got, path);
        if (equal(w.v, g.v) && w.has === g.has) continue;
        const what = (r) => !r.has ? (f[0] === "remove" ? "it removed" : "nothing there") : JSON.stringify(r.v);
        warn((src ? "the effect at " + src : "an optimistic effect") + " predicted " + pathText(path) + (f[0] === "remove" ? " removed" : " = " + what(w)) + "; the server rendered " + (g.has ? JSON.stringify(g.v) : "nothing there"));
      }
    }
  }
  // valueAt is the value at path in v, as applyFx finds it: has, whether
  // the path reaches one.
  function valueAt(v, path) {
    let cur = v;
    for (const step of path) {
      if (Array.isArray(cur)) {
        let j = -1;
        if (typeof step === "number") j = Number.isInteger(step) && step >= 0 && step < cur.length ? step : -1;
        else if (step && typeof step === "object") { const want = JSON.stringify(step.v === undefined ? null : step.v), k = keyPath(step.k); j = k ? cur.findIndex((it) => it && typeof it === "object" && JSON.stringify(dig(it, k) === undefined ? null : dig(it, k)) === want) : -1; }
        if (j < 0) return { has: false };
        cur = cur[j];
      } else if (cur !== null && typeof cur === "object" && typeof step === "string" && own(cur, step)) cur = cur[step];
      else return { has: false };
    }
    return { has: true, v: cur };
  }
  const pathText = (path) => path.map((s, i) => typeof s === "string" ? (i ? "." : "") + s : typeof s === "number" ? "[" + s + "]" : "[" + [].concat(s.k).join(".") + "=" + JSON.stringify(s.v) + "]").join("");
  // keyPath is an item step's key as a path: a field's JSON name or a
  // list of them; dig the value at it.
  const keyPath = (k) => typeof k === "string" ? [k] : Array.isArray(k) && k.length && k.every((x) => typeof x === "string") ? k : null;
  const dig = (o, k) => k.reduce((v, f) => v !== null && typeof v === "object" && own(v, f) ? v[f] : undefined, o);
  // Fire-time operands (uigen.Fire): a handler inside a client
  // component's frame is rendered once, into the mount, so what it reads
  // of a keyed range's item is {"$x": expression}, read when the event
  // fires in the scope of the item the element is in: each for frame
  // around it, outermost first, its row found by data-vk-key in the list
  // as the pending layer shows it (what the visitor clicked on). scopeOf
  // is that scope, or null when the program hasn't loaded or a row's item
  // is gone; fireVal is v with its operands read — {"$read": …} too, in an
  // effect's value — or unread.
  const unread = {};
  const isFire = (v) => v !== null && typeof v === "object" && !Array.isArray(v) && Object.keys(v).length === 1 && "$x" in v;
  function scopeOf(el) {
    const root = el && el.closest && el.closest("[data-vk-c]"), m = root && mountOf(root);
    if (!m) return null;
    const p = program(m.hash, m.tag);
    if (!p.ok) return null;
    const rows = [];
    for (let n = el; n && n !== root; n = n.parentElement) {
      const slot = frameAt(n);
      if (slot !== null) rows.unshift({ n, f: p.prog.s[slot] });
    }
    let env = {};
    for (const { n, f } of rows) {
      if (!f || f[0] !== "for") continue;
      const key = n.getAttribute("data-vk-key"), kd = f[4] && (f[4].d || []).find((d) => d && d[0] === "a" && d[1] === "data-vk-key");
      const list = cev(m, f[1], env);
      if (key === null || !kd || !Array.isArray(list)) return null;
      const at = (i) => { const e = { ...env }; if (f[2]) e[f[2]] = i; if (f[3]) e[f[3]] = list[i]; return e; };
      const i = list.findIndex((_, i) => goText(cev(m, kd[2], at(i))) === key);
      if (i < 0) return null;
      env = at(i);
    }
    return { m, env };
  }
  // frameAt is the slot of the frame whose marks n sits between, as one of
  // its top nodes; null for none.
  function frameAt(n) {
    let d = 0;
    for (let s = n.previousSibling; s; s = s.previousSibling) {
      if (s.nodeType !== 8) continue;
      if (s.data === "/vk-c") d++;
      else if (s.data.startsWith("vk-c:")) { if (!d) return +s.data.slice(5); d--; }
    }
    return null;
  }
  function fireVal(el, v, top) {
    let sc;
    const walk = (x, deep) => {
      if (x === null || typeof x !== "object") return x;
      if (isFire(x)) {
        if (sc === undefined) sc = scopeOf(el);
        return sc ? cev(sc.m, x.$x, sc.env) : unread;
      }
      if (!deep) return x;
      if (!Array.isArray(x) && Object.keys(x).length === 1 && x.$read) return arg(el, x);
      const out = Array.isArray(x) ? [] : {};
      for (const k in x) if ((out[k] = walk(x[k], deep)) === unread) return unread;
      return out;
    };
    if (!top) return walk(v, true);
    const out = [];
    for (const x of v) if (out[out.push(walk(x, false)) - 1] === unread) return unread;
    return out;
  }
  // program is the program hash names, loading; once it is ready the spots
  // waiting for it bind.
  function program(hash, tag) {
    let p = programs.get(hash);
    if (p) return p;
    programs.set(hash, p = { prog: null, waiting: new Set() });
    fetch(assetBase + "p/" + hash + ".json").then((r) => r.ok ? r.json() : Promise.reject(new Error("HTTP " + r.status)))
      .then((prog) => {
        p.prog = prog;
        for (const n in prog.hd || {}) if (!helpers.has(n)) helpers.set(n, derived(prog.hd[n]));
        return (prog.h || []).some((n) => !helpers.has(n)) ? twins(tag) : null;
      })
      .then(() => {
        p.ok = true;
        const els = [...p.waiting];
        p.waiting.clear();
        els.forEach((el) => { if (el.isConnected) bind(el); });
        if (dirty.size) flushStates();
      })
      .catch((err) => warn("client component " + hash + ": " + err.message));
    return p;
  }
  // twins loads the helpers' twins, /_vuka/h/<tag>.js: each calls
  // vuka.helper.
  function twins(tag) {
    if (!tag) return Promise.reject(new Error("its mount names no helpers"));
    let w = helperTags.get(tag);
    if (!w) helperTags.set(tag, w = new Promise((ok, fail) => {
      const s = document.createElement("script");
      if (script.nonce) s.nonce = script.nonce;
      s.src = assetBase + "h/" + tag + ".js";
      s.onload = ok;
      s.onerror = () => fail(new Error("its helpers didn't load"));
      document.head.appendChild(s);
    }));
    return w;
  }
  // spotsIn is binding x with each of its client spots ({"c": i}, a
  // ui.Classes' too) as its slot's expression; undefined while their
  // program loads.
  function spotsIn(el, x) {
    if (x === null || typeof x !== "object") return x;
    const ks = Array.isArray(x) ? null : Object.keys(x);
    if (ks && ks.length === 1 && ks[0] === "c" && typeof x.c === "number") return spotX(el, x.c);
    if (ks && "s" in x || ks && "v" in x) return x;
    const out = Array.isArray(x) ? [] : {};
    for (const k in x) if ((out[k] = spotsIn(el, x[k])) === undefined) return undefined;
    return out;
  }
  // spotX is slot i of el's client component as a binding's expression;
  // undefined while its program loads.
  function spotX(el, i) {
    const m = mountOf(el);
    if (!m) { warn("a client spot outside its component"); return undefined; }
    const p = program(m.hash, m.tag);
    if (!p.ok) { p.waiting.add(el); return undefined; }
    const slot = p.prog.s[i];
    if (!slot || slot[0] !== "x") { warn("client component " + m.hash + " has no expression " + i); return undefined; }
    return clientX(m, slot[1]);
  }
  function clientX(m, x, env) {
    if (!Array.isArray(x)) {
      if (x === null || typeof x !== "object" || "v" in x) return x;
      const out = {};
      for (const k in x) out[k] = clientX(m, x[k], env);
      return out;
    }
    switch (x[0]) {
      case "l": return { v: env && x[1] in env ? env[x[1]] : null };
      case "p": return m.pv ? { v: own(m.pv, x[1]) ? m.pv[x[1]] : null } : { s: m.id, p: x.slice(1) };
      case "st": {
        const r = m.st[x[1]];
        if (!r) { warn("a client component's mount has no state " + x[1]); return null; }
        return x.length > 2 ? { ...r, p: [...(r.p || []), ...x.slice(2)] } : r;
      }
      case "call": return ["call", x[1], ...x.slice(2).map((y) => clientX(m, y, env))];
    }
    return [x[0], ...x.slice(1).map((y) => clientX(m, y, env))];
  }
  // Frames (client-components.md §5): a slot ["if", [[cond, T]…]] or
  // ["for", list, key, value, T] the browser renders whole, its markup T
  // the statics the server's renderer writes around its dynamics — {"s":
  // […], "d": [["t", x] text | ["a", name, x] an attribute written whole |
  // ["u", name, x, media] a URL attribute | ["k", m] the mount's m-th
  // server value | ["f", slot] a frame | null]} — so the browser writes
  // the bytes the server does. The server marks a frame's place with
  // <!--vk-c:slot--> … <!--/vk-c-->; a branch's arms carry data-vk-br, so
  // one replaces another whole; a for's items data-vk-key, so each keeps
  // its element as the list moves. A change of an input the frames read
  // renders the component's outermost frames again, and each whose markup
  // changed is morphed into place.
  const escHTML = (s) => s.replace(/[&'<>"]/g, (c) => c === "&" ? "&amp;" : c === "'" ? "&#39;" : c === "<" ? "&lt;" : c === ">" ? "&gt;" : "&#34;");
  const goText = (v) => v == null ? "" : typeof v === "boolean" ? String(v) : typeof v === "number" ? String(v) : typeof v === "string" ? v : JSON.stringify(v);
  function goURL(v, media) {
    if (media) { const d = v.replace(/^[\x00-\x20]+/, "").toLowerCase(); if (["data:image/", "data:audio/", "data:video/", "data:text/vtt"].some((p) => d.startsWith(p))) return v; }
    const i = v.indexOf(":");
    if (i >= 0 && !v.slice(0, i).includes("/") && !/^(https?|mailto|tel|ftps?)$/i.test(v.slice(0, i))) return "about:invalid#TemplFailedSanitizationURL";
    return v;
  }
  function goAttr(name, v) {
    if (v == null || v === false) return "";
    if (v === true) return " " + name;
    if (typeof v === "object") v = name === "class" ? Object.keys(v).sort().filter((k) => v[k]).join(" ") : JSON.stringify(v);
    return " " + name + '="' + escHTML(goText(v)) + '"';
  }
  const cev = (m, x, env) => ev(clientX(m, x, env));
  function frameHTML(m, prog, slot, env) {
    const f = prog.s[slot];
    let out = "";
    if (!f) { warn("client component " + m.hash + " has no frame " + slot); return out; }
    if (f[0] === "if") {
      for (const [cond, t] of f[1]) if (cond === null || cev(m, cond, env)) return t ? tmplHTML(m, prog, t, env) : "";
      return "";
    }
    if (f[0] !== "for") { warn("client component " + m.hash + ": slot " + slot + " is no frame"); return out; }
    const list = cev(m, f[1], env);
    if (!Array.isArray(list)) return out;
    list.forEach((v, i) => {
      const e = { ...env };
      if (f[2]) e[f[2]] = i;
      if (f[3]) e[f[3]] = v;
      if (f[4]) out += tmplHTML(m, prog, f[4], e);
    });
    return out;
  }
  function tmplHTML(m, prog, t, env) {
    let out = t.s[0];
    t.d.forEach((d, i) => {
      if (d) switch (d[0]) {
        case "t": out += escHTML(goText(cev(m, d[1], env))); break;
        case "a": out += goAttr(d[1], cev(m, d[2], env)); break;
        case "u": { const v = cev(m, d[2], env); out += v == null ? "" : goAttr(d[1], typeof v === "string" ? goURL(v, d[3]) : v); break; }
        case "k": out += m.k[d[1]] || ""; break;
        case "f": out += "<!--vk-c:" + d[1] + "-->" + frameHTML(m, prog, d[1], env) + "<!--/vk-c-->"; break;
        case "c": out += compHTML(m, prog, d[1], env); break;
      }
      out += t.s[i + 1];
    });
    return out;
  }
  // A client component inside a frame (client-components.md §11): the
  // browser makes its instance from the inner's own markup (its program's
  // r) and the prototype the outer's mount carries for the slot (z: the
  // inner's mount and the values its markup takes from the server, its
  // states named under ~vkp~). The instance's place — the outer's (i), the
  // slot, the keys of the rows around it — names its states, as the
  // server names them, so a row the server renders and one the browser
  // makes are one instance. Its props are the prototype's with the slot's
  // expressions in place; an instance already shown renders with its
  // pending effects over them.
  const keyEsc = (s) => encodeURIComponent(String(s)).replace(/[!*'()]/g, (c) => "%" + c.charCodeAt(0).toString(16).toUpperCase());
  function goJSON(v) {
    if (Array.isArray(v)) return "[" + v.map(goJSON).join(",") + "]";
    if (v && typeof v === "object") return "{" + Object.keys(v).sort().map((k) => JSON.stringify(k) + ":" + goJSON(v[k])).join(",") + "}";
    return v === undefined ? "null" : JSON.stringify(v).replace(/\u2028/g, "\\u2028").replace(/\u2029/g, "\\u2029");
  }
  function compHTML(m, prog, slot, env) {
    const c = prog.s[slot], z = m.z && m.z[slot], ip = z && programs.get(z.m.c);
    if (!c || c[0] !== "comp" || !z) { warn("client component " + m.hash + " has no prototype for " + slot); return ""; }
    if (!ip || !ip.ok || !(z.t || ip.prog.r)) { warn("client component " + z.m.c + " can't be made here: its program " + (ip && ip.ok ? "has no markup" : "isn't loaded")); return ""; }
    const at = m.i + "/" + slot + (c[2] || []).map((k) => "/" + keyEsc(goText(cev(m, k, env)))).join("");
    const place = (t) => t.split("~vkp~").join(at);
    const mount = JSON.parse(place(JSON.stringify(z.m))), p = { ...(mount.p || {}) };
    for (const k in c[1]) p[k] = cev(m, c[1][k], env);
    mount.p = p;
    const seen = instances.get(at);
    let pv = p;
    if (seen && seen.root.isConnected) for (const l of seen.layer) for (const f of l.fx) pv = applyFx(pv, f);
    const inner = { id: null, hash: mount.c, pv, st: mount.st || {}, k: mount.k || [] };
    const t = z.t || ip.prog.r, rk = (z.r || []).map(place);
    let out = t.s[0];
    t.d.forEach((d, i) => {
      if (d) switch (d[0]) {
        case "m": out += goAttr("data-vk-c", goJSON(mount)); break;
        case "s": out += '<vk-t data-vk-b="' + escHTML('{"c":' + d[1] + "}") + '">' + escHTML(goText(spotValue(inner, ip.prog, d[1]))) + "</vk-t>"; break;
        case "b": {
          let v = spotValue(inner, ip.prog, d[2]);
          if (typeof v === "boolean" && /^aria-/i.test(d[1])) v = String(v);
          out += (d[3] && v != null ? goAttr(d[1], typeof v === "string" ? goURL(v, d[4]) : v) : goAttr(d[1], v)) + " data-vk-b-" + d[1].toLowerCase() + '="' + escHTML('{"c":' + d[2] + "}") + '"';
          break;
        }
        case "k": out += rk[d[1]] || ""; break;
        case "f": out += "<!--vk-c:" + d[1] + "-->" + frameHTML(inner, ip.prog, d[1], {}) + "<!--/vk-c-->"; break;
      }
      out += t.s[i + 1];
    });
    return out;
  }
  function spotValue(m, prog, i) {
    const s = prog.s[i];
    if (!s || s[0] !== "x") { warn("client component " + m.hash + " has no expression " + i); return null; }
    return cev(m, s[1], {});
  }
  // topFrames are the outermost frames of root's markup: each one's
  // marks and slot.
  function topFrames(root) {
    const out = [];
    const walk = (el) => {
      for (let n = el.firstChild; n; n = n.nextSibling) {
        if (n.nodeType === 8 && n.data.startsWith("vk-c:")) {
          let d = 0, e = n.nextSibling;
          for (; e; e = e.nextSibling) if (e.nodeType === 8) { if (e.data.startsWith("vk-c:")) d++; else if (e.data === "/vk-c" && !d--) break; }
          if (!e) { warn("a client frame without its end"); return; }
          out.push({ start: n, end: e, slot: +n.data.slice(5) });
          n = e;
        } else if (n.nodeType === 1 && !n.hasAttribute("data-vk-c")) walk(n);
      }
    };
    walk(root);
    return out;
  }
  const frameShown = new WeakMap(); // a frame's start mark → the markup last put there
  // framesBinding is the binding that renders el's frames again when an
  // input they read changes; null when its program has none (or loads).
  function framesBinding(el, old) {
    const m = mountOf(el);
    if (!m) return null;
    const p = program(m.hash, m.tag);
    if (!p.ok) { p.waiting.add(el); return null; }
    const refs = [];
    const scan = (x) => {
      if (!Array.isArray(x)) { if (x && typeof x === "object") for (const k in x) scan(x[k]); return; }
      if (x[0] === "p") refs.push({ s: m.id });
      else if (x[0] === "st" && m.st[x[1]]) refs.push(m.st[x[1]]);
      else (typeof x[0] === "string" ? x.slice(1) : x).forEach(scan);
    };
    const frames = p.prog.s.filter((f) => f[0] === "if" || f[0] === "for");
    if (!frames.length) return null;
    for (const k in m.z || {}) {
      const ip = program(m.z[k].m.c, m.z[k].m.h);
      if (!ip.ok) { ip.waiting.add(el); return null; }
    }
    frames.forEach(scan);
    const b = old.find((o) => o.kind === "frames") || { el, kind: "frames" };
    return Object.assign(b, { m, prog: p.prog, x: ["frames", ...refs] });
  }
  // renderFrames puts each of b's component's outermost frames in place as
  // the program renders it now.
  function renderFrames(b) {
    const root = b.el, changed = [], placed = [];
    for (const fr of topFrames(root)) {
      const html = frameHTML(b.m, b.prog, fr.slot, {});
      // a frame met first shows the server's render of the inputs it
      // came with (TestClientCoherence, the dev verifier): kept as is
      const shown = frameShown.get(fr.start);
      if (shown === undefined || shown === html) { frameShown.set(fr.start, html); continue; }
      const parent = fr.start.parentNode;
      quiet(() => { arrangeRows(b, fr, html); morphRange(fr.start, fr.end, html); });
      frameShown.set(fr.start, html);
      changed.push(parent);
      if (parent === root) for (let n = fr.start.nextSibling; n && n !== fr.end; n = n.nextSibling) if (n.nodeType === 1) placed.push(n);
    }
    if (!changed.length) return;
    // what the new markup holds is attached after it is in place, in the
    // page's order: its bindings, then the effects a patch's elements get
    // (vk:patched — viewport watches, transitions, forms)
    for (const el of changed) if (el.isConnected && el !== root) bindIn(el, el.innerHTML);
    for (const el of placed) if (el.isConnected) bindIn(el, el.outerHTML);
    emit("vk:patched", { ids: [], client: root });
    if (window.__vkVerify) verifyClient(b);
  }
  // arrangeRows puts a keyed range's rows (a for frame, fr, one element an
  // item) in the order of html, its new markup, before the morph fills in
  // what changed. Rows already in order stay: a live parent's patch moved
  // them as the server's steps said (the tree's {"k": …} of the rows,
  // arrange). Any other reorder — a list the browser changed — is
  // reorderPlan's: a longest run stays, the rest move once each. A
  // new row is html's; a row that would move while it holds the focus
  // leaves the order to the morph.
  function arrangeRows(b, fr, html) {
    const f = b.prog.s[fr.slot];
    if (!f || f[0] !== "for") return;
    const rows = [];
    for (let n = fr.start.nextSibling; n && n !== fr.end; n = n.nextSibling) {
      if (n.nodeType === 1) rows.push(n);
      else if (n.nodeType !== 3 || n.data.trim()) return;
    }
    const parent = fr.start.parentNode, tmp = parent.cloneNode(false);
    tmp.innerHTML = html;
    const fresh = Array.from(tmp.childNodes).filter((n) => n.nodeType === 1);
    if (fresh.length !== Array.from(tmp.childNodes).filter((n) => n.nodeType !== 3 || n.data.trim()).length) return;
    const keys = rows.map((r) => r.getAttribute("data-vk-key")), next = fresh.map((r) => r.getAttribute("data-vk-key"));
    if (keys.includes(null) || next.includes(null) || new Set(keys).size !== keys.length || new Set(next).size !== next.length) return;
    if (keys.length === next.length && keys.every((k, i) => k === next[i])) return; // in order: a live patch's tree moved them already
    const plan = reorderPlan(keys, next);
    const f0 = document.activeElement;
    if (f0 && f0 !== document.body && rows.some((r, i) => r.contains(f0) && plan.from.some((x, j) => x === i && !plan.stay[j]))) return;
    placeRows(parent, rows, plan, (j) => fresh[j], fr.end);
  }
  // morphRange morphs the nodes between start and end into html, parsed
  // where they are: the parent's other children stay as they are.
  function morphRange(start, end, html) {
    const parent = start.parentNode, tmp = parent.cloneNode(false), next = parent.cloneNode(false);
    tmp.innerHTML = html;
    for (let n = parent.firstChild; n; n = n.nextSibling) {
      next.appendChild(n.cloneNode(true));
      if (n !== start) continue;
      while (tmp.firstChild) next.appendChild(tmp.firstChild);
      n = end;
      next.appendChild(end.cloneNode(true));
    }
    children(parent, next);
  }
  // verifyClient (window.__vkVerify, the dev and test mode) asks the
  // server to render b's component with its inputs as they stand (a POST
  // of them to the program's URL, which a development app answers) and
  // compares: a difference is a bug of the compiler, the two lowerings
  // of one template drifting apart.
  function verifyClient(b) {
    const m = b.m, sts = {};
    for (const k in m.st) sts[k] = sread(m.st[k]);
    const body = JSON.stringify({ p: store.get(m.id) || {}, st: sts });
    fetch(assetBase + "p/" + m.hash + ".json", { method: "POST", headers: { "content-type": "application/json" }, body })
      .then((r) => r.status === 404 ? null : r.ok ? r.text() : Promise.reject(new Error("HTTP " + r.status)))
      .then((html) => {
        if (html == null || !b.el.isConnected) return;
        const t = document.createElement("template");
        t.innerHTML = html;
        const want = t.content.firstElementChild, got = b.el;
        const a = clientCanon(got), w = want ? clientCanon(want) : "";
        if (a === w) return;
        let i = 0;
        while (i < a.length && a[i] === w[i]) i++;
        const msg = "client component " + m.hash + ": the browser's render differs from the server's (a compiler bug): …" + a.slice(Math.max(0, i - 40), i + 80) + " ≠ …" + w.slice(Math.max(0, i - 40), i + 80);
        console.error("vuka: " + msg);
        (window.__vkDiverged ||= []).push(msg);
        if (typeof window.__vkVerifyFail === "function") window.__vkVerifyFail(msg);
      })
      .catch((err) => warn("verify client component " + m.hash + ": " + err.message));
  }
  // clientCanon is el's markup as the verifier compares it: its mount, and
  // the states' ids and initial values a render numbers its own way, left
  // out.
  function clientCanon(el) {
    const c = el.cloneNode(true);
    c.removeAttribute("data-vk-c");
    const fix = (n) => {
      if (n.nodeType !== 1) return;
      for (const a of [...n.attributes]) if (/^data-vk-/.test(a.name)) n.setAttribute(a.name, a.value.replace(/"s":"[^"]*"/g, '"s":"K"').replace(/"i":("(?:[^"\\]|\\.)*"|[^,}\]]*)/g, '"i":I'));
      n.childNodes.forEach(fix);
    };
    fix(c);
    return c.outerHTML;
  }
  // feedOf is the props a nested client component (its mount's o, a slot
  // of the component its root is in: ["comp", {prop: expression}]) takes
  // from the outer's inputs, as one expression; undefined while the
  // outer's program loads, or for none. feed writes them into its props,
  // as the browser's: the server's next mount of it brings its own.
  function feedOf(el) {
    let x;
    try { x = JSON.parse(el.getAttribute("data-vk-c")); } catch (_) { return undefined; }
    if (!x || typeof x.o !== "number") return undefined;
    const up = el.parentElement && el.parentElement.closest("[data-vk-c]"), m = up && mountOf(up);
    if (!m) { warn("a nested client component outside another"); return undefined; }
    const p = program(m.hash, m.tag);
    if (!p.ok) { p.waiting.add(el); return undefined; }
    const slot = p.prog.s[x.o];
    if (!slot || slot[0] !== "comp") { warn("client component " + m.hash + " has no component " + x.o); return undefined; }
    if (slot[2]) return undefined; // inside a frame: the frame writes its mount, props and all
    const out = {};
    for (const k in slot[1]) out[k] = clientX(m, slot[1][k]);
    return ["obj", out];
  }
  // The fed props are the inner's confirmed ones (m.confirmed), as a
  // server's mount's are; with a pending layer (step 4) the write goes
  // through it — relayer(m) — never straight to the props state.
  function feed(el, v) {
    const m = mountOf(el);
    if (!m || !v) return;
    const now = { ...(m.confirmed || {}), ...v }; // mountOf read a new mount's props, the server's, into m.confirmed
    if (m.fed === m.attr && equal(now, m.confirmed)) return;
    m.confirmed = now;
    m.fed = m.attr;
    relayer(m);
  }
  // client is a client component's for scripts and tests: props sets the
  // props of the component el roots, as a live parent's patch would.
  const client = {
    // frames is the markup the program renders for the outermost frames of
    // the component el roots, by slot, for the tests.
    frames: (el) => {
      const b = (bound.get(el) || []).find((o) => o.kind === "frames");
      return b ? topFrames(el).map((fr) => ({ slot: fr.slot, html: frameHTML(b.m, b.prog, fr.slot, {}) })) : null;
    },
    props: (el, props) => {
      const m = el && el.hasAttribute && el.hasAttribute("data-vk-c") ? mountOf(el) : null;
      if (!m) return warn("vuka.client.props: not a client component's root");
      m.confirmed = props;
      relayer(m);
      flushStates();
    },
    reorder: (parent, nodes, keys, next, make, end) => placeRows(parent, nodes, reorderPlan(keys, next), make, end || null),
    stepped: (items, steps) => stepValues(items, steps),
    // apply is props with effects applied in order (ui.ApplyEffects').
    apply: (props, effects) => (effects || []).reduce(applyFx, props),
    // pending is the effects waiting on the component el roots, in order.
    pending: (el) => {
      const m = el && el.hasAttribute && el.hasAttribute("data-vk-c") ? mountOf(el) : null;
      return m ? m.layer.flatMap((l) => l.fx) : [];
    },
  };
  // A keyed range's rows in an order only the browser knows of — a list
  // a state holds, rewritten — are diffed here (reorderPlan): the old keys
  // mapped to their rows, the new order's old indices, a longest
  // increasing run of them kept in place, the rest moved. The plan is from
  // — each new row's old index, -1 for a new one — and stay, the rows that
  // don't move; placeRows applies it backwards with insertBefore, each row
  // put before the one after it, so a row moves at most once. (A server's
  // patch needs none of it: the server knows both orders and ships the
  // steps, {"k": …}, for the rows and for the list prop: stepValues.)
  function reorderPlan(keys, next) {
    const at = new Map();
    keys.forEach((k, i) => at.set(k, i));
    const from = next.map((k) => { const i = at.get(k); if (i === undefined) return -1; at.delete(k); return i; });
    return { from, stay: increasing(from) };
  }
  // stepValues is items after a list prop's steps ({"k": steps}, ui's
  // listSteps): n > 0 the next n old items, -n the next n skipped, {m: i}
  // old item i moved here (u: its new value), {u: v} the next old item
  // now v, {n: v} a new one.
  function stepValues(items, steps) {
    const out = [];
    let i = 0;
    for (const st of steps) {
      if (typeof st === "number") { if (st > 0) out.push(...items.slice(i, i + st)); i += Math.abs(st); }
      else if (st.m !== undefined) out.push("u" in st ? st.u : items[st.m]);
      else if ("u" in st) { out.push(st.u); i++; }
      else out.push(st.n);
    }
    return out;
  }
  // placeRows puts parent's rows, nodes in order (before end), as plan says:
  // the rows it doesn't take removed, a new row made by make(j), and the
  // moving rows inserted backwards. The rows in their new order.
  function placeRows(parent, nodes, plan, make, end) {
    const { from, stay } = plan, taken = new Set(from);
    nodes.forEach((n, i) => { if (!taken.has(i) && n.parentNode === parent) parent.removeChild(n); });
    const out = from.map((i, j) => i >= 0 ? nodes[i] : make(j));
    for (let j = out.length - 1, ref = end; j >= 0; ref = out[j--]) if (!stay[j] || out[j].parentNode !== parent) parent.insertBefore(out[j], ref);
    return out;
  }
  // bindIn binds every element in root, whose HTML is html, that has
  // bindings, and unbinds those that lost theirs.
  // scoped, a frame-scoped morph's containers and the rows it morphed
  // (fastRows): the rows it left are as the last bindIn left them, and are
  // skipped.
  function bindIn(root, html, scoped) {
    awaitsIn();
    for (const r of root ? rootsOf(root) : []) bindOne(r, html, r === root ? scoped : null);
    teleport(html || "");
    if (dirty.size) flushStates(); // adopted server values reach bindings outside root
  }
  function bindOne(root, html, scoped) {
    let els;
    if (scoped && scoped.size) {
      els = [];
      const walk = (el) => {
        els.push(el);
        const rows = scoped.get(el);
        if (!rows) for (let c = el.firstElementChild; c; c = c.nextElementSibling) walk(c);
        else for (const i of rows) { const c = el.childNodes[i]; if (c && c.nodeType === 1) els.push(c, ...c.querySelectorAll("*")); }
      };
      walk(root);
      for (const el of els) if (el.tagName === "INPUT" && el.hasAttribute("data-vk-mixed")) el.indeterminate = true;
    } else for (const el of root.querySelectorAll("input[data-vk-mixed]")) el.indeterminate = true;
    if (!subs.size && !/ data-vk-(b|show|v|c=)/.test(html)) return;
    for (const el of els || [root, ...root.querySelectorAll("*")]) if (bound.has(el) || Array.from(el.attributes).some((a) => /^data-vk-(b|show|v|c)(-|$)/.test(a.name))) bind(el);
  }
  function bind(el) {
    const old = bound.get(el) || [], list = [];
    for (const a of Array.from(el.attributes)) {
      const m = /^data-vk-(b|show|v)(?:-(.+))?$/.exec(a.name);
      if (!m) continue;
      let x;
      try { x = JSON.parse(a.value); } catch (_) { warn("bad binding " + a.name); continue; }
      if (a.value.includes('"c":') && (x = spotsIn(el, x)) === undefined) continue;
      const kind = m[1] === "show" ? "show" : m[1] === "v" ? "vis" : m[2] ? "attr" : "text", name = m[2];
      const b = old.find((o) => o.kind === kind && o.name === name) || { el, kind, name };
      b.x = x;
      list.push(b);
    }
    if (el.hasAttribute("data-vk-c")) { mountOf(el); const fb = framesBinding(el, old); if (fb) list.push(fb); }
    const fx = el.hasAttribute("data-vk-c") ? feedOf(el) : undefined;
    if (fx) list.push(Object.assign(old.find((o) => o.kind === "fn" && o.name === "data-vk-c") || { el, kind: "fn", name: "data-vk-c", fn: (v) => feed(el, v) }, { x: fx }));
    old.forEach(unsub);
    list.forEach((b) => { b.deps = deps(b.x); b.deps.forEach((d) => { if (!subs.has(d[0])) subs.set(d[0], new Set()); subs.get(d[0]).add(b); }); });
    list.length ? bound.set(el, list) : bound.delete(el);
    list.forEach((b) => put(b, true));
  }
  // put shows a binding's value; again (after a morph or at first) puts
  // it back whatever the element shows, and a <vk-show> without a transition.
  function put(b, again) { return quiet(() => putIn(b, again)); }
  function putIn(b, again) {
    if (b.kind === "frames") return renderFrames(b);
    const v = ev(b.x), el = b.el;
    if (!again && equal(v, b.last)) return;
    b.last = v;
    if (b.kind === "fn") return b.fn(v);
    if (b.kind === "show") return showSet(b, !!v, again);
    if (b.kind === "vis") return visSet(b.el, !!v, again);
    if (b.kind === "text") {
      const t = v == null ? "" : String(v);
      if (el.textContent !== t) el.textContent = t;
      return;
    }
    const name = b.name;
    if (name === "class" && v && typeof v === "object") {
      for (const k in v) words(k).forEach((c) => classSet(el, c, !!v[k]));
      return;
    }
    const s = v === true ? (/^aria-/.test(name) ? "true" : "") : v === false ? (/^aria-/.test(name) ? "false" : null) : v == null ? null : String(v);
    if (!attrOK(name, s)) return;
    if (s === null) el.removeAttribute(name);
    else if (el.getAttribute(name) !== s) el.setAttribute(name, s);
    if (name === "value" && isField(el) && el.value !== (s || "")) el.value = s || "";
    if (name === "checked" && checkable(el)) el.checked = s !== null;
  }

  // classSet adds or removes class c as classList does, but leaves the
  // attribute alone when that would write back the value it holds (c
  // already as wanted, the attribute in the token list's own spelling): a
  // binding put back after every patch would otherwise touch each element
  // it binds, and a loop's rows touched are morphed again, whole.
  function classSet(el, c, on) {
    const l = el.classList;
    if (l.contains(c) === on && el.getAttribute("class") === Array.from(l).join(" ")) return;
    l[on ? "add" : "remove"](c);
  }

  // ui.Show: a <vk-show> (display: contents) around elements shown while
  // its expression holds. Its children carry the phases for CSS: data-closed
  // while hidden, data-enter appearing, data-leave disappearing; the
  // <vk-show> is hidden once their transitions or animations end (or their
  // longest one's time passes) — at once, in the same batch, when they have
  // none to wait for. A child with the popover attribute is shown with
  // showPopover instead, in the top layer; when the browser closes it (Escape,
  // a click outside) the state shown is written back: false, or true for a
  // negated one (a derived expression stays as it is). Reduced motion skips
  // the wait.
  const reduced = () => typeof matchMedia === "function" && matchMedia("(prefers-reduced-motion: reduce)").matches;
  function showSet(b, on, now) {
    const w = b.el, kids = Array.from(w.children), pops = kids.filter((k) => k.hasAttribute("popover"));
    const mark = (n, v) => kids.forEach((k) => v ? k.setAttribute(n, "") : k.removeAttribute(n));
    const wrap = (shown) => {
      const rest = (w.getAttribute("style") || "").replace(displayRe, "$1").replace(/^\s*;|;\s*$/g, "").trim();
      if (shown) { w.removeAttribute("hidden"); w.setAttribute("style", (rest ? rest + "; " : "") + "display: contents"); }
      else { w.setAttribute("hidden", ""); rest ? w.setAttribute("style", rest) : w.removeAttribute("style"); }
    };
    const pop = (shown) => pops.forEach((p) => { try { shown ? p.showPopover() : p.hidePopover(); } catch (_) {} });
    const visible = (shown) => { if (pops.length) { wrap(true); pop(shown); } else wrap(shown); };
    if (b.cancel) b.cancel();
    const phase = b.phase = {};
    if (now || reduced() || !on && pops.length && !pops.some(popOpen)) {
      mark("data-enter", false);
      mark("data-leave", false);
      mark("data-closed", !on);
      return visible(on);
    }
    if (on) {
      mark("data-leave", false);
      mark("data-closed", true);
      mark("data-enter", true);
      visible(true);
      frame(() => { if (b.phase === phase) { mark("data-closed", false); ended(b, kids, () => mark("data-enter", false)); } });
    } else {
      mark("data-enter", false);
      mark("data-leave", true);
      if (!kids.some((k) => longest(k)[1] > 0)) {
        mark("data-leave", false);
        mark("data-closed", true);
        return visible(false);
      }
      frame(() => { if (b.phase === phase) { mark("data-closed", true); ended(b, kids, () => { mark("data-leave", false); visible(false); }); } });
    }
  }
  // show={…}: an element (data-vk-v) hidden while its expression doesn't
  // hold. Its data-vk-transition animates the change — classes or inline
  // styles while it runs, at its start, at its end — the element hidden
  // once the leave phase's time has passed. A change while one runs
  // settles that one at once and starts from where it is; a first render,
  // a morph and reduced motion show the value at once.
  const visRuns = new WeakMap();
  function visSet(el, on, now) {
    const run = visRuns.get(el);
    if (run) run.settle();
    let t = null;
    try { t = JSON.parse(el.getAttribute("data-vk-transition") || "null"); } catch (_) {}
    const ph = t && (on ? t.enter : t.leave);
    if (now || reduced() || !ph || !(ph.c || ph.s)) return quiet(() => visible(el, on));
    const set = (i, add) => {
      if (ph.c) words(ph.c[i]).forEach((c) => el.classList[add ? "add" : "remove"](c));
      if (ph.s && el.style) for (const k in ph.s[i] || {}) add ? el.style.setProperty(k, ph.s[i][k]) : el.style.removeProperty(k);
    };
    let done = false, timer = 0;
    const r = { settle: () => {
      if (done) return;
      done = true;
      clearTimeout(timer);
      visRuns.delete(el);
      quiet(() => { [0, 1, 2].forEach((i) => set(i, false)); if (!on) visible(el, false); });
    } };
    visRuns.set(el, r);
    quiet(() => { set(0, true); set(1, true); if (on) visible(el, true); });
    frame(() => {
      if (done) return;
      quiet(() => { set(1, false); set(2, true); });
      timer = setTimeout(r.settle, t.ms == null ? 200 : t.ms);
    });
  }
  function visible(el, on) {
    if (on === el.hasAttribute("hidden")) on ? el.removeAttribute("hidden") : el.setAttribute("hidden", "");
  }
  const popOpen = (p) => { try { return p.matches(":popover-open"); } catch (_) { return false; } };
  // A popover the browser closed: the state its <vk-show> shows is written
  // back. A click that closed it by landing on its trigger (the same pointer
  // gesture) then doesn't write that state again, whichever comes first: the
  // close or the click.
  let gesture = 0, downAt = -Infinity;
  const dismissed = new Map(); // state key → the gesture that closed its popover
  document.addEventListener("pointerdown", () => { gesture++; downAt = Date.now(); dismissed.clear(); }, true);
  document.addEventListener("keydown", () => dismissed.clear(), true);
  const redismiss = (a, e) => e && e.type === "click" && a.s != null && dismissed.get(a.s) === gesture;
  document.addEventListener("toggle", (e) => {
    const p = e.target;
    if (e.newState !== "closed" || !p || !p.hasAttribute || !p.hasAttribute("popover") || !p.parentElement || popOpen(p)) return;
    const b = (bound.get(p.parentElement) || []).find((o) => o.kind === "show");
    if (!b || !b.last) return;
    const x = b.x, neg = Array.isArray(x) && x[0] === "!" && x.length === 2, r = neg ? x[1] : x;
    if (!r || typeof r !== "object" || Array.isArray(r) || !("s" in r)) return; // derived: not written
    swrite(r, neg);
    if (Date.now() - downAt < 1000) dismissed.set(r.s, gesture); // closed by a pointer, not a key
    flushStates();
  }, true);

  // ended calls done once each element's transitions and animations have
  // ended (or their time has passed), unless the binding moves on first.
  const ms = (list) => String(list || "0s").split(",").map((t) => parseFloat(t) * (/ms\s*$/.test(t) ? 1 : 1000) || 0);
  function longest(el) {
    if (typeof getComputedStyle !== "function") return [0, 0];
    const cs = getComputedStyle(el), max = (d, l) => Math.max(0, ...ms(d).map((x, i, a) => x + ms(l)[i % ms(l).length] || 0));
    const dur = (d) => Math.max(0, ...ms(d));
    return [Math.max(dur(cs.transitionDuration), dur(cs.animationDuration)), Math.max(max(cs.transitionDuration, cs.transitionDelay), max(cs.animationDuration, cs.animationDelay))];
  }
  function ended(b, els, done) {
    const ls = new Map(els.map((el) => [el, longest(el)]).filter(([, t]) => t[1] > 0));
    if (!ls.size) return done();
    let timer = 0;
    const off = () => { clearTimeout(timer); els.forEach((el) => { el.removeEventListener("transitionend", on); el.removeEventListener("animationend", on); }); b.cancel = null; };
    function on(e) {
      const el = e.currentTarget || e.target, t = ls.get(el);
      if (e.target !== el || !t || (e.elapsedTime || 0) * 1000 + 1 < t[0]) return;
      ls.delete(el);
      if (!ls.size) { off(); done(); }
    }
    els.forEach((el) => { el.addEventListener("transitionend", on); el.addEventListener("animationend", on); });
    timer = setTimeout(() => { off(); done(); }, Math.max(...[...ls.values()].map((t) => t[1])) + 50);
    b.cancel = off;
  }


  const focusStack = [];
  const focusable = "a[href], button:not([disabled]), input:not([disabled]):not([type=hidden]), select:not([disabled]), textarea:not([disabled]), [tabindex]:not([tabindex='-1'])";
  const first = (t) => t.querySelector("[autofocus]") || t.querySelector(focusable);

  // Debounce and throttle run the steps after them at a pace kept per
  // element and event type. A debounced step waiting in a form runs before
  // the form's submit; throttling a field's input still sends its last one.
  const paced = new WeakMap(), debouncing = new Set();
  function pace(kind, el, e, ms, fn) {
    const type = e ? e.type : "";
    if (type === "submit" && kind === "debounce") e.preventDefault();
    let m = paced.get(el);
    if (!m) paced.set(el, (m = {}));
    const p = m[kind + " " + type] ||= { el, type };
    if (kind === "debounce") {
      clearTimeout(p.timer);
      p.run = () => { clearTimeout(p.timer); debouncing.delete(p); fn(); };
      debouncing.add(p);
      p.timer = setTimeout(p.run, ms);
      return;
    }
    if (p.closed) {
      if (type === "submit") e.preventDefault();
      if (type === "input" || type === "change") p.last = fn;
      return;
    }
    p.closed = true;
    const reopen = () => {
      const last = p.last;
      p.last = null;
      if (!last) return void (p.closed = false);
      last();
      setTimeout(reopen, ms);
    };
    setTimeout(reopen, ms);
    fn();
  }
  document.addEventListener("submit", (e) => {
    debouncing.forEach((p) => { if (p.type !== "submit" && e.target.contains(p.el)) p.run(); });
  }, true);

  function copy(text, el) {
    const fallback = () => {
      const ta = document.createElement("textarea");
      ta.value = text;
      ta.setAttribute("style", "position: fixed; opacity: 0");
      document.body.appendChild(ta);
      ta.select();
      try { document.execCommand("copy"); } catch (_) {}
      ta.remove();
    };
    if (navigator.clipboard && window.isSecureContext) navigator.clipboard.writeText(text).catch(fallback);
    else fallback();
    if (el) {
      el.setAttribute("data-copied", "");
      setTimeout(() => el.removeAttribute("data-copied"), 1500);
    }
  }

  const each = (fn) => (el, a, e) => targets(el, a.to).forEach((t) => fn(t, a, e));
  // The attribute commands change no event handler attribute (on…) or
  // srcdoc, and set a URL attribute to no javascript:, data: or vbscript:
  // URL: what would run script in the page. The server's commands are
  // checked when built; these come from anywhere (an attribute's, Exec).
  const urlAttrs = new Set(["href", "src", "action", "formaction", "xlink:href", "poster", "data"]);
  const scriptURL = (v) => /^(javascript|data|vbscript):/i.test(String(v).replace(/[\u0000-\u0020\u007f]/g, ""));
  function attrOK(name, ...values) {
    const n = String(name).toLowerCase();
    if (n.startsWith("on") || n === "srcdoc" || urlAttrs.has(n) && values.some((v) => v != null && scriptURL(v))) {
      warn("refused to change attribute " + name);
      return false;
    }
    return true;
  }
  const jsOps = {
    add_class: classes("add"),
    remove_class: classes("remove"),
    toggle_class: classes("toggle"),
    set_attr: each((t, a) => attrOK(a.name, a.value) && touch(t, a.name, () => t.setAttribute(a.name, a.value))),
    remove_attr: each((t, a) => attrOK(a.name) && touch(t, a.name, () => t.removeAttribute(a.name))),
    toggle_attr: each((t, a) => attrOK(a.name, ...(a.values || [])) && touch(t, a.name, () => {
      const [on, off] = a.values || [];
      if (off === undefined) t.hasAttribute(a.name) ? t.removeAttribute(a.name) : t.setAttribute(a.name, on == null ? "" : on);
      else t.setAttribute(a.name, t.getAttribute(a.name) === on ? off : on);
    })),
    show: each((t, a) => visibly(t, a, true)),
    hide: each((t, a) => visibly(t, a, false)),
    remove: each((t) => removeEl(t)),
    toggle: each((t, a) => visibly(t, a, !shown(t))),
    transition: each((t, a) => animate(t, a.transition, a.time)),
    focus: (el, a) => { const t = targets(el, a.to)[0]; if (t) t.focus(); },
    focus_first: (el, a) => { const t = targets(el, a.to)[0], f = t && first(t); if (f) f.focus(); },
    push_focus: (el, a) => { const t = a.to ? targets(el, a.to)[0] : document.activeElement; if (t) focusStack.push(t); },
    pop_focus: () => { const t = focusStack.pop(); if (t && t.isConnected) t.focus(); },
    dispatch: each((t, a) => t.dispatchEvent(new CustomEvent(a.event, { bubbles: a.bubbles !== false, detail: a.detail }))),
    exec: each((t, a, e) => {
      let ops;
      try { ops = JSON.parse(t.getAttribute(a.attr) || "[]"); } catch (_) {}
      if (Array.isArray(ops)) run(t, ops, e);
      else warn("bad JS commands in " + a.attr);
    }),
    copy: (el, a) => {
      const t = targets(el, a.to)[0];
      if (t) copy(isField(t) ? t.value : t.textContent.trim(), el);
    },
    copy_text: (el, a) => copy(String(a.text), el),
    scroll_to: (el, a) => { const t = targets(el, a.to)[0]; if (t) t.scrollIntoView({ block: "nearest", behavior: "smooth" }); },
    set_text: (el, a) => {
      const v = arg(el, a.text); // a read (ui.LoadError) is made once
      targets(el, a.to).forEach((t) => touch(t, TEXT, () => { t.textContent = v == null ? "" : String(v); }));
    },
    set_value: (el, a) => {
      // a read is made once, before any target changes: copying a field into
      // itself, or into several, reads what it held
      const v = arg(el, a.value);
      targets(el, a.to).forEach((t) => { if (isField(t)) setField(t, v); });
    },
    state_set: (el, a, e) => { if (!redismiss(a, e)) swrite(a, a.v); },
    state_toggle: (el, a, e) => { if (!redismiss(a, e)) swrite(a, !sread(a)); },
    state_inc: (el, a) => swrite(a, (+sread(a) || 0) + (a.by || 0)),
    // A reply arriving while a navigation leaves the page answers an event of
    // the page being left: its URL edit is not the visitor's next move.
    patch: (el, a) => {
      const href = String(a.href);
      if (nav && !nav.patch && httpURL(href)) return;
      move(href, true, null, !!a.replace);
    },
    // reload renders the page again at its URL: a patch of it in place of
    // the history entry, scroll and focus kept (go, reload)
    reload: (el, a) => { a.sel ? reloadRegion(String(a.sel)) : move(location.href, true, null, true, true); },
    close: (el) => closeFrom(el),
    // open opens a component (ui.JS.Call(component)): its token, and the
    // props the browser reads, read now, go over the socket to the
    // session ("h"), which mounts it and renders it into the overlay host,
    // or over HTTP to the page's URL, which answers its markup. It is a
    // push in all else: its predictions, Busy, Before and the hooks; it
    // succeeds once the component is on screen.
    open: (el, a, e) => {
      if (a.before) return beforePush(el, a, e, "open");
      if (a.vkGo) a.vkGo();
      const recs = rec ? rec.splice(0) : [], marks = rec && rec.busy ? rec.busy.splice(0) : [];
      const reads = {};
      for (const k of Object.keys(a.reads || {})) reads[k] = arg(el, a.reads[k]);
      const f = document.activeElement;
      const opening = { key: a.key || "v" + (++callSeq).toString(36) + Math.random().toString(36).slice(2, 7), trigger: f && f !== document.body ? f : el, opener: el, closed: a.closed, into: a.into };
      if (!a.h) return openHTTP(el, a, recs, marks, opening, reads);
      if (!live) return warn("a Call of a component needs a live page");
      if (!joined) return settle(track(el, a, recs, 0, marks), true, null, "not connected");
      flush();
      const id = send({ type: "event", target: a.h, event: "vkcall", value: a.t, data: { key: opening.key, reads } }, el, null);
      if (!id) return marks.forEach(unbusy);
      track(el, a, recs, id, marks);
      preds.get(id).opening = opening;
      if (rec) rec.sent = id;
    },
    // replace: a server push taking the current entry's place (a host result's navigate)
    navigate: (el, a) => { move(String(a.href), false, null, !!a.replace); },
    // push sends an event to a handler as data-vk-on-<event> would.
    // Its predictions are what the chain changed since its last push.
    // push calls a handler: on the live instance over the page's socket
    // ("h"), or a method on a fresh copy of the page over HTTP ("m": a
    // page that isn't live, or a read). Its arguments are read now; its
    // result goes into its targets when the reply comes (settle).
    push: (el, a, e) => {
      if (a.before) return beforePush(el, a, e);
      if (a.vkGo) a.vkGo();
      const recs = rec ? rec.splice(0) : [], fx = takeFx(), args = a.args && fireVal(el, a.args, true);
      if (args === unread || rec && rec.unread) { // a fire-time operand with nothing to read: not sent
        if (rec) rec.unread = false;
        warn("a handler read a keyed range's item it can't find (its program not loaded, or the row gone): the push isn't sent");
        return settle(track(el, a, recs, 0, rec && rec.busy && rec.busy.splice(0)), true, null, "its item is gone");
      }
      if (a.m) return pushHTTP(el, a, e, recs, rec && rec.busy ? rec.busy.splice(0) : [], fx, args);
      if (!a.h) return; // rendered without a session, and no method to call over HTTP
      if (!live) return warn("a push command needs a live page");
      if (!joined && !fx.length) return settle(track(el, a, recs, 0, rec && rec.busy && rec.busy.splice(0)), true, null, "not connected"); // not sent: it fails at once
      const type = a.event || (e ? e.type : "push");
      const msg = { type: "event", target: a.h, event: type };
      if (e && typeof e.key === "string") msg.key = e.key;
      if (a.args) msg.args = args.map((v) => arg(el, v));
      else {
        const v = "value" in a ? a.value : el && valueOf(el);
        if (v !== undefined && v !== null) msg.value = typeof v === "string" ? v : JSON.stringify(v);
      }
      const form = type === "submit" || a.form ? (e && e.target && e.target.closest && formAt(e.target)) || (el && formAt(el)) : null;
      if (form && type === "submit" && form.hasAttribute("data-vk-form") && (form.getAttribute("data-vk-submit") || "prevent") === "prevent" &&
        [...busy.values()].some((b) => b.form === form)) return; // a struct form's submit in flight: this one is dropped
      if (form) msg.form = formOf(form, type === "submit" && e && e.submitter);
      const marks = rec && rec.busy ? rec.busy.splice(0) : [];
      if (!joined) { // an optimistic push waits for the connection, its effects shown
        const id = track(el, a, recs, 0, marks), p = preds.get(id);
        p.queued = true;
        layer(p, fx);
        waiting.push(() => sendQueued(id, msg, el, type === "submit" ? form : null));
        return;
      }
      flush();
      const id = send(msg, el, type === "submit" ? form : null);
      if (id) {
        track(el, a, recs, id, marks);
        claim(id, el, a);
        layer(preds.get(id), fx);
        if (rec) rec.sent = id;
      } else marks.forEach(unbusy);
    },
  };

  // beforePush runs a push's Before chain (a.before), then the push, over the
  // socket or HTTP alike, when the chain gets to its end: a chain that stops
  // (a declined confirm, an if not taken) sends nothing and runs none of the
  // push's hooks, and the Busy marks waiting for the push are taken off.
  // Its changes are the push's predictions, as the steps before a push are.
  function beforePush(el, a, e, name = "push") {
    const { before: ops, ...rest } = a, r = rec;
    let went = false, done = false;
    const stopped = () => {
      if (done) return;
      done = true;
      if (!went && r && r.busy) r.busy.splice(0).forEach(unbusy);
      if (!went && r) { // the push they predicted for isn't sent
        const gone = (r.skipped || []).splice(0).concat(r.filter((o) => o.removed));
        for (let i = gone.length; i--;) undo(gone[i]);
        for (let i = r.length; i--;) if (r[i].removed) r.splice(i, 1);
      }
    };
    rest.vkGo = () => { went = true; };
    const open = ops.reduce((n, o) => n + (o[0] === "if") - (o[0] === "end"), 0);
    const tail = [[name, rest]];
    for (let i = 0; i < open; i++) tail.push(["end", {}]);
    tail.push(["vk_stopped", { fn: stopped }]);
    if (run(el, ops.concat(tail), e) === false) stopped();
  }

  // Calls (ui.JS.Call(component)): an opened component is a <dialog> with
  // data-vk-call naming it, the root of its presentation, in the overlay
  // host (#vk-overlays, the document shell's, or one made here) — on a live
  // page teleported there by the session's render, which renders it until
  // it closes; on a page that isn't live put there from the reply. It shows
  // modal (Escape, its cancel, closes the top one), and closing it — its
  // close button, JS.Close, Escape, the server's ui.Close, the page leaving
  // — destroys it: on a live page the session drops the instance (the
  // dialog's vkclose handler), on one that isn't the markup goes. Then the
  // focus goes back to what had it when it opened, and its Closed hooks run
  // where the Call ran.
  const frames = new Map(); // key → { key, el, trigger, opener, closed, done }
  let callSeq = 0;
  function overlays() {
    let h = document.getElementById("vk-overlays");
    if (!h) {
      h = document.createElement("div");
      h.setAttribute("id", "vk-overlays");
      h.setAttribute("data-vk-overlays", "");
      foreign.add(h);
      document.body.appendChild(h);
    }
    return h;
  }
  // opened shows the component an open opened, once its markup is in.
  function opened(o) {
    const el = document.querySelector('[data-vk-call="' + cssEscape(o.key) + '"]');
    if (!el || frames.has(o.key) && frames.get(o.key).el === el) return; // a key's second Call: the same one, its props new
    o.el = el;
    o.kind = el.getAttribute("data-vk-present") || "modal";
    frames.set(o.key, o);
    if (el.tagName === "DIALOG" && !el.open) {
      try {
        if (o.kind === "modal" && typeof el.showModal === "function") el.showModal();
        else if (o.kind === "popover" && typeof el.show === "function") el.show();
        else el.setAttribute("open", "");
      } catch (_) { el.setAttribute("open", ""); }
    }
    if (o.kind === "popover") anchor(el, o.opener);
    const ms = +el.getAttribute("data-vk-timeout");
    if (o.kind === "toast" && ms > 0) setTimeout(() => { if (el.isConnected) closeFrame(el); }, ms);
    el.addEventListener("cancel", (e) => { e.preventDefault(); closeFrame(el); });
    el.addEventListener("close", () => { if (!o.done) closeFrame(el); });
  }
  // anchor puts a popover by the element that opened it, inside the window.
  function anchor(d, by) {
    if (!by || !by.getBoundingClientRect || !d.style) return;
    const r = by.getBoundingClientRect(), w = d.offsetWidth || 0, h = d.offsetHeight || 0;
    const top = r.bottom + 4 + h > window.innerHeight ? Math.max(8, r.top - h - 4) : r.bottom + 4;
    d.style.top = top + "px";
    d.style.left = Math.max(8, Math.min(r.left, window.innerWidth - w - 8)) + "px";
  }
  // A popover closes on Escape and on a press elsewhere; a modal over it
  // takes Escape first.
  const popovers = () => [...frames.values()].filter((o) => o.kind === "popover" && !o.done);
  document.addEventListener("keydown", (e) => {
    if (e.key !== "Escape") return;
    let modal = false;
    try { modal = !!document.querySelector("dialog:modal"); } catch (_) {}
    const p = popovers().pop();
    if (p && !modal) closeFrame(p.el);
  });
  document.addEventListener("pointerdown", (e) => {
    for (const o of popovers()) if (!inside(o.el, e.target) && !(o.opener && o.opener.contains(e.target))) closeFrame(o.el);
  }, true);
  // styled reports whether a confirm asks in a ConfirmBox: the page has an
  // overlay host, the step doesn't want the browser's, and nothing needs
  // the answer at once — a submit, a link, a form's button, an element whose
  // event the server takes too.
  function styled(el, a, e) {
    if (a.native || !document.getElementById("vk-overlays") || typeof Promise !== "function") return false;
    if (!e || !el) return true; // commands the server pushed: nothing waits
    if (e.type === "submit" || el.tagName === "A") return false;
    if (el.tagName === "BUTTON" && el.form && el.getAttribute("type") !== "button") return false;
    return !el.hasAttribute("data-vk-on-" + e.type);
  }
  // askConfirm asks a.msg in a ConfirmBox — a modal dialog in the overlay
  // host, its words a.yes and a.no — and resolves to the answer.
  function askConfirm(a) {
    return new Promise((resolve) => {
      const prev = document.activeElement, d = document.createElement("dialog");
      d.setAttribute("class", "vk-dialog vk-dialog--sm vk-confirm");
      d.setAttribute("data-vk-confirm", "");
      const el = (tag, cls, text) => {
        const n = document.createElement(tag);
        if (cls) n.setAttribute("class", cls);
        if (text != null) n.textContent = text;
        return n;
      };
      const body = el("div", "vk-dialog__body"), foot = el("div", "vk-dialog__footer");
      body.appendChild(el("p", "", String(a.msg)));
      const no = el("button", "vk-btn", a.no || "Cancel"), yes = el("button", "vk-btn vk-btn--primary", a.yes || "OK");
      no.setAttribute("type", "button");
      yes.setAttribute("type", "button");
      no.setAttribute("data-vk-no", "");
      yes.setAttribute("data-vk-yes", "");
      foot.appendChild(no);
      foot.appendChild(yes);
      d.appendChild(body);
      d.appendChild(foot);
      let done = false;
      const end = (answer) => {
        if (done) return;
        done = true;
        if (d.open && typeof d.close === "function") d.close();
        quiet(() => d.remove());
        if (prev && prev.isConnected && prev.focus) try { prev.focus({ preventScroll: true }); } catch (_) {}
        resolve(answer);
      };
      no.addEventListener("click", () => end(false));
      yes.addEventListener("click", () => end(true));
      d.addEventListener("cancel", (ev) => { ev.preventDefault(); end(false); });
      quiet(() => overlays().appendChild(d));
      try { if (typeof d.showModal === "function") d.showModal(); else d.setAttribute("open", ""); } catch (_) { d.setAttribute("open", ""); }
      if (yes.focus) yes.focus();
    });
  }
  // closeFrom closes the opened component el is in (or, outside one, the
  // <dialog> around it).
  function closeFrom(el) {
    const f = el && (up(el, "[data-vk-call]") || up(el, "dialog"));
    if (!f) return;
    if (f.hasAttribute("data-vk-call")) closeFrame(f);
    else if (f.open && typeof f.close === "function") f.close();
  }
  function closeFrame(el) {
    const o = frames.get(el.getAttribute("data-vk-call"));
    if (o && o.done) return;
    if (o) o.done = true;
    const server = el.hasAttribute("data-vk-on-vkclose");
    if (el.tagName === "DIALOG" && el.open) el.close();
    if (server) el.dispatchEvent(new CustomEvent("vkclose", { bubbles: true }));
    else quiet(() => el.remove());
    if (!o) return;
    if (o.kind !== "toast") focusBack(o);
    if (!server) gone();
  }
  // focusBack gives the focus back to what had it when the component opened.
  function focusBack(o) {
    const f = document.activeElement;
    if (o.trigger && o.trigger.isConnected && (!f || f === document.body || o.el.contains(f) || !f.isConnected)) {
      try { o.trigger.focus({ preventScroll: true }); } catch (_) {}
    }
  }
  // gone ends the opened components the page no longer shows — closed here,
  // or by the server — running their Closed hooks.
  function gone() {
    for (const [k, o] of Array.from(frames)) {
      if (o.el.isConnected) continue;
      frames.delete(k);
      if (!o.done && o.kind !== "toast") focusBack(o);
      o.done = true;
      if (o.closed) run(o.opener && o.opener.isConnected ? o.opener : document.body, o.closed, null, []);
    }
  }
  document.addEventListener("vk:patched", gone);
  // openHTTP opens a component on a page that isn't live: a POST of the
  // page's URL with Vk-Call, the step's token, carrying the CSRF token; the
  // page answers the component's markup ({"html"}), which goes in the
  // overlay host, or {"error"} — with the frame's error state when its
  // Mount failed, and its OnError's commands in "run".
  function openHTTP(el, a, recs, marks, opening, reads) {
    const u = httpURL(location.href);
    if (!u) return marks.forEach(unbusy);
    u.hash = "";
    const id = track(el, a, recs, 0, marks), p = preds.get(id);
    p.opening = opening;
    if (rec) rec.sent = id;
    const ctl = typeof AbortController === "function" ? new AbortController() : null;
    p.timer = setTimeout(() => { if (ctl) ctl.abort(); settle(id, true, null, "no reply in time"); }, a.timeout || 10000);
    const body = new URLSearchParams();
    body.set("_vk_key", opening.key);
    body.set("_vk_reads", JSON.stringify(reads));
    const headers = { "Vk-Call": a.t };
    if (a.csrf) headers["X-CSRF-Token"] = a.csrf;
    else frameworkCSRF(headers);
    fetch(u.href, { method: "POST", body, headers, credentials: "same-origin", signal: ctl ? ctl.signal : undefined })
      .then((res) => res.json().catch(() => ({})).then((b) => ({ res, b }))).then(({ res, b }) => {
        if (!preds.has(id)) return; // timed out
        if (b.redirect) {
          settle(id, false);
          return go(String(b.redirect)).catch(() => {});
        }
        if (typeof b.html === "string") {
          const host = opening.into && document.querySelector(opening.into) || overlays();
          const was = frames.get(opening.key);
          if (opening.into) for (const c of Array.from(host.querySelectorAll("[data-vk-call]"))) if (!was || c !== was.el) closeFrame(c); // a region shows one
          quiet(() => {
            listenIn(b.html);
            const f = fragment(b.html);
            if (was && was.el.isConnected) { // a key's second Call: the same one, its markup new
              const n = f.firstElementChild;
              if (n) { was.el.innerHTML = n.innerHTML; for (const at of Array.from(n.attributes)) was.el.setAttribute(at.name, at.value); }
            } else host.appendChild(f);
          });
          bindIn(host, b.html);
        }
        if (Array.isArray(b.run)) run(el && el.isConnected ? el : document.body, b.run, null, []);
        if (!res.ok || b.error) return settle(id, true, null, b.error && b.error.message || "the page answered " + res.status);
        settle(id, false);
      }, (err) => settle(id, true, null, err && err.name === "AbortError" ? "no reply in time" : String(err && err.message || err)));
  }

  // Navigation: a link marked data-vk-link, a patch, navigate or reload command, and
  // the back and forward buttons move a live page over its connection; the
  // reply is applied as any patch, then the address, scroll and focus
  // follow. What can't go that way — no connection, another origin, a URL
  // that isn't a page, a failure — is an ordinary page load. A patch stays
  // on the page (its history entries share the page's id); a navigate
  // makes a new one. Only http and https URLs are followed or loaded,
  // whoever names them (a link, a command, a redirect from the server): a
  // javascript:, data: or other URL is refused, as it would run in the
  // page or leave the browser.
  let nav = null, here = location.pathname + location.search, saving = 0;
  const newPage = () => Math.random().toString(36).slice(2);
  let pageID = newPage();
  // pushHTTP calls a push's method over HTTP, on the page's own URL: a
  // GET for a read (a.read), else a POST carrying the CSRF token, with
  // Vk-Push, the method's reference the page rendered, and the arguments,
  // read now, in _vk_args (the enclosing form's fields in _vk_form when a
  // struct takes them). The page answers the result ({"options"},
  // {"html"}, {"value"}, {"fields"}, {"js"}, or {}), {"redirect"} (a guard
  // sending the visitor elsewhere) or {"error"}.
  function pushHTTP(el, a, e, recs, marks, fx, fired) {
    const u = httpURL(location.href);
    if (!u) return marks.forEach(unbusy);
    u.hash = "";
    const read = (fired || a.args || []).map((v) => arg(el, v)), args = JSON.stringify(read);
    const f = a.form ? (e && e.target && e.target.closest && formAt(e.target)) || (el && formAt(el)) : null;
    const form = f ? JSON.stringify(formOf(f)) : "";
    const id = track(el, a, recs, 0, marks);
    claim(id, el, a);
    if (rec) rec.sent = id;
    const ctl = typeof AbortController === "function" ? new AbortController() : null;
    const p = preds.get(id);
    if (p) p.http = true;
    layer(p, fx || []);
    if (p) p.timer = setTimeout(() => { if (ctl) ctl.abort(); settle(id, true, null, "no reply in time"); }, a.timeout || 10000);
    const init = { credentials: "same-origin", signal: ctl ? ctl.signal : undefined, headers: { "Vk-Push": a.m } };
    const carry = syncCarry(), states = carry ? JSON.stringify(carry) : "";
    if (a.sv) { // a server function's: its inputs as form data, by name
      init.method = "POST";
      init.body = serverBody(a.sv, read, f);
      if (a.csrf) init.headers["X-CSRF-Token"] = a.csrf;
      else frameworkCSRF(init.headers);
    } else if (a.read) {
      u.searchParams.set("_vk_args", args);
      if (form) u.searchParams.set("_vk_form", form);
      if (states) u.searchParams.set("_vk_states", states);
    } else {
      const body = new URLSearchParams();
      body.set("_vk_args", args);
      if (form) body.set("_vk_form", form);
      if (states) body.set("_vk_states", states);
      init.method = "POST";
      init.body = body;
      if (a.csrf) init.headers["X-CSRF-Token"] = a.csrf;
      else frameworkCSRF(init.headers);
    }
    fetch(u.href, init).then((res) => res.json().catch(() => ({})).then((body) => ({ res, body }))).then(({ res, body }) => {
      if (body.redirect) {
        settle(id, false);
        return go(String(body.redirect)).catch(() => {});
      }
      if (!res.ok || body.error) return settle(id, true, null, body.error && body.error.message || "the page answered " + res.status);
      if (body.states) adoptPushStates(body.states);
      settle(id, false, body);
    }, (err) => settle(id, true, null, err && err.name === "AbortError" ? "no reply in time" : String(err && err.message || err)));
  }

  // serverBody is a server function's inputs as form data: each argument
  // by its input's name (a struct's fields by theirs), then the enclosing
  // form's fields when its struct comes from them.
  function serverBody(names, args, form) {
    const body = new URLSearchParams();
    const put = (k, v) => {
      if (v === undefined || v === null) return;
      if (Array.isArray(v)) return v.forEach((x) => put(k, x));
      body.append(k, typeof v === "object" ? JSON.stringify(v) : String(v));
    };
    args.forEach((v, i) => {
      if (v !== null && typeof v === "object" && !Array.isArray(v)) for (const k in v) put(k, v[k]);
      else put(names[i], v);
    });
    if (form) for (const [k, vs] of Object.entries(formOf(form))) vs.forEach((v) => body.append(k, v));
    return body;
  }
  // A form posting to a server function (<form method="post"
  // action={fn}>, ui.ServerAction) works with no script: the browser posts
  // it and the server answers a 303 back to the page. With the runtime the
  // same fields go by fetch, and the page is loaded again in place, unless
  // the form's own submit handler took the event.
  document.addEventListener("submit", (e) => {
    const form = e.target;
    if (e.defaultPrevented || !form || form.tagName !== "FORM") return;
    const u = httpURL(form.getAttribute("action") || "");
    const ref = u && u.origin === location.origin && u.searchParams.get("_vk_server");
    if (!ref) return;
    e.preventDefault();
    if (form.getAttribute("aria-busy") === "true") return; // its post in flight
    form.setAttribute("aria-busy", "true");
    form.removeAttribute("data-vk-failed");
    u.searchParams.delete("_vk_server");
    u.hash = "";
    const body = new URLSearchParams();
    for (const [k, vs] of Object.entries(formOf(form, e.submitter))) vs.forEach((v) => body.append(k, v));
    fetch(u.href, { method: "POST", body, credentials: "same-origin", cache: "no-store", headers: frameworkCSRF({ "Vk-Push": ref }) })
      .then((res) => res.json().catch(() => ({})).then((b) => ({ res, b })))
      .then(({ res, b }) => {
        form.removeAttribute("aria-busy");
        if (b.redirect) return go(String(b.redirect)).catch(() => {});
        if (!res.ok || b.error) {
          form.setAttribute("data-vk-failed", "");
          const msg = b.error && b.error.message || "the server answered " + res.status;
          form.dispatchEvent(new CustomEvent("vk:error", { bubbles: true, detail: { error: msg, fn: "server" } }));
          return fail(msg);
        }
        form.dispatchEvent(new CustomEvent("vk:served", { bubbles: true, detail: b }));
        move(location.href, true, null, true, true);
      }, (err) => {
        form.removeAttribute("aria-busy");
        form.setAttribute("data-vk-failed", "");
        fail("live: a server function: " + (err && err.message || err));
      });
  });

  // setOptions puts list — {value, label}, or {group, options} for an
  // <optgroup> — in sel: a leading option whose value is "" (a placeholder)
  // stays, the value stays when it is still offered, else it is cleared,
  // and sel fires change. Unless always, a list sel already shows changes
  // nothing.
  function setOptions(sel, list, always) {
    const lead = sel.firstElementChild;
    const keep = lead && lead.tagName === "OPTION" && lead.value === "" ? lead : null;
    const shown = (nodes) => JSON.stringify(nodes.map((n) => n.tagName === "OPTGROUP" ? [n.label, Array.from(n.children, (o) => [o.value, o.text])] : [n.value, n.text]));
    const want = JSON.stringify(list.map((o) => o.group !== undefined ? [String(o.group), (o.options || []).map((x) => [String(x.value || ""), String(x.label || "")])] : [String(o.value || ""), String(o.label || "")]));
    if (!always && shown(Array.from(sel.children).filter((n) => n !== keep)) === want) return false;
    const before = Array.from(sel.selectedOptions, (o) => o.value);
    const option = (o) => {
      const opt = document.createElement("option");
      opt.value = String(o.value || "");
      opt.textContent = String(o.label || "");
      return opt;
    };
    for (const n of Array.from(sel.children)) if (n !== keep) n.remove();
    for (const o of list) {
      if (o.group === undefined) { sel.append(option(o)); continue; }
      const g = document.createElement("optgroup");
      g.label = String(o.group);
      for (const x of o.options || []) g.append(option(x));
      sel.append(g);
    }
    let any = false;
    for (const o of sel.options) if ((o.selected = before.includes(o.value) && (o.value !== "" || o === keep))) any = true;
    if (!any && !sel.multiple) sel.selectedIndex = keep ? 0 : -1;
    sel.dispatchEvent(new Event("change", { bubbles: true }));
    return true;
  }

  // httpURL is href resolved against the page, when it is http or https.
  function httpURL(href) {
    let u;
    try { u = new URL(String(href), location.href); } catch (_) { return null; }
    return u.protocol === "http:" || u.protocol === "https:" ? u : null;
  }
  function load(href, replace) {
    unpreview();
    const u = httpURL(href);
    if (!u) return fail("live: refused to load a URL that isn't http or https");
    if (hostOpts && hostOpts.visit && u.origin === location.origin) return hostOpts.visit(u.href, { replace: !!replace });
    if (u.hash && u.href === location.href) return location.reload(); // assigning it would only scroll to the #hash
    replace ? location.replace(u.href) : location.assign(u.href);
  }
  const save = () => history.replaceState({ ...history.state, x: scrollX, y: scrollY }, "");

  // Snapshots: the page a navigation leaves in place is kept as it looks
  // (its body's markup, title and scroll), by URL, the last 10. Going back
  // or forward to one shows it at once, data-vk-preview on <html>, while
  // the server renders the page; the render morphs in over it as any
  // navigation's does. <html data-vk-snapshots> shows them on every
  // navigation; data-vk-no-snapshot on <html> or <body> keeps none. A page
  // with a stream isn't kept: its rows are the runtime's, by batch, and a
  // copy of them would be taken for the server's. The preview is only
  // what the visitor sees first: the connection, its token and the
  // navigation go on as they would without it.
  const shots = new Map();
  const noShots = () => document.documentElement.hasAttribute("data-vk-no-snapshot") || document.body.hasAttribute("data-vk-no-snapshot");
  function keepShot() {
    if (!document.body || noShots() || document.documentElement.hasAttribute("data-vk-preview") || document.body.querySelector("[data-vk-stream]")) return;
    const b = base(), c = b.cloneNode(true), from = Array.from(b.childNodes), to = Array.from(c.childNodes);
    from.forEach((n, i) => { if (foreign.has(n)) to[i].remove(); }); // what the page's scripts and the runtime put in the body (the overlay host) aren't the page's
    for (const x of Array.from(c.querySelectorAll("[data-vk-overlays]"))) x.remove();
    for (const x of Array.from(c.querySelectorAll("[data-vk-once]"))) { x.textContent = ""; x.setAttribute("data-vk-once", ""); } // a value shown once isn't kept past the page
    const html = c.innerHTML;
    shots.delete(here);
    if (html.length > 1 << 20) return; // a page that large isn't worth holding
    shots.set(here, { html, title: document.title, x: scrollX, y: scrollY });
    if (shots.size > 10) shots.delete(shots.keys().next().value);
  }
  // shotFor is the snapshot a navigation to at shows, or null.
  function shotFor(at, patch, pop, reload) {
    if (patch || reload || at === here || !(pop || document.documentElement.hasAttribute("data-vk-snapshots")) || noShots()) return null;
    const s = shots.get(at);
    if (!s) return null;
    shots.delete(at);
    shots.set(at, s);
    return s;
  }
  function showShot(s, pop) {
    if (!s) return;
    try { toPage(() => page(s.html)); } catch (_) { return; } // the navigation goes on; it just has nothing to show first
    document.title = s.title;
    document.documentElement.setAttribute("data-vk-preview", "");
    if (pop && typeof scrollTo === "function") scrollTo(pop.y != null ? pop.x || 0 : s.x, pop.y != null ? pop.y : s.y);
  }
  function unpreview() { document.documentElement.removeAttribute("data-vk-preview"); }
  // A form in a snapshot is the page as it was, its fields and tokens a
  // render the server no longer has: a submit while it shows is dropped,
  // the fresh render a moment away.
  window.addEventListener("submit", (e) => {
    if (!document.documentElement.hasAttribute("data-vk-preview")) return;
    e.preventDefault();
    e.stopImmediatePropagation();
  }, true);

  // go moves the page to href; pop is the history state back or forward
  // brought, the address being href already; replace takes the place of
  // the current entry instead of adding one; reload (a patch of href, the
  // page's own URL) renders the page again, keeping the entry's state and
  // not scrolling to a #hash. It returns a promise settled
  // when the move is applied: rejected for a refused URL or when another
  // move takes its place; a page load leaves it unsettled.
  function go(href, patch, pop, replace, reload) {
    const u = httpURL(href);
    if (!u) {
      const msg = "live: refused to load a URL that isn't http or https";
      fail(msg);
      return Promise.reject(new Error(msg));
    }
    const at = u.pathname + u.search, again = !!(pop || replace);
    if (hostOpts && hostOpts.visit && u.origin === location.origin) {
      if (!patch && at !== here && !leaving && !confirmLeave()) {
        return Promise.reject(Object.assign(new Error("live: the visitor stayed, the form's changes not saved"), { name: "AbortError" }));
      }
      hostOpts.visit(u.href, { replace: !!replace, patch: !!patch });
      return Promise.resolve({ url: u.href, patch: !!patch });
    }
    if (!pop && !patch && at !== here && !leaving && !confirmLeave()) {
      return Promise.reject(Object.assign(new Error("live: the visitor stayed, the form's changes not saved"), { name: "AbortError" }));
    }
    if (!pop && !reload && at === here && u.hash) {
      replace ? location.replace(u.href) : location.hash = u.hash;
      return Promise.resolve({ url: u.href, patch: true });
    }
    if (u.origin !== location.origin || (live ? !joined : !build)) {
      load(u.href, again);
      return new Promise(() => {});
    }
    manual();
    stopParts();
    keepShot();
    const shot = shotFor(at, patch, pop, reload);
    if (!live) {
      const p = fetchGo(u, at, patch, pop, replace, reload);
      showShot(shot, pop); // once the entry's scroll is saved
      return p;
    }
    if (!pop) save();
    flush();
    supersede();
    showShot(shot, pop);
    return new Promise((resolve, reject) => {
      nav = { ref: ++ref, href: u.href, patch, pop, replace, reload, resolve, reject, timer: setTimeout(() => load(u.href, again), 10000) };
      document.documentElement.setAttribute("data-vk-navigating", at); // where to, for the development toolbar
      ws.send(JSON.stringify({ type: "navigate", ref: nav.ref, url: at, patch: patch || undefined }));
    });
  }

  // Over HTTP: a page that isn't live fetches the URL with Vk-Navigate (its
  // build) and patches the body in place with the reply, the route having
  // run as for a page load (nav.go). Its head is merged, scroll and focus
  // follow as over a connection, and a live page reached so joins, the
  // session its render parked adopted. What can't be patched loads: a
  // reply naming another build or root layout, one that isn't a page (a
  // redirect elsewhere, a file, JSON), a page whose body runs scripts of
  // its own, a route asking for it (web.FullLoad), no reply in 10s, a
  // network failure. Another move aborts the one in flight.
  function fetched(href, ahead, fresh) {
    const ctl = typeof AbortController === "function" ? new AbortController() : null;
    const headers = { "Vk-Navigate": build };
    if (document.querySelector('style[data-vk-app], link[rel="stylesheet"][href*="/_vuka/app.css"]')) headers["Vk-Styled"] = "1"; // the reply leaves the stylesheet out (href*=: matches under a mount prefix too)
    if (ahead) headers.Purpose = "prefetch"; // the server parks a live page's session as long as the runtime keeps the reply
    const p = fetch(href, { headers, credentials: "same-origin", cache: fresh ? "no-cache" : undefined, signal: ctl ? ctl.signal : undefined }).then(reply);
    p.abort = () => { if (ctl) ctl.abort(); };
    return p;
  }

  function reply(res) { return res.text().then((html) => ({ res, html })); }

  // Parts (ui.Part, ui.Suspense): a page that isn't live is sent whole,
  // each deferred part's fallback between the comments <!--vk-part:id-->
  // and <!--/vk-part:id-->. Once it has loaded (its load event), or been
  // navigated to over HTTP, the runtime asks for its parts — a GET of its URL with Vk-Parts
  // naming them, the route running again — and moves each in as it
  // arrives: a <template data-vk-part="id"> ended by <!--vk-parts:id-->.
  // The page's token (the script's data-vk-parts, a navigation reply's
  // Vk-Parts-Token) names the parts its own request started, parked on
  // the server; without it, or once the server has dropped them, the
  // server renders the page again for them.
  // A reply that isn't the parts (an error page, a redirect to sign in), a
  // network failure or a part the reply lacks shows the part failed.
  // Leaving the page stops them.
  let partsIn = null; // the page's parts, still arriving
  const partFailed = '<span role="alert">This part couldn&#39;t load.</span>';
  function partIDs() {
    const ids = [];
    if (!base()) return ids;
    const w = document.createTreeWalker(base(), 128); // comments
    let n;
    while ((n = w.nextNode())) if (n.data.startsWith("vk-part:")) ids.push(n.data.slice(8));
    return ids;
  }
  function loadParts(tok) {
    stopParts();
    const ids = partIDs();
    if (!ids.length || typeof fetch !== "function") return;
    const ctl = typeof AbortController === "function" ? new AbortController() : null;
    const r = partsIn = { ctl, rd: null, left: new Set(ids) };
    const place = (id, html) => { if (partsIn !== r) return; r.left.delete(id); placePart(id, html); };
    const failRest = () => {
      if (partsIn !== r) return;
      for (const id of Array.from(r.left)) place(id, partFailed);
      partsIn = null;
    };
    const open = '<template data-vk-part="';
    let buf = "";
    const drain = () => {
      for (;;) {
        const i = buf.indexOf(open), j = i < 0 ? -1 : buf.indexOf('">', i);
        if (j < 0) return;
        const id = buf.slice(i + open.length, j), end = "</template><!--vk-parts:" + id + "-->", k = buf.indexOf(end, j);
        if (k < 0) return;
        const html = buf.slice(j + 2, k);
        buf = buf.slice(k + end.length);
        place(id, html);
      }
    };
    fetch(location.pathname + location.search, { headers: tok ? { "Vk-Parts": ids.join(" "), "Vk-Parts-Token": tok } : { "Vk-Parts": ids.join(" ") }, credentials: "same-origin", cache: "no-store", signal: ctl ? ctl.signal : undefined }).then((res) => {
      if (partsIn !== r) return;
      if (res.status !== 200 || !res.headers.get("Vk-Parts")) return failRest();
      if (!res.body || !res.body.getReader || typeof TextDecoder !== "function") return res.text().then((t) => { buf = t; drain(); failRest(); });
      const rd = r.rd = res.body.getReader(), dec = new TextDecoder();
      const step = () => rd.read().then(({ done, value }) => {
        if (partsIn !== r) return;
        if (value) buf += dec.decode(value, { stream: true });
        if (done) buf += dec.decode();
        drain();
        return done ? failRest() : step();
      });
      return step();
    }).catch((err) => { if (!(err && err.name === "AbortError")) failRest(); });
  }
  function stopParts() {
    const r = partsIn;
    partsIn = null;
    if (!r) return;
    if (r.ctl) r.ctl.abort();
    if (r.rd) r.rd.cancel().catch(() => {});
  }
  window.addEventListener("pagehide", stopParts);
  window.addEventListener("pageshow", (e) => { if (e.persisted) loadParts(null); }); // the token was spent, or has expired
  // placePart moves a part into the place its comments hold for it.
  function placePart(id, html) { return quiet(() => placePartIn(id, html)); }
  function placePartIn(id, html) {
    const w = document.createTreeWalker(base(), 128); // comments
    let s = null, n, x;
    while ((n = w.nextNode())) if (n.data === "vk-part:" + id) { s = n; break; }
    if (!s) return;
    const p = s.parentNode;
    for (n = s.nextSibling; n && !(n.nodeType === 8 && n.data === "/vk-part:" + id); n = x) { x = n.nextSibling; p.removeChild(n); }
    listenIn(html);
    p.insertBefore(fragment(html), s);
    p.removeChild(s);
    if (n) p.removeChild(n);
    bindIn(p, html);
    emit("vk:part", { id });
  }
  function fetchGo(u, at, patch, pop, replace, reload, recover) {
    const again = !!(pop || replace);
    if (!pop) save();
    supersede();
    const key = u.href.replace(/#.*$/, "");
    return new Promise((resolve, reject) => {
      const n = nav = { href: u.href, patch, pop, replace, reload, recover, resolve, reject };
      const fail = (to, why, detail) => {
        if (nav !== n) return;
        clearTimeout(n.timer);
        nav = null;
        fullLoad(u, why, detail);
        load(to || u.href, again);
      };
      n.timer = setTimeout(() => { if (n.abort) n.abort(); fail(null, "timeout", "no reply in 10s"); }, 10000);
      document.documentElement.setAttribute("data-vk-navigating", at); // where to, for the development toolbar
      let req = reload ? null : fetchedAhead(key); // a reload asks the server again
      if (!req) {
        req = fetched(key, false, reload);
        n.abort = req.abort;
      }
      req.then((r) => {
        if (nav === n) n.patch ? landed(n, r, fail) : withTransition(() => { if (nav === n) landed(n, r, fail); });
      }, (err) => fail(null, "network", err && err.message || "the fetch failed"));
    });
  }

  // withTransition runs fn, a navigation's move to another page, inside
  // document.startViewTransition when the app opts in (data-vk-transitions
  // on <html>): the browser crossfades the old page into the new one, and
  // elements given the same CSS view-transition-name on both morph from
  // one to the other, with no script of their own. Without the API, or
  // when the visitor asks for reduced motion, fn runs now, as it always
  // has. The browser calls fn a frame later, once it has captured the old
  // page, so the socket's messages arriving meanwhile are held and
  // received after fn, in order; fn itself (the apply, then scroll and
  // focus) runs whole and synchronously in the callback.
  let transiting = null; // the socket's messages a transition holds
  function withTransition(fn) {
    if (transiting || typeof document.startViewTransition !== "function" || !document.documentElement.hasAttribute("data-vk-transitions") ||
      typeof matchMedia === "function" && matchMedia("(prefers-reduced-motion: reduce)").matches) return fn();
    transiting = [];
    let ran = false;
    const run = () => {
      if (ran) return;
      ran = true;
      const q = transiting;
      transiting = null;
      try { fn(); } finally { q.forEach(incoming); }
    };
    try { document.startViewTransition(run); } catch (_) { run(); }
  }

  // landed applies a navigation's reply over HTTP, or loads the URL.
  function landed(n, r, fail) {
    const res = r.res, h = (k) => res.headers.get(k) || "";
    const final = res.url ? httpURL(res.url) : null;
    const moved = res.redirected && final ? final.href : null; // a redirect the fetch followed
    if (final && final.origin !== location.origin) return fail(null, "another origin", "it redirected to " + final.origin);
    if (h("Vk-Reload")) return fail(moved, h("Vk-Reload"), h("Vk-Reload-Detail"));
    if (!/^text\/html/i.test(h("Content-Type")) || !h("Vk-Page")) return fail(moved, "not a page", "the reply is " + res.status + " " + (h("Content-Type") || "with no Content-Type") + (h("Vk-Page") ? "" : ", not a page the app rendered"));
    if (h("Vk-Page") !== root) return fail(moved, "another root layout", (res.status >= 400 ? "the " + res.status + " error page" : "the page") + " is under " + (h("Vk-Page") === "-" ? "no root layout" : "root layout " + h("Vk-Page")) + ", this one under " + (root === "-" ? "none" : root));
    if (n.recover && !h("Vk-Live")) return fail(moved, "not live", "the page recovering from a closed connection came back without one");
    if (moved) n.href = moved;
    toolbar = h("X-Vuka-Toolbar") || toolbar;
    for (const o of Array.from(frames.values())) closeFrame(o.el); // the page they were opened on leaves
    if (!n.patch) removed.length = 0; // another page
    try { n.patch ? page(r.html) : toPage(() => page(r.html)); } catch (err) { console.error("vuka: live: " + err.message); return fail(n.href, "patch", err.message); }
    keepRemoved([base()]);
    arrived(n, {});
    loadParts(h("Vk-Parts-Token"));
    emit("vk:patched", { ids: ["c0"] });
    const tok = h("Vk-Live");
    if (tok) { // a live page: its session waits, parked, for this join
      token = tok;
      live = true;
      connect();
    }
  }

  // fullLoad says in the console, on a page rendered in development, why a
  // navigation to u loads in full: once per cause.
  const fullLoads = new Set();
  function fullLoad(u, why, detail) {
    if (!dev || !why) return;
    const key = why + "\n" + (detail || "");
    if (fullLoads.has(key)) return;
    fullLoads.add(key);
    const line = "vuka: navigation to " + u.pathname + " loads in full (" + why + ")" + (detail ? ": " + detail : "");
    why === "build" ? console.info(line) : console.warn(line);
  }

  // supersede ends the navigation in flight: another takes its place.
  function supersede() {
    if (!nav) return;
    clearTimeout(nav.timer);
    if (nav.abort) nav.abort();
    nav.reject(Object.assign(new Error("live: another navigation took its place"), { name: "AbortError" }));
    nav = null;
  }

  // manual has the runtime restore scroll on back and forward, not the
  // browser, from the moment it moves the page in place.
  let restoring = false; // the runtime restores scroll, not the browser
  function manual() {
    restoring = true;
    try { if ("scrollRestoration" in history) history.scrollRestoration = "manual"; } catch (_) {}
  }
  window.addEventListener("pagehide", () => { try { if (restoring) history.scrollRestoration = "auto"; } catch (_) {} }); // a document loaded on the entry later
  window.addEventListener("pageshow", (e) => { if (e.persisted && restoring) manual(); });

  // move is go for the runtime's own callers, who don't wait for it.
  const move = (href, patch, pop, replace, reload) => { go(href, patch, pop, replace, reload).catch(() => {}); };
  // navigate is window.vuka.navigate: go for a script or an island,
  // opts {patch, replace}.
  const navigate = (href, opts) => go(href, !!(opts && opts.patch), null, !!(opts && opts.replace));

  // arrived follows a navigation's applied reply: the next token, the
  // address, scroll (the top, the #hash, or where the entry was) and focus
  // (a new page's [autofocus], main, or live root). A new page drops the
  // optimistic pushes of the old one still waiting, their hooks unrun.
  function arrived(n, m) {
    nav = null;
    clearTimeout(n.timer);
    document.documentElement.removeAttribute("data-vk-navigating");
    unpreview();
    if (m.token) token = m.token;
    if (typeof m.title === "string" && m.title) setTitle(m.title);
    const u = new URL(n.href);
    here = u.pathname + u.search;
    if (!n.patch) {
      preds.forEach((p) => clearTimeout(p.timer));
      preds.clear();
      unbusyAll();
      pageID = n.pop && n.pop.vk || newPage();
    }
    if (n.reload) history.replaceState({ ...history.state, vk: pageID }, "", u.href);
    else if (n.pop) history.replaceState({ ...history.state, vk: pageID }, "");
    else if (n.replace) history.replaceState({ vk: pageID }, "", u.href);
    else history.pushState({ vk: pageID }, "", u.href);
    markActive();
    const t = !n.reload && u.hash && document.getElementById(decodeURIComponent(u.hash.slice(1)));
    if (n.pop && n.pop.y != null) scrollTo(n.pop.x || 0, n.pop.y);
    else if (t) t.scrollIntoView();
    else if (!n.patch) {
      scrollTo(0, 0);
      const main = document.querySelector("main"); // the page's area, when it scrolls in a layout
      if (main && main.scrollTop) main.scrollTop = 0;
    }
    if (!n.patch) {
      const f = document.querySelector("[autofocus]") || document.querySelector("main") || base().querySelector("[data-vk-id]") || document.body;
      if (!f.matches(focusable) && !f.hasAttribute("tabindex")) touch(f, "tabindex", () => f.setAttribute("tabindex", "-1"));
      f.focus({ preventScroll: true });
    }
    window.dispatchEvent(new CustomEvent("vk:navigate", { detail: { url: u.href, patch: !!n.patch, ...(n.reload ? { reload: true } : {}) } }));
    n.resolve({ url: u.href, patch: !!n.patch });
  }

  // push sends an event to a method of el's live component by name (a
  // component script's ctx.push): one payload at most, a value or an
  // object of form fields. Sent once the page is joined; the promise
  // settles with the reply.
  const replies = new Map(), waiting = [];
  function push(el, name, payload) {
    const root = el && up(el, "[data-vk-id]");
    if (!live || !root) return Promise.reject(new Error("live: push needs a live component"));
    return new Promise((resolve, reject) => {
      const go = () => {
        const msg = { type: "event", target: root.getAttribute("data-vk-id") + ":" + name, event: "push" };
        if (payload && typeof payload === "object") {
          msg.form = {};
          for (const [k, v] of Object.entries(payload)) msg.form[k] = [].concat(v).map(String);
        } else if (payload !== undefined && payload !== null) msg.value = String(payload);
        const id = send(msg, null, null);
        if (id) replies.set(id, { resolve, reject });
        else reject(new Error("live: not connected"));
      };
      if (joined) go();
      else waiting.push(go);
    });
  }

  // emit sends an island's event to an already-registered handler id (a
  // data-vk-emit-<name> value, "cN:idx"), with the emit's argument as a JSON
  // payload the server binds into the handler's parameter (ui.Event.Data).
  function emitIsland(target, payload) {
    if (!live) return Promise.reject(new Error("live: emit needs a live page"));
    return new Promise((resolve, reject) => {
      const go = () => {
        const msg = { type: "event", target, event: "emit" };
        if (payload !== undefined) msg.data = payload;
        const id = send(msg, null, null);
        if (id) replies.set(id, { resolve, reject });
        else reject(new Error("live: not connected"));
      };
      if (joined) go();
      else waiting.push(go);
    });
  }

  // register names a function for call; a page's script that runs first
  // queues its calls on window.vuka.q.
  const register = (name, fn) => { fns.set(String(name), fn); };
  ((window.vuka && window.vuka.q) || []).forEach((r) => register(...r));
  // states is client state for islands: an island's state prop reads a
  // state (or a derived expression), follows it, and writes it back.
  const states = {
    read: (x) => ev(x),
    // The dev toolbar's: the states the page's fields keep, by name; a
    // write as an event's; each write as it happens.
    list: () => [...names].filter(([k]) => store.has(k)).map(([key, name]) => ({ key, name, value: store.get(key), derived: derivs.has(key), at: key.split(":")[0] })),
    set: (key, v) => { if (!derivs.has(key) && store.has(key)) { const was = writer; writer = "the toolbar"; try { swrite({ s: key }, v); flushStates(); } finally { writer = was; } } },
    observe: (fn) => { observers.add(fn); return () => observers.delete(fn); },
    write: (r, v) => { if (r && r.s && !r.x) { swrite(r, v); flushStates(); } },
    watch: (x, fn, el, name) => {
      const b = { el: el || document.documentElement, kind: "fn", x, fn, deps: deps(x), key: x && x.s };
      if (name && x && x.s) names.set(x.s, name);
      b.last = ev(x);
      b.deps.forEach((d) => { if (!subs.has(d[0])) subs.set(d[0], new Set()); subs.get(d[0]).add(b); });
      return () => unsub(b);
    },
  };
  // Active links: a link with data-vk-active ("exact" or "prefix", ui.Link's
  // Active) is the current page's while the address's path is its href's
  // (or, prefix, below it): aria-current="page", and data-vk-active-class's
  // class. Set as the page loads, after every navigation and render, so a
  // layout's menu follows the page without rendering again. An element
  // marked data-vk-active-within is "true" while it holds a current link,
  // "" when not; a <details> so marked opens as a current link comes inside
  // it, the page loading included, and is the visitor's to close (a morph
  // keeps it open, as it keeps a group the visitor opened: openKept).
  const within = new WeakMap();
  function markActive() {
    if (!document.querySelectorAll) return;
    const path = location.pathname;
    document.querySelectorAll("a[data-vk-active]").forEach((a) => {
      let u;
      try { u = new URL(a.getAttribute("href") || "", location.href); } catch (_) { return; }
      const at = u.pathname, base = at.endsWith("/") ? at : at + "/";
      const on = u.origin === location.origin && (path === at || a.getAttribute("data-vk-active") === "prefix" && path.startsWith(base));
      if (on && a.getAttribute("aria-current") !== "page") a.setAttribute("aria-current", "page");
      else if (!on && a.getAttribute("aria-current") === "page") a.removeAttribute("aria-current");
      const c = a.getAttribute("data-vk-active-class");
      if (c) c.split(/\s+/).filter(Boolean).forEach((k) => a.classList.toggle(k, on));
    });
    document.querySelectorAll("[data-vk-active-within]").forEach((g) => {
      const on = !!g.querySelector('a[data-vk-active][aria-current="page"]'), v = on ? "true" : "";
      if (g.getAttribute("data-vk-active-within") !== v) g.setAttribute("data-vk-active-within", v);
      if (on && !within.get(g) && g.tagName === "DETAILS" && !g.open) touch(g, "open", () => { g.open = true; });
      within.set(g, on);
    });
  }

  // Client tables: a ui.DataTable with Client (data-vk-table="client")
  // renders every row; the browser searches and pages them, with no
  // request. A row (data-vk-table-row) is found by its data-vk-text, else
  // by what it shows; the search box (data-vk-table-search), the size
  // select (data-vk-table-size) and the pager's buttons
  // (data-vk-table-go="first|prev|next|last") change what shows, and the
  // counters (data-vk-table-from, -to, -total, -page, -pages) follow. With
  // rows but none found, the table gives way to data-vk-table-empty="match",
  // whose data-vk-table-clear empties the search. Applied as the page loads
  // and after every render, which keeps the page a table was on.
  const tables = new WeakMap();
  function clientTables() {
    if (!document.querySelectorAll) return;
    document.querySelectorAll('[data-vk-table="client"]').forEach((root) => tableShow(root));
  }
  function tableShow(root, page) {
    let t = tables.get(root);
    if (!t) tables.set(root, (t = { page: 1 }));
    if (page) t.page = page(t.page);
    const own = (sel) => [...root.querySelectorAll(sel)].filter((e) => e.closest("[data-vk-table]") === root);
    const rows = own("[data-vk-table-row]"), search = own("[data-vk-table-search]")[0], sizer = own("[data-vk-table-size]")[0];
    const term = (search && search.value || "").trim().toLowerCase();
    const text = (r) => r.hasAttribute("data-vk-text") ? r.getAttribute("data-vk-text") : (r.textContent || "").toLowerCase();
    const found = term ? rows.filter((r) => text(r).includes(term)) : rows;
    const size = Math.max(1, +(sizer && sizer.value) || 10);
    const pages = Math.max(1, Math.ceil(found.length / size));
    if (t.page === Infinity || t.page > pages) t.page = pages;
    if (!(t.page >= 1)) t.page = 1;
    const start = (t.page - 1) * size, shown = new Set(found.slice(start, start + size));
    rows.forEach((r) => { if (r.hidden !== !shown.has(r)) r.hidden = !shown.has(r); });
    const set = (name, v) => own("[data-vk-table-" + name + "]").forEach((e) => { if (e.textContent !== String(v)) e.textContent = String(v); });
    set("from", found.length ? start + 1 : 0);
    set("to", start + shown.size);
    set("total", found.length);
    set("page", t.page);
    set("pages", pages);
    own("[data-vk-table-go]").forEach((b) => {
      const go = b.getAttribute("data-vk-table-go");
      b.disabled = go === "first" || go === "prev" ? t.page <= 1 : t.page >= pages;
    });
    const none = rows.length > 0 && found.length === 0;
    own('[data-vk-table-empty="match"]').forEach((e) => { if (e.hidden === none) e.hidden = !none; });
    const wrap = own(".vk-table-wrap")[0];
    if (wrap && wrap.hidden !== none) wrap.hidden = none;
  }
  const tableOf = (el, sel) => {
    const c = el && el.closest && el.closest(sel);
    const root = c && c.closest("[data-vk-table]");
    return root && root.getAttribute("data-vk-table") === "client" ? [c, root] : null;
  };
  document.addEventListener("input", (e) => {
    const t = tableOf(e.target, "[data-vk-table-search]");
    if (t) tableShow(t[1], () => 1);
  });
  document.addEventListener("change", (e) => {
    const t = tableOf(e.target, "[data-vk-table-size]");
    if (t) tableShow(t[1], () => 1);
  });
  document.addEventListener("click", (e) => {
    let t = tableOf(e.target, "[data-vk-table-clear]");
    if (t) {
      const s = [...t[1].querySelectorAll("[data-vk-table-search]")].find((x) => x.closest("[data-vk-table]") === t[1]);
      if (s) { s.value = ""; s.focus(); }
      return tableShow(t[1], () => 1);
    }
    t = tableOf(e.target, "[data-vk-table-go]");
    if (!t || t[0].disabled) return;
    const go = t[0].getAttribute("data-vk-table-go");
    tableShow(t[1], (p) => go === "first" ? 1 : go === "prev" ? p - 1 : go === "next" ? p + 1 : Infinity);
  });
  document.addEventListener("vk:patched", clientTables);

  // openKept: a <details> the visitor opens or closes stays so through the
  // morphs that render it as before, as an attribute a command changed
  // does; a render changing its open is the server's.
  document.addEventListener("toggle", (e) => {
    const d = e.target;
    if (!d || d.tagName !== "DETAILS") return;
    let m = touched.get(d);
    if (!m) touched.set(d, (m = new Map()));
    if (!m.has("open")) m.set("open", { server: d.open ? null : "" });
    m.get("open").value = d.open ? "" : null;
  }, true);

  // Prefetch: a link the browser will load as a document — a ui.Link
  // (data-vk-link) on a page without a live connection, or one marked
  // data-vk-prefetch — is fetched ahead, on hover (after a moment), focus
  // or touch, or once in view with data-vk-prefetch="viewport", so it
  // opens at once. Only same-origin http(s) GETs of another page, never a
  // download, a link with a target, or one marked data-vk-prefetch="off";
  // none when the visitor asks to save data. The browser keeps the
  // response for the navigation (speculation rules, else
  // <link rel=prefetch>); after 30s it is dropped. The fetch is a page's
  // HTTP render: a live page's session starts when the page is opened. A
  // link moving a live page over its connection isn't fetched: the
  // server renders only what changes below the layouts kept. A link the
  // runtime follows over HTTP (a page that isn't live) prefetches the
  // navigation's reply itself, at most a few at a time, and a click
  // within 30s uses it instead of fetching again.
  const prefetched = new Map(); // href → when
  const navAhead = new Map(); // href → {p, at}: navigation replies fetched ahead
  let aheadFlying = 0;
  const maxAhead = 3;
  const inPlace = (a) => !live && build && a.hasAttribute("data-vk-link") && !a.hasAttribute("data-vk-reload");
  // overSocket: a ui.Link whose page the connection moves to (another page,
  // not a patch of this one, not a forced reload) — warmed by asking the
  // server to mount it ahead, not by an HTTP prefetch.
  const overSocket = (a) => {
    if (!live || !joined || !ws) return false;
    const mode = a.getAttribute("data-vk-prefetch");
    return a.getAttribute("data-vk-link") === "" && mode !== "off" && mode !== "false" && !a.hasAttribute("data-vk-reload");
  };
  // fetchedAhead takes the reply fetched ahead for href, once.
  function fetchedAhead(href) {
    const e = navAhead.get(href);
    if (!e) return null;
    navAhead.delete(href);
    return Date.now() - e.at < 30000 ? e.p : null;
  }
  const speculation = typeof HTMLScriptElement !== "undefined" && HTMLScriptElement.supports && HTMLScriptElement.supports("speculationrules");
  function prefetchable(a) {
    if (!a || !a.matches("a[href]") || a.hasAttribute("download") || /^(?!_self$)./.test(a.getAttribute("target") || "")) return null;
    const mode = a.getAttribute("data-vk-prefetch");
    if (mode === "off" || mode === "false" || mode === null && !a.hasAttribute("data-vk-link")) return null;
    if (mode === null && live && joined) return null; // it moves over the connection
    if (navigator.connection && navigator.connection.saveData) return null;
    const u = httpURL(a.getAttribute("href"));
    if (!u || u.origin !== location.origin || u.pathname + u.search === location.pathname + location.search) return null;
    u.hash = "";
    return u.href;
  }
  function prefetch(a) {
    if (!a || !a.matches("a[href]") || a.hasAttribute("download") || /^(?!_self$)./.test(a.getAttribute("target") || "")) return;
    if (navigator.connection && navigator.connection.saveData) return;
    if (overSocket(a)) {
      const u = httpURL(a.getAttribute("href"));
      if (!u || u.origin !== location.origin) return;
      const at = u.pathname + u.search;
      if (at === here || Date.now() - (prefetched.get(at) || -Infinity) < 30000) return;
      prefetched.set(at, Date.now());
      ws.send(JSON.stringify({ type: "prefetch", url: at }));
      setTimeout(() => prefetched.delete(at), 30000);
      return;
    }
    const href = prefetchable(a);
    if (!href || Date.now() - (prefetched.get(href) || -Infinity) < 30000) return;
    if (inPlace(a)) {
      if (aheadFlying >= maxAhead) return;
      prefetched.set(href, Date.now());
      const p = fetched(href, true), done = () => { aheadFlying--; };
      aheadFlying++;
      p.then(done, done);
      navAhead.set(href, { p, at: Date.now() });
      setTimeout(() => { prefetched.delete(href); if (navAhead.has(href) && navAhead.get(href).p === p) navAhead.delete(href); }, 30000);
      return;
    }
    prefetched.set(href, Date.now());
    let el;
    if (speculation) {
      el = document.createElement("script");
      el.type = "speculationrules";
      el.textContent = JSON.stringify({ prefetch: [{ source: "list", urls: [href] }] });
    } else {
      el = document.createElement("link");
      el.rel = "prefetch";
      el.href = href;
    }
    document.head.appendChild(el);
    setTimeout(() => { el.remove(); prefetched.delete(href); }, 30000);
  }
  let hovering = null;
  const linkOf = (e) => { const t = e.target instanceof Element ? e.target : null; return t && t.closest("a[href]"); };
  document.addEventListener("mouseover", (e) => {
    const a = linkOf(e);
    if (!a || hovering && hovering.a === a) return;
    if (hovering) clearTimeout(hovering.timer);
    hovering = { a, timer: setTimeout(() => prefetch(a), 80) };
  }, { passive: true });
  document.addEventListener("mouseout", (e) => {
    if (hovering && linkOf(e) === hovering.a && !hovering.a.contains(e.relatedTarget)) { clearTimeout(hovering.timer); hovering = null; }
  }, { passive: true });
  document.addEventListener("focusin", (e) => prefetch(linkOf(e)));
  document.addEventListener("touchstart", (e) => prefetch(linkOf(e)), { passive: true });
  const inView = typeof IntersectionObserver === "function" && new IntersectionObserver((es) => es.forEach((e) => {
    if (e.isIntersecting) { inView.unobserve(e.target); prefetch(e.target); }
  }));
  const watchViewport = () => { if (inView && document.querySelectorAll) document.querySelectorAll('a[data-vk-prefetch="viewport"]').forEach((a) => inView.observe(a)); };
  document.addEventListener("vk:patched", watchViewport);

  // Seen: the fallback of a deferred group loading when seen (data-vk-seen,
  // ui.Defer("x").WhenSeen()) asks the server for its group once it nears
  // the viewport, with a loads message; the group's patch replaces it. Each
  // group is asked for once per page, the set starting over on a join (a
  // fresh session, which has started none) and on a move to another page.
  // A fallback seen while the page can't send — disconnected, or on its way
  // to another page — is looked at again on the next patch or join. Without
  // IntersectionObserver every fallback asks at once, so the groups load as
  // the eager ones do rather than never. The same observer watches lazy
  // regions loading when seen (data-vk-when-seen, ui.Lazy's seen; watchShown
  // registers them): one nearing the viewport becomes due (seenOf) and asks
  // for its content as a shown region does.
  const seenAsked = new Set();
  function askSeen(names) {
    if (!live || !joined || !ws || nav) return false;
    const groups = [...new Set(names)].filter((g) => g && !seenAsked.has(g));
    if (!groups.length) return true;
    groups.forEach((g) => seenAsked.add(g));
    ws.send(JSON.stringify({ type: "loads", groups }));
    return true;
  }
  const seenIO = typeof IntersectionObserver === "function" ? new IntersectionObserver((es) => {
    const seen = es.filter((e) => e.isIntersecting).map((e) => e.target);
    seen.forEach((el) => seenIO.unobserve(el)); // asked, or looked at again on the next patch
    const groups = seen.filter((el) => el.hasAttribute("data-vk-seen"));
    if (groups.length) askSeen(groups.map((el) => el.getAttribute("data-vk-seen")));
    // a watched lazy region (data-vk-when-seen), or a child of one, seen
    for (const t of seen) {
      if (t.hasAttribute("data-vk-seen")) continue;
      for (const [el, ts] of waits) if (ts.includes(t) && !el.vkSeen) { el.vkSeen = true; ask(el); }
    }
  }, { rootMargin: "200px" }) : null;
  function watchSeen(e) {
    if (e && e.detail && e.detail.join) seenAsked.clear();
    if (!document.querySelectorAll) return;
    const els = Array.from(document.querySelectorAll("[data-vk-seen]")).filter((el) => !seenAsked.has(el.getAttribute("data-vk-seen")));
    if (!els.length) return;
    if (!seenIO) return void askSeen(els.map((el) => el.getAttribute("data-vk-seen")));
    els.forEach((el) => seenIO.observe(el));
  }
  document.addEventListener("vk:patched", watchSeen);

  window.vuka = { connect, tree, register, push, emit: emitIsland, states, client, helper: (name, fn) => { helpers.set(name, fn); }, navigate, run: (el, ops, e) => run(el, ops, e || null), state: () => document.documentElement.getAttribute("data-vk-state") };
  const observe = (el) => { if (watch) watch.observe(el, { childList: true, subtree: true, attributes: true, attributeOldValue: true, characterData: true, characterDataOldValue: true }); };
  // scanIn binds the page that is in root now.
  function scanIn(root, html) {
    listenIn(html);
    bindIn(root, html);
    markActive();
    awaitsIn();
    clientTables();
    watchViewport();
    watchShown();
    // the islands mounted before this ran read their states now
    if (window.vukaComponents && window.vukaComponents.statesReady) window.vukaComponents.statesReady();
  }
  if (hosted) {
    // attach starts the page whose markup is in el: o.token its session
    // (none: a page with no live parts), o.parts its parts' token, o.visit(href,
    // {replace, patch}) the host's move to another URL, o.reload() a fresh
    // render of this page when its session is gone.
    window.vuka.attach = (el, o) => {
      window.vuka.detach();
      o = o || {};
      hostEl = el;
      hostOpts = o;
      token = o.token || "";
      live = !!token;
      here = location.pathname + location.search;
      joinedOnce = false;
      observe(el);
      scanIn(el, el.innerHTML);
      loadParts(o.parts || null);
      if (live) connect();
    };
    window.vuka.detach = () => {
      if (!hostEl) return;
      clearTimeout(timer);
      if (watch) watch.disconnect();
      const s = ws;
      ws = null;
      if (s) {
        s.onopen = s.onmessage = s.onclose = null;
        try { s.close(1000); } catch (_) {}
      }
      joined = false;
      live = false;
      supersede();
      connLost();
      stopParts();
      removed.length = 0;
      seenAsked.clear();
      for (const t of Array.from(teleported)) { teleported.delete(t); leave(t); t.remove(); }
      hostEl = hostOpts = null;
      state("closed");
    };
  } else {
    if (watch) {
      // what follows this script in the body, scripts put there before it
      // ran: the text nodes too, a teleport's anchors its owner removes by
      for (let n = script.parentNode === document.body ? script.nextSibling : null; n; n = n.nextSibling) foreign.add(n);
      observe(base());
    }
    const partsToken = script && script.getAttribute ? script.getAttribute("data-vk-parts") : null;
    if (document.readyState === "complete") loadParts(partsToken);
    else window.addEventListener("load", () => { if (!partsIn) loadParts(partsToken); }, { once: true });
    scanIn(base(), document.documentElement.outerHTML);
  }
  // A link moves over the connection, or in place over HTTP on a page that
  // isn't live; data-vk-replace (VukaLink's replace) also takes the place of
  // the current history entry when it loads. data-vk-reload leaves the
  // link to the browser.
  document.addEventListener("click", (e) => {
    const t = e.target instanceof Element ? e.target : e.target && e.target.parentElement;
    const a = t && t.closest("a[data-vk-link]"), href = a && a.getAttribute("href");
    const taken = joined || !live && build || !!(hostOpts && hostOpts.visit);
    if (!href || !taken && !a.hasAttribute("data-vk-replace") || a.hasAttribute("data-vk-reload") || e.defaultPrevented || e.button || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey ||
      /^(?!_self$)./.test(a.getAttribute("target") || "") || a.hasAttribute("download")) return;
    const u = new URL(href, location.href);
    if (u.origin !== location.origin || u.pathname + u.search === here && u.hash) return;
    e.preventDefault();
    move(u.href, a.getAttribute("data-vk-link") === "patch", null, a.hasAttribute("data-vk-replace"));
  });
  window.addEventListener("online", () => { if (live && !ws) { attempt = 0; connect(); } });
  document.addEventListener("visibilitychange", () => {
    if (live && sleeping && document.visibilityState !== "hidden" && !ws) { sleeping = false; attempt = 0; connect(); }
  });
  if (hosted) return; // the host owns the URL, history and scroll
  if (!live && !build) return;
  history.replaceState({ ...history.state, vk: pageID }, "");
  window.addEventListener("popstate", (e) => {
    markActive();
    const st = e.state || {};
    if (location.pathname + location.search === here && (!st.vk || st.vk === pageID)) return; // a #hash
    move(location.href, st.vk === pageID, st);
  });
  window.addEventListener("scroll", () => { clearTimeout(saving); saving = setTimeout(save, 200); }, { passive: true });
  if (live) connect();
})();
