// Tests of live.js's pending layer (ui.JS.Optimistic's effects on a client
// component's props): the reducer, the layer over the confirmed props, its
// effects taken off by the server's answer, queued across a reconnect, in
// node over dom.js: node optimistic.js live.js [cases.json]
//
// Given cases.json, a list of [props, effects], it prints what the reducer
// makes of each instead, for the Go test comparing it with ui.ApplyEffects.
"use strict";
const fs = require("fs");
const { page } = require("./dom.js");
const file = process.argv[2];
const tests = [];
const test = (name, fn) => tests.push({ name, fn });
const j = (v) => JSON.stringify(v).replace(/&/g, "&amp;").replace(/'/g, "&#39;");
const settle = () => new Promise((r) => setImmediate(r));

function eq(got, want, what) {
  const g = JSON.stringify(got), w = JSON.stringify(want);
  if (g !== w) throw new Error(`${what || "value"}\n   got  ${g}\n   want ${w}`);
}

if (process.argv[3]) {
  const p = page(file, "");
  const cases = JSON.parse(fs.readFileSync(process.argv[3], "utf8"));
  console.log(JSON.stringify(cases.map(([props, effs]) => p.window.vuka.client.apply(props, effs))));
  process.exit(0);
}

const prog = { v: 1, p: ["Count", "Rows"], s: [["x", ["p", "Count"]], ["x", ["len", ["p", "Rows"]]]] };
const like = [["optimistic", { fx: [["add", ["Count"], 1]] }], ["push", { h: "c1:like" }]];
const html = (props, chain = like) => `<div data-vk-id="c1"><div id="m" data-vk-c='${j({ c: "h1", p: props })}'>
  <vk-t id="n" data-vk-b='${j({ c: 0 })}'>${props.Count}</vk-t><vk-t id="len" data-vk-b='${j({ c: 1 })}'>${(props.Rows || []).length}</vk-t>
  <button id="b" data-vk-js-click='${j(chain)}'>like</button></div></div>`;

async function loaded(p) {
  const f = p.fetches.find((f) => f.url === "http://test/_vuka/p/h1.json");
  if (!f) throw new Error("no fetch of the program: " + p.fetches.map((f) => f.url).join(", "));
  p.reply(f, { body: JSON.stringify(prog), headers: { "content-type": "application/json" } });
  await settle();
}

// joined is a live page, its client component bound, joined to its session.
async function joined(props, chain) {
  const p = page(file, html(props, chain), { live: true });
  p.ws().onopen();
  p.server({ type: "render", ref: 0, html: html(props, chain) });
  await loaded(p);
  return p;
}

// writes counts the text the runtime writes into el.
function writes(el) {
  let proto = Object.getPrototypeOf(el), d;
  while (proto && !(d = Object.getOwnPropertyDescriptor(proto, "textContent"))) proto = Object.getPrototypeOf(proto);
  const out = [];
  Object.defineProperty(el, "textContent", { get() { return d.get.call(this); }, set(v) { out.push(String(v)); d.set.call(this, v); }, configurable: true });
  return out;
}

const events = (p) => p.ws().sent.filter((m) => m.type === "event");
const pending = (p) => p.window.vuka.client.pending(p.$("#m"));

test("the reducer: each op, a keyed item, a path reaching nothing", () => {
  const apply = page(file, "").window.vuka.client.apply;
  const rows = [{ ID: 1, Done: false }, { ID: 7, Done: false }];
  eq(apply({ Count: 1, Rows: rows }, [["add", ["Count"], 2], ["set", ["Rows", { k: "ID", v: 7 }, "Done"], true]]), { Count: 3, Rows: [{ ID: 1, Done: false }, { ID: 7, Done: true }] }, "add, set by key");
  eq(apply({ Rows: rows }, [["remove", ["Rows", { k: "ID", v: 1 }]], ["append", ["Rows"], { ID: 9 }], ["prepend", ["Rows"], { ID: 0 }]]), { Rows: [{ ID: 0 }, { ID: 7, Done: false }, { ID: 9 }] }, "remove, append, prepend");
  eq(apply({ Open: false }, [["toggle", ["Open"]], ["toggle", ["Seen"]]]), { Open: true, Seen: true }, "toggle; a missing bool is false");
  eq(apply({ Rows: rows }, [["set", ["Rows", 5, "Done"], true], ["add", ["Rows", 0, "Done"], 1], ["remove", ["Nope"]]]), { Rows: rows }, "nothing to change");
  eq(rows[1].Done, false, "the props stay as they were");
});

test("an optimistic push shows at once; the server agreeing writes nothing more", async () => {
  const p = await joined({ Count: 2, Rows: [] });
  const w = writes(p.$("#n"));
  p.fire("#b", "click");
  eq([p.$("#n").textContent, pending(p).length], ["3", 1], "shown before the reply");
  const ev = events(p).pop();
  eq(ev.target, "c1:like", "sent");
  p.server({ type: "patch", ref: ev.ref, updates: [{ id: "c1", html: html({ Count: 3, Rows: [] }) }] });
  eq([p.$("#n").textContent, pending(p).length], ["3", 0], "acked");
  eq(w, ["3"], "one write: the effect's, none flickering through 4 or back to 2");
  eq(p.$("#b").hasAttribute("data-vk-pending"), false, "settled");
});

test("the server disagreeing: its props win", async () => {
  const p = await joined({ Count: 2, Rows: [] });
  p.fire("#b", "click");
  eq(p.$("#n").textContent, "3", "predicted");
  p.server({ type: "patch", ref: events(p).pop().ref, updates: [{ id: "c1", html: html({ Count: 10, Rows: [] }) }] });
  eq(p.$("#n").textContent, "10", "corrected");
});

test("an ack whose patch leaves the component alone shows the confirmed props", async () => {
  const p = await joined({ Count: 2, Rows: [] });
  p.fire("#b", "click");
  p.server({ type: "patch", ref: events(p).pop().ref, updates: [] });
  eq(p.$("#n").textContent, "2", "the server rendered no change");
});

test("a refusal drops the effects and shows its error", async () => {
  const p = await joined({ Count: 2, Rows: [] });
  const errs = [];
  p.doc.addEventListener("vk:error", (e) => errs.push(e.detail.message || e.detail.error));
  p.fire("#b", "click");
  eq(p.$("#n").textContent, "3", "predicted");
  p.server({ type: "error", ref: events(p).pop().ref, error: "not allowed" });
  eq([p.$("#n").textContent, pending(p).length, p.$("#b").hasAttribute("data-vk-failed")], ["2", 0, true], "dropped");
  eq(errs.includes("not allowed"), true, "the error surfaced: " + JSON.stringify(errs));
});

test("queued effects apply in order, each taken off by its own reply", async () => {
  const p = await joined({ Count: 2, Rows: [{ ID: 1 }] });
  p.fire("#b", "click");
  p.fire("#b", "click");
  eq([p.$("#n").textContent, pending(p).length], ["4", 2], "two pending");
  const [a, b] = events(p);
  p.server({ type: "patch", ref: a.ref, updates: [{ id: "c1", html: html({ Count: 3, Rows: [{ ID: 1 }] }) }] });
  eq([p.$("#n").textContent, pending(p).length], ["4", 1], "the first confirmed, the second still over it");
  p.server({ type: "error", ref: b.ref, error: "no" });
  eq([p.$("#n").textContent, pending(p).length], ["3", 0], "the second refused");
});

test("effects on a list: a keyed remove and an append", async () => {
  const chain = [["optimistic", { fx: [["remove", ["Rows", { k: "ID", v: 1 }]], ["append", ["Rows"], { ID: 3 }], ["append", ["Rows"], { ID: 4 }]] }], ["push", { h: "c1:swap" }]];
  const p = await joined({ Count: 0, Rows: [{ ID: 1 }, { ID: 2 }] }, chain);
  p.fire("#b", "click");
  eq(p.$("#len").textContent, "3", "one gone, two added");
});

test("a push made while disconnected waits, its effects shown, and is sent on the next join", async () => {
  const p = await joined({ Count: 2, Rows: [] });
  const old = p.ws();
  old.onclose({ code: 1006 });
  p.fire("#b", "click");
  eq([p.$("#n").textContent, pending(p).length, p.$("#b").hasAttribute("data-vk-failed")], ["3", 1, false], "queued, shown");
  p.tick(20000);
  eq(p.ws() !== old, true, "reconnecting");
  p.ws().onopen();
  eq(events(p).length, 0, "nothing sent before the join");
  p.server({ type: "render", ref: 0, html: html({ Count: 2, Rows: [] }) });
  eq(p.$("#n").textContent, "3", "still shown over the server's props");
  const ev = events(p).pop();
  eq(ev && ev.target, "c1:like", "sent once joined");
  p.server({ type: "patch", ref: ev.ref, updates: [{ id: "c1", html: html({ Count: 3, Rows: [] }) }] });
  eq([p.$("#n").textContent, pending(p).length], ["3", 0], "acked");
});

test("a push sent without a reply before the connection closed settles on the next join's render", async () => {
  const p = await joined({ Count: 2, Rows: [] });
  const errs = [];
  p.doc.addEventListener("vk:error", (e) => errs.push(e.detail.message || e.detail.error));
  p.fire("#b", "click");
  p.ws().onclose({ code: 1006 });
  eq([p.$("#n").textContent, pending(p).length], ["3", 1], "kept while reconnecting");
  p.tick(20000);
  p.ws().onopen();
  p.server({ type: "render", ref: 0, html: html({ Count: 5, Rows: [] }) });
  eq([p.$("#n").textContent, pending(p).length, events(p).length], ["5", 0, 0], "the server's props, nothing sent again");
  eq(errs.some((m) => /connection closed/.test(m)), true, "its error: " + JSON.stringify(errs));
});

test("over HTTP a success folds the effects into the confirmed props; a failure drops them", async () => {
  const chain = [["optimistic", { fx: [["add", ["Count"], 1]] }], ["push", { m: "ref.sig" }]];
  const p = page(file, html({ Count: 2, Rows: [] }, chain));
  await loaded(p);
  p.fire("#b", "click");
  eq(p.$("#n").textContent, "3", "predicted");
  p.reply(p.fetches[p.fetches.length - 1], { body: "{}", headers: { "content-type": "application/json" } });
  await settle();
  await settle();
  eq([p.$("#n").textContent, pending(p).length], ["3", 0], "folded");
  p.fire("#b", "click");
  eq(p.$("#n").textContent, "4", "from the folded props");
  p.reply(p.fetches[p.fetches.length - 1], { status: 403, body: `{"error":{"message":"no"}}`, headers: { "content-type": "application/json" } });
  await settle();
  await settle();
  eq(p.$("#n").textContent, "3", "dropped");
});

test("without effects a push is today's: refused at once when disconnected", async () => {
  const p = await joined({ Count: 2, Rows: [] }, [["push", { h: "c1:like" }]]);
  p.ws().onclose({ code: 1006 });
  p.fire("#b", "click");
  eq([p.$("#n").textContent, p.$("#b").hasAttribute("data-vk-failed")], ["2", true], "failed");
});

test("effects on a keyed range: the frame renders the pending items, the server's list replaces them", async () => {
  const fp = { v: 1, p: ["Rows"], s: [["for", ["p", "Rows"], null, "r#0", { s: ["<li", "", ">", "</li>"], d: [null, ["a", "data-vk-key", [".", ["l", "r#0"], "id", 0]], ["t", [".", ["l", "r#0"], "name", ""]]] }]] };
  const chain = [["optimistic", { fx: [["remove", ["Rows", { k: "id", v: 1 }]], ["append", ["Rows"], { id: 9, name: "new" }]] }], ["push", { h: "c1:swap" }]];
  const li = (rs) => rs.map((r) => `<li data-vk-key="${r.id}">${r.name}</li>`).join("");
  const fh = (rs) => `<div data-vk-id="c1"><div id="m" data-vk-c='${j({ c: "h1", p: { Rows: rs } })}'><ul id="ul"><!--vk-c:0-->${li(rs)}<!--/vk-c--></ul><button id="b" data-vk-js-click='${j(chain)}'></button></div></div>`;
  const rs = [{ id: 1, name: "a" }, { id: 2, name: "b" }];
  const p = page(file, fh(rs), { live: true });
  p.ws().onopen();
  p.server({ type: "render", ref: 0, html: fh(rs) });
  const f = p.fetches.find((f) => f.url === "http://test/_vuka/p/h1.json");
  p.reply(f, { body: JSON.stringify(fp), headers: { "content-type": "application/json" } });
  await settle();
  const keys = () => [...p.$("#ul").children].map((e) => e.getAttribute("data-vk-key"));
  const b = p.$("#ul").children[1];
  p.fire("#b", "click");
  eq(keys(), ["2", "9"], "pending: 1 gone, 9 in");
  eq(p.$("#ul").children[0] === b, true, "item 2 kept its element");
  p.server({ type: "patch", ref: events(p).pop().ref, updates: [{ id: "c1", html: fh([{ id: 2, name: "b" }, { id: 7, name: "seven" }]) }] });
  eq(keys(), ["2", "7"], "the server's list");
});

// A keyed range whose rows hold a handler the server rendered once, into
// the mount (["k", 0]): what it reads of the row is a fire-time operand,
// {"$x": …}, read when the event fires from the item the button is in.
const X = (x) => ({ $x: x });
const rid = X([".", ["l", "r#0"], "id", 0]);
const rowsProg = {
  v: 1, p: ["Rows"],
  s: [["for", ["p", "Rows"], null, "r#0", { s: ["<li", "", "", ">", "<button", ">done</button></li>"], d: [null, ["a", "data-vk-key", [".", ["l", "r#0"], "id", 0]], ["a", "data-done", [".", ["l", "r#0"], "done", false]], ["t", [".", ["l", "r#0"], "name", ""]], ["k", 0]] }]],
};
const complete = [["optimistic", { fx: [["set", ["Rows", { k: "id", v: rid }, "done"], true]], states: false, src: "rows.vuka.html:3" }], ["push", { h: "c1:complete", args: [rid] }]];
const addRow = [["optimistic", { fx: [["append", ["Rows"], { id: 9, name: "new", done: false }]], states: false }], ["push", { h: "c1:add", args: ["new"] }]];
function rowsHTML(rs, chain = complete) {
  const k = ` data-vk-js-click='${j(chain)}'`;
  const li = rs.map((r) => `<li data-vk-key="${r.id}"${r.done ? " data-done" : ""}>${r.name}<button${k}>done</button></li>`).join("");
  return `<div data-vk-id="c1"><div id="m" data-vk-c='${j({ c: "h2", p: { Rows: rs }, k: [k] })}'><ul id="ul"><!--vk-c:0-->${li}<!--/vk-c--></ul><button id="add" data-vk-js-click='${j(addRow)}'>add</button></div></div>`;
}
async function rowsPage(rs, opts = {}, prog = rowsProg) {
  const p = page(file, rowsHTML(rs), { live: true, ...opts });
  p.ws().onopen();
  p.server({ type: "render", ref: 0, html: rowsHTML(rs) });
  if (opts.unloaded) return p;
  const f = p.fetches.find((f) => f.url === "http://test/_vuka/p/h2.json");
  p.reply(f, { body: JSON.stringify(prog), headers: { "content-type": "application/json" } });
  await settle();
  return p;
}
const btn = (p, key) => p.$(`#ul li[data-vk-key="${key}"] button`);
const ab = [{ id: 1, name: "a", done: false }, { id: 2, name: "b", done: false }];

test("a frame's handler reads its row when the event fires: the push's argument and the effect's key", async () => {
  const p = await rowsPage(ab);
  p.fire(btn(p, 2), "click");
  const ev = events(p).pop();
  eq(ev.args, [2], "the row's id, read at the click");
  eq(pending(p), [["set", ["Rows", { k: "id", v: 2 }, "done"], true]], "the effect, its key frozen");
  eq([p.$('li[data-vk-key="2"]').hasAttribute("data-done"), p.$('li[data-vk-key="1"]').hasAttribute("data-done")], [true, false], "row 2 shown done");
  p.fire(btn(p, 1), "click");
  eq(events(p).pop().args, [1], "the other row's");
});

test("a row the pending layer appended: its handler reads its own item", async () => {
  const p = await rowsPage(ab);
  p.fire("#add", "click");
  eq([...p.$("#ul").children].map((e) => e.getAttribute("data-vk-key")), ["1", "2", "9"], "the appended row");
  p.fire(btn(p, 9), "click");
  eq(events(p).pop().args, [9], "the new row's id, from the pending props");
  eq(p.$('li[data-vk-key="9"]').hasAttribute("data-done"), true, "its effect over the pending row");
});

test("nested keyed ranges, an item keyed by a nested field: each frame's row, outermost first", async () => {
  const gid = X([".", ["l", "g#0"], "id", 0]), mid = X([".", [".", ["l", "r#1"], "meta", null], "id", 0]);
  const chain = [["optimistic", { fx: [["toggle", ["Groups", { k: "id", v: gid }, "rows", { k: ["meta", "id"], v: mid }, "done"]]], states: false }], ["push", { h: "c1:flip", args: [gid, mid] }]];
  const k = ` data-vk-js-click='${j(chain)}'`;
  const prog = {
    v: 1, p: ["Groups"],
    s: [
      ["for", ["p", "Groups"], null, "g#0", { s: ["<section", "", ">", "</section>"], d: [null, ["a", "data-vk-key", [".", ["l", "g#0"], "id", 0]], ["f", 1]] }],
      ["for", [".", ["l", "g#0"], "rows", null], null, "r#1", { s: ["<p", "", "", ">", "</p>"], d: [null, ["a", "data-vk-key", [".", [".", ["l", "r#1"], "meta", null], "id", 0]], ["a", "data-done", [".", ["l", "r#1"], "done", false]], ["k", 0]] }],
    ],
  };
  const gs = [{ id: 1, rows: [{ meta: { id: 5 }, done: false }] }, { id: 2, rows: [{ meta: { id: 5 }, done: false }, { meta: { id: 6 }, done: false }] }];
  const html = (gs) => `<div data-vk-id="c1"><div id="m" data-vk-c='${j({ c: "h3", p: { Groups: gs }, k: [k] })}'><!--vk-c:0-->${gs.map((g) => `<section data-vk-key="${g.id}"><!--vk-c:1-->${g.rows.map((r) => `<p data-vk-key="${r.meta.id}"${r.done ? " data-done" : ""}><button${k}></button></p>`).join("")}<!--/vk-c--></section>`).join("")}<!--/vk-c--></div></div>`;
  const p = page(file, html(gs), { live: true });
  p.ws().onopen();
  p.server({ type: "render", ref: 0, html: html(gs) });
  p.reply(p.fetches.find((f) => f.url === "http://test/_vuka/p/h3.json"), { body: JSON.stringify(prog), headers: { "content-type": "application/json" } });
  await settle();
  p.fire(p.$('section[data-vk-key="2"] p[data-vk-key="5"] button'), "click");
  eq(events(p).pop().args, [2, 5], "the group's id and the row's");
  eq(pending(p), [["toggle", ["Groups", { k: "id", v: 2 }, "rows", { k: ["meta", "id"], v: 5 }, "done"]]], "the effect's path");
  eq([p.$('section[data-vk-key="2"] p[data-vk-key="5"]').hasAttribute("data-done"), p.$('section[data-vk-key="1"] p[data-vk-key="5"]').hasAttribute("data-done")], [true, false], "the row in group 2 alone");
});

test("relative effects replay over newer server props", async () => {
  const chain = [["optimistic", { fx: [["add", ["Count"], 1], ["toggle", ["Open"]]] }], ["push", { h: "c1:like" }]];
  const p = await joined({ Count: 2, Rows: [], Open: false }, chain);
  p.fire("#b", "click");
  eq(p.$("#n").textContent, "3", "predicted");
  p.window.vuka.client.props(p.$("#m"), { Count: 10, Rows: [], Open: true }); // another push's answer
  eq([p.$("#n").textContent, p.window.vuka.client.apply({ Count: 10, Open: true }, pending(p))], ["11", { Count: 11, Open: false }], "the add and the toggle over the server's new props, not a snapshot");
});

test("a handler whose row can't be read (the program not loaded) isn't sent", async () => {
  const p = await rowsPage(ab, { unloaded: true });
  p.fire(btn(p, 2), "click");
  eq([events(p).length, pending(p).length, btn(p, 2).hasAttribute("data-vk-failed")], [0, 0, true], "refused, nothing sent");
});

test("in development an acked push's effects are checked against the server's props, once a place", async () => {
  const p = await rowsPage(ab, { dev: true });
  p.fire(btn(p, 2), "click");
  p.server({ type: "patch", ref: events(p).pop().ref, updates: [{ id: "c1", html: rowsHTML(ab) }] });
  const w = () => p.logs.filter((l) => /predicted/.test(l));
  eq(w(), ["warn vuka: the effect at rows.vuka.html:3 predicted Rows[id=2].done = true; the server rendered false"], "the drift, with the attribute's place");
  p.fire(btn(p, 2), "click");
  p.server({ type: "patch", ref: events(p).pop().ref, updates: [{ id: "c1", html: rowsHTML(ab) }] });
  eq(w().length, 1, "warned once");
  p.fire(btn(p, 1), "click");
  p.server({ type: "patch", ref: events(p).pop().ref, updates: [{ id: "c1", html: rowsHTML([{ id: 1, name: "a", done: true }, ab[1]]) }] });
  eq(w().length, 1, "the server agreeing: nothing");
  const q = await rowsPage(ab);
  q.fire(btn(q, 2), "click");
  q.server({ type: "patch", ref: events(q).pop().ref, updates: [{ id: "c1", html: rowsHTML(ab) }] });
  eq(q.logs.filter((l) => /predicted/.test(l)), [], "not in production");
});

(async () => {
  let failed = 0;
  for (const t of tests) {
    try {
      await t.fn();
    } catch (err) {
      failed++;
      console.log("FAIL " + t.name + ": " + err.message + (err.stack && !(err.message || "").includes("got") ? "\n" + err.stack : ""));
    }
  }
  console.log(`${tests.length} tests, ${failed} failed`);
  process.exit(failed ? 1 : 0);
})();
