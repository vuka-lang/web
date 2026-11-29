// Tests of live.js's client frames (client-components.md §5, step 2): a
// branch's arms swapped whole, a keyed range's items keeping their
// elements, identity across a live patch and a resume, the effects of
// markup a frame puts in, and the dev verifier, in node over dom.js:
// node clientframes.js live.js
"use strict";
const { page } = require("./dom.js");
const file = process.argv[2];
const tests = [];
const test = (name, fn) => tests.push({ name, fn });
const j = (v) => JSON.stringify(v).replace(/&/g, "&amp;").replace(/'/g, "&#39;");
const settle = () => new Promise((r) => setImmediate(r));
const esc = (s) => String(s).replace(/&/g, "&amp;").replace(/</g, "&lt;").replace(/>/g, "&gt;").replace(/"/g, "&#34;").replace(/'/g, "&#39;");

function eq(got, want, what) {
  const g = JSON.stringify(got), w = JSON.stringify(want);
  if (g !== w) throw new Error(`${what || "value"}\n   got  ${g}\n   want ${w}`);
}

// The program a component like this compiles to, in the form ui serves it:
//
//	<div>if open { <p>{Title}</p> } else { <p>shut</p> }
//	<ul>for _, r := range Rows { <li key={r.id} data-n={r.n}>{r.name}</li> }</ul></div>
const open1 = { s: "c1:open:1", i: true };
const prog = {
  v: 1, p: ["Title", "Rows"], st: ["open"],
  s: [
    ["if", [[["st", "open"], { s: ['<p data-vk-br="c0.0">', "</p>"], d: [["t", ["p", "Title"]]] }], [null, { s: ['<p data-vk-br="c0.1">shut</p>'], d: [] }]]],
    ["for", ["p", "Rows"], null, "r#1", { s: ["<li", "", "", ">", "</li>"], d: [null, ["a", "data-n", [".", ["l", "r#1"], "n", 0]], ["a", "data-vk-key", [".", ["l", "r#1"], "id", 0]], ["t", [".", ["l", "r#1"], "name", ""]]] }],
  ],
};
const arm = (open, title) => open ? `<p data-vk-br="c0.0">${esc(title)}</p>` : `<p data-vk-br="c0.1">shut</p>`;
const items = (rows) => rows.map((r) => `<li data-n="${r.n}" data-vk-key="${r.id}">${esc(r.name)}</li>`).join("");
const comp = (p, open = true, id = "m") => `<div id="${id}" data-vk-c='${j({ c: "h1", p, st: { open: { ...open1, i: open } } })}'><!--vk-c:0-->${arm(open, p.Title)}<!--/vk-c--><ul id="ul"><!--vk-c:1-->${items(p.Rows)}<!--/vk-c--></ul><button id="tog" data-vk-js-click='${j([["state_toggle", open1]])}'></button></div>`;
const rows = (...ids) => ids.map((id) => ({ id, name: "row " + id, n: id * 10 }));

async function loaded(p, program = prog) {
  const f = p.fetches.find((f) => f.url === "http://test/_vuka/p/h1.json");
  if (!f) throw new Error("no fetch of the program: " + p.fetches.map((f) => f.url).join(", "));
  p.reply(f, { body: JSON.stringify(program), headers: { "content-type": "application/json" } });
  await settle();
}
const lis = (p) => [...p.$("#ul").children];
const keys = (p) => lis(p).map((li) => li.getAttribute("data-vk-key"));
const marked = (p) => { lis(p).forEach((li) => { li.__was = li.getAttribute("data-vk-key"); }); };

test("a keyed range keeps each item's element as the list moves: insertion, removal, reorder, empty", async () => {
  const p = page(file, comp({ Title: "Orders", Rows: rows(1, 2, 3) }));
  await loaded(p);
  const before = new Map(lis(p).map((li) => [li.getAttribute("data-vk-key"), li]));
  marked(p);
  p.window.vuka.client.props(p.$("#m"), { Title: "Orders", Rows: rows(3, 4, 1) });
  eq(keys(p), ["3", "4", "1"], "reordered, 4 in, 2 out");
  eq([lis(p)[0] === before.get("3"), lis(p)[2] === before.get("1"), lis(p)[1].__was], [true, true, undefined], "3 and 1 the same elements, 4 a new one");
  eq(lis(p)[1].outerHTML, '<li data-n="40" data-vk-key="4">row 4</li>', "the new item's markup");
  p.window.vuka.client.props(p.$("#m"), { Title: "Orders", Rows: [] });
  eq(keys(p), [], "empty");
  eq(p.$("#ul").childNodes.map((n) => n.nodeType), [8, 8], "the frame's marks stay");
  p.window.vuka.client.props(p.$("#m"), { Title: "Orders", Rows: rows(1) });
  eq(keys(p), ["1"], "back from empty");
  eq(p.logs.filter((l) => l.startsWith("warn") || l.startsWith("error")), [], "no warnings");
});

test("a branch's arms replace each other whole; an arm kept is morphed in place", async () => {
  const p = page(file, comp({ Title: "Orders", Rows: [] }));
  await loaded(p);
  const first = p.$("#m").querySelector("p");
  p.window.vuka.client.props(p.$("#m"), { Title: "Users", Rows: [] });
  eq([p.$("#m").querySelector("p") === first, first.textContent], [true, "Users"], "the same arm: morphed");
  p.fire("#tog", "click");
  const shut = p.$("#m").querySelector("p");
  eq([shut === first, shut.outerHTML], [false, '<p data-vk-br="c0.1">shut</p>'], "the other arm: a new element, though the same tag");
  p.fire("#tog", "click");
  eq([p.$("#m").querySelector("p") === shut, p.$("#m").querySelector("p").textContent], [false, "Users"], "and back");
});

test("a branch and each item keep their identity across a live patch and a resume's render", async () => {
  const html = (p, open) => `<div data-vk-id="c1">${comp(p, open)}</div>`;
  const state = { Title: "Orders", Rows: rows(1, 2) };
  const p = page(file, html(state, true), { live: true });
  p.ws().onopen();
  p.server({ type: "render", ref: 1, html: html(state, true) });
  await loaded(p);
  const arm0 = p.$("#m").querySelector("p"), li1 = lis(p)[0];
  // the server renders what the browser shows: nothing is replaced
  p.server({ type: "patch", ref: 2, updates: [{ id: "c1", html: html(state, true) }] });
  eq([p.$("#m").querySelector("p") === arm0, lis(p)[0] === li1], [true, true], "a patch of the same markup");
  // the connection drops and the page resumes: the server's first render
  // again is the browser's
  p.ws().onclose({ code: 1006 });
  await settle();
  p.tick(30000);
  eq(p.sockets.length, 2, "reconnected");
  {
    p.ws().onopen();
    p.server({ type: "render", ref: 3, html: html(state, true) });
  }
  eq([p.$("#m").querySelector("p") === arm0, lis(p)[0] === li1], [true, true], "a resume's render");
  // the server's new props move the items: they keep their elements
  p.server({ type: "patch", ref: 4, updates: [{ id: "c1", html: html({ Title: "Orders", Rows: rows(2, 1) }, true) }] });
  eq([keys(p), lis(p)[1] === li1], [["2", "1"], true], "the patch's order");
  // and the browser renders from there on
  p.fire("#tog", "click");
  eq(p.$("#m").querySelector("p").textContent, "shut", "the browser's again");
});

test("what a frame puts in gets its bindings and effects after it is in place, in order", async () => {
  // an item whose markup is the server's (a mount value): a binding of a
  // state, which attaches once the item is in the page
  const sp = {
    v: 1, p: ["Rows"], st: ["open"],
    s: [["for", ["p", "Rows"], null, "r#0", { s: ["<li", "", ">", "</li>"], d: [null, ["a", "data-vk-key", [".", ["l", "r#0"], "id", 0]], ["k", 0]] }]],
  };
  const k = `<b data-vk-b-hidden='${j(["!", open1])}'>x</b>`;
  const body = (rs) => `<div id="m" data-vk-c='${j({ c: "h1", p: { Rows: rs }, st: { open: open1 }, k: [k] })}'><ul id="ul"><!--vk-c:0-->${rs.map((r) => `<li data-vk-key="${r.id}">${k}</li>`).join("")}<!--/vk-c--></ul><button id="tog" data-vk-js-click='${j([["state_toggle", open1]])}'></button></div>`;
  const p = page(file, body([{ id: 1 }]));
  const order = [];
  p.doc.addEventListener("vk:patched", (e) => { if (e.detail && e.detail.client) order.push("patched:" + keys(p).join(",") + ":" + p.$("#ul").querySelectorAll("b").length); });
  await loaded(p, sp);
  p.window.vuka.client.props(p.$("#m"), { Rows: [{ id: 1 }, { id: 2 }] });
  eq(order, ["patched:1,2:2"], "the effects ran once, the items in place");
  const bs = () => [...p.$("#ul").querySelectorAll("b")].map((b) => b.hasAttribute("hidden"));
  eq(bs(), [false, false], "the new item's binding attached");
  p.fire("#tog", "click");
  eq(bs(), [true, true], "both follow the state");
});

test("the dev verifier asks the server for the same inputs and reports a difference", async () => {
  const p = page(file, comp({ Title: "Orders", Rows: rows(1) }));
  p.window.__vkVerify = true;
  const fails = [];
  p.window.__vkVerifyFail = (m) => fails.push(m);
  await loaded(p);
  p.window.vuka.client.props(p.$("#m"), { Title: "Users", Rows: rows(1) });
  const posts = () => p.fetches.filter((f) => f.url === "http://test/_vuka/p/h1.json" && f.method === "POST");
  eq(posts().length, 1, "one render asked for");
  eq(JSON.parse(posts()[0].body), { p: { Title: "Users", Rows: rows(1) }, st: { open: true } }, "the inputs");
  p.reply(posts()[0], { body: comp({ Title: "Users", Rows: rows(1) }), headers: { "content-type": "text/html" } });
  await settle();
  eq(fails, [], "the same render");
  p.window.vuka.client.props(p.$("#m"), { Title: "Posts", Rows: rows(1) });
  p.reply(posts()[1], { body: comp({ Title: "Drift", Rows: rows(1) }), headers: { "content-type": "text/html" } });
  await settle();
  eq([fails.length, /a compiler bug/.test(fails[0] || "")], [1, true], "a drift is reported");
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
