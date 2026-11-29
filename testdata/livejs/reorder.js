// Tests of live.js's keyed reorders for client components: the browser's
// own (key map → longest increasing run → backward inserts), and a list
// prop's server steps applied without a diff, in node over dom.js:
// node reorder.js live.js
"use strict";
const { page } = require("./dom.js");
const file = process.argv[2];
const tests = [];
const test = (name, fn) => tests.push({ name, fn });

function eq(got, want, what) {
  const g = JSON.stringify(got), w = JSON.stringify(want);
  if (g !== w) throw new Error(`${what || "value"}\n   got  ${g}\n   want ${w}`);
}

// rand is a seeded generator, so a failure reproduces.
function rand(seed) {
  let s = seed >>> 0;
  return () => { s = (s * 1664525 + 1013904223) >>> 0; return s / 2 ** 32; };
}
const shuffle = (xs, r) => { const a = xs.slice(); for (let i = a.length - 1; i > 0; i--) { const j = Math.floor(r() * (i + 1)); [a[i], a[j]] = [a[j], a[i]]; } return a; };

// lisLen is the length of a longest increasing run of xs, by brute force
// over small inputs: the fewest rows a reorder leaves in place.
function lisLen(xs) {
  const best = xs.map(() => 1);
  for (let i = 0; i < xs.length; i++) for (let j = 0; j < i; j++) if (xs[j] < xs[i]) best[i] = Math.max(best[i], best[j] + 1);
  return xs.length ? Math.max(...best) : 0;
}

// setup is a page with a list of rows keyed by keys, between a head and a
// tail the reorder must leave alone, and a count of the inserts it makes.
function setup(keys) {
  const p = page(file, `<ul id="l"><li id="head">h</li>${keys.map((k) => `<li data-k="${k}">${k}</li>`).join("")}<li id="tail">t</li></ul>`);
  const ul = p.$("#l"), ins = ul.insertBefore.bind(ul);
  const st = { p, ul, inserts: 0, made: 0 };
  ul.insertBefore = (n, ref) => { st.inserts++; return ins(n, ref); };
  st.rows = () => Array.from(ul.children).slice(1, -1);
  st.make = (k) => { st.made++; const li = p.doc.createElement("li"); li.setAttribute("data-k", k); li.textContent = k; return li; };
  return st;
}
const keysOf = (st) => st.rows().map((r) => r.getAttribute("data-k"));

// check reorders keys to next and checks the result: the rows in next's
// order between head and tail, each kept key's element the same one, a new
// key's made once, and the moves the fewest — the rows kept minus a
// longest run of them already in order.
function check(keys, next, what) {
  const st = setup(keys);
  const before = new Map(st.rows().map((r) => [r.getAttribute("data-k"), r]));
  const out = st.p.window.vuka.client.reorder(st.ul, st.rows(), keys, next, (j) => st.make(next[j]), st.p.$("#tail"));
  eq(keysOf(st), next, what + ": order");
  eq(out.map((r) => r.getAttribute("data-k")), next, what + ": rows returned");
  eq([st.ul.children[0].id, st.ul.children[st.ul.children.length - 1].id], ["head", "tail"], what + ": head and tail");
  for (const r of st.rows()) {
    const k = r.getAttribute("data-k");
    if (before.has(k) && before.get(k) !== r) throw new Error(what + ": key " + k + " got a new element");
  }
  const kept = next.filter((k) => before.has(k)), oldAt = new Map(keys.map((k, i) => [k, i]));
  const fresh = next.length - kept.length;
  eq(st.made, fresh, what + ": rows made");
  eq(st.inserts, kept.length - lisLen(kept.map((k) => oldAt.get(k))) + fresh, what + ": inserts");
}

test("insertion: at the front, the middle, the end, into empty", () => {
  check(["a", "b", "c"], ["x", "a", "b", "c"], "front");
  check(["a", "b", "c"], ["a", "x", "b", "y", "c"], "middle");
  check(["a", "b", "c"], ["a", "b", "c", "x", "y"], "end");
  check([], ["x", "y"], "empty");
});

test("removal: one, several, all", () => {
  check(["a", "b", "c", "d"], ["a", "c", "d"], "one");
  check(["a", "b", "c", "d", "e"], ["b", "d"], "several");
  check(["a", "b", "c"], [], "all");
});

test("swap: neighbours, the ends", () => {
  check(["a", "b", "c", "d"], ["b", "a", "c", "d"], "neighbours");
  check(["a", "b", "c", "d"], ["d", "b", "c", "a"], "ends");
});

test("reverse", () => {
  check(["a", "b", "c", "d", "e", "f"], ["f", "e", "d", "c", "b", "a"], "reverse");
  check(["a"], ["a"], "one");
});

test("shuffles, with rows coming and going", () => {
  const r = rand(7);
  for (let t = 0; t < 300; t++) {
    const n = Math.floor(r() * 12), keys = Array.from({ length: n }, (_, i) => "k" + i);
    let next = shuffle(keys, r).filter(() => r() > 0.25);
    for (let k = 0; k < Math.floor(r() * 4); k++) next.splice(Math.floor(r() * (next.length + 1)), 0, "n" + t + "_" + k);
    check(keys, next, "shuffle " + t + " " + JSON.stringify([keys, next]));
  }
});

// stepsOf is what ui's listSteps writes for old → next, built here the same
// way (keep runs, skips, moves, new items) so the browser side is tested
// against the format, not the server's plan.
function stepsOf(old, next, changed = new Set()) {
  const at = new Map(old.map((k, i) => [k, i])), from = next.map((k) => at.has(k) ? at.get(k) : -1);
  const tails = [], prev = [];
  from.forEach((x, j) => {
    if (x < 0) return;
    let lo = 0, hi = tails.length;
    while (lo < hi) { const m = (lo + hi) >> 1; if (from[tails[m]] < x) lo = m + 1; else hi = m; }
    prev[j] = lo ? tails[lo - 1] : -1;
    tails[lo] = j;
  });
  const stay = from.map(() => false);
  for (let j = tails.length ? tails[tails.length - 1] : -1; j >= 0; j = prev[j]) stay[j] = true;
  const out = [];
  let cur = 0;
  const keep = () => { if (typeof out[out.length - 1] === "number" && out[out.length - 1] > 0) out[out.length - 1]++; else out.push(1); };
  from.forEach((i, j) => {
    const v = { k: next[j], v: changed.has(next[j]) ? 2 : 1 };
    if (i < 0) out.push({ n: v });
    else if (stay[j]) {
      if (i > cur) out.push(-(i - cur));
      changed.has(next[j]) ? out.push({ u: v }) : keep();
      cur = i + 1;
    } else out.push(changed.has(next[j]) ? { m: i, u: v } : { m: i });
  });
  return out;
}

test("server steps: a list prop's values as the server's patch says, no diff", () => {
  const r = rand(11), c = page(file, "<ul></ul>").window.vuka.client;
  for (let t = 0; t < 300; t++) {
    const n = Math.floor(r() * 10), keys = Array.from({ length: n }, (_, i) => "k" + i);
    const next = shuffle(keys, r).filter(() => r() > 0.2);
    if (r() > 0.5) next.splice(Math.floor(r() * (next.length + 1)), 0, "new" + t);
    const changed = new Set(next.filter(() => r() > 0.7));
    const steps = stepsOf(keys, next, changed), what = "steps " + t + " " + JSON.stringify([keys, next, steps]);
    const vals = c.stepped(keys.map((k) => ({ k, v: 1 })), steps);
    eq(vals.map((x) => x.k), next, what + ": order");
    eq(vals.map((x) => x.v), next.map((k) => changed.has(k) ? 2 : 1), what + ": changed values");
  }
});

// A keyed range of a client component (step 2's for frame) the browser
// reorders: its rows keep their elements and move the fewest.
const j = (v) => JSON.stringify(v).replace(/&/g, "&amp;").replace(/'/g, "&#39;");
const prog = { v: 1, p: ["Rows"], s: [["for", ["p", "Rows"], null, "r#1", { s: ["<li", "", ">", "</li>"], d: [null, ["a", "data-vk-key", [".", ["l", "r#1"], "id", 0]], ["t", [".", ["l", "r#1"], "name", ""]]] }]] };
const items = (ids) => ids.map((id) => `<li data-vk-key="${id}">row ${id}</li>`).join("");
const comp = (ids) => `<div id="m" data-vk-c='${j({ c: "h1", p: { Rows: ids.map((id) => ({ id, name: "row " + id })) } })}'><ul id="ul"><!--vk-c:0-->${items(ids)}<!--/vk-c--></ul></div>`;

test("a range the browser reorders: the rows keep their elements, the fewest move", async () => {
  const r = rand(5);
  for (let t = 0; t < 40; t++) {
    const ids = Array.from({ length: 1 + Math.floor(r() * 8) }, (_, i) => i + 1);
    const p = page(file, comp(ids));
    const f = p.fetches.find((f) => f.url.endsWith("/_vuka/p/h1.json"));
    p.reply(f, { body: JSON.stringify(prog), headers: { "content-type": "application/json" } });
    await new Promise((ok) => setImmediate(ok));
    const ul = p.$("#ul"), ins = ul.insertBefore.bind(ul);
    let inserts = 0;
    ul.insertBefore = (n, ref) => { inserts++; return ins(n, ref); };
    const before = new Map([...ul.children].map((li) => [li.getAttribute("data-vk-key"), li]));
    const next = shuffle(ids, r).filter(() => r() > 0.15);
    p.window.vuka.client.props(p.$("#m"), { Rows: next.map((id) => ({ id, name: "row " + id })) });
    const what = "reorder " + JSON.stringify([ids, next]);
    eq([...ul.children].map((li) => +li.getAttribute("data-vk-key")), next, what + ": order");
    for (const li of ul.children) if (before.get(li.getAttribute("data-vk-key")) !== li) throw new Error(what + ": a row got a new element");
    eq(inserts, next.length - lisLen(next.map((id) => ids.indexOf(id))), what + ": inserts");
    eq(p.logs.filter((l) => l.startsWith("warn") || l.startsWith("error")), [], what + ": no warnings");
  }
});

(async () => {
  let failed = 0;
  for (const t of tests) {
    try {
      await t.fn();
    } catch (err) {
      failed++;
      console.log("FAIL " + t.name + ": " + err.message);
    }
  }
  console.log(`${tests.length} tests, ${failed} failed`);
  process.exit(failed ? 1 : 0);
})();
