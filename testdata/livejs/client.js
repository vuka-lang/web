// Tests of live.js's client components (@ui.Client): a mount's program
// loaded by its hash, its spots bound to it, following its states and its
// props, helpers' twins, and Go's formatting, in node over dom.js:
// node client.js live.js
"use strict";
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

const open1 = { s: "c1:open:1", i: false };
const prog = {
  v: 1, p: ["Total", "Row"], st: ["open"],
  s: [
    ["x", ["*", ["p", "Total"], 2]],
    ["x", ["!", ["st", "open"]]],
    ["x", [".", ["p", "Row"], "name", ""]],
    ["x", ["+", [".", ["p", "Row"], "name", ""], "!"]],
    ["x", ["&&", ["st", "open"], [">", ["p", "Total"], 3]]],
  ],
};
const mount = (p, h) => j({ c: "h1", ...(h ? { h } : {}), p, st: { open: open1 } });
const body = (p) => `<div id="m" data-vk-c='${mount(p)}'>
  <span id="t"><vk-t data-vk-b='${j({ c: 0 })}'>${p.Total * 2}</vk-t></span>
  <b id="b" hidden data-vk-b-hidden='${j({ c: 1 })}' title="${p.Row.name}!" data-vk-b-title='${j({ c: 3 })}'>x</b>
  <i id="i" data-vk-b-data-on='${j({ c: 4 })}'></i>
  <button id="tog" data-vk-js-click='${j([["state_toggle", open1]])}'></button></div>`;

async function loaded(p, program = prog) {
  const f = p.fetches.find((f) => f.url === "http://test/_vuka/p/h1.json");
  if (!f) throw new Error("no fetch of the program: " + p.fetches.map((f) => f.url).join(", "));
  p.reply(f, { body: JSON.stringify(program), headers: { "content-type": "application/json" } });
  await settle();
}

test("spots keep the server's markup until the program loads, then follow states", async () => {
  const p = page(file, body({ Total: 4, Row: { name: "Ann" } }));
  p.fire("#tog", "click"); // before the program: the spots stay as rendered
  eq([p.$("#t").textContent, p.$("#b").hasAttribute("hidden")], ["8", true], "before");
  await loaded(p);
  eq([p.$("#t").textContent, p.$("#b").hasAttribute("hidden"), p.$("#i").hasAttribute("data-on"), p.$("#b").getAttribute("title")], ["8", false, true, "Ann!"], "bound: open after the click");
  p.fire("#tog", "click");
  eq([p.$("#b").hasAttribute("hidden"), p.$("#i").hasAttribute("data-on")], [true, false], "closed");
  eq(p.fetches.length, 1, "one fetch");
});

test("props follow vuka.client.props and a mount the server renders again", async () => {
  const p = page(file, body({ Total: 4, Row: { name: "Ann" } }));
  await loaded(p);
  p.window.vuka.client.props(p.$("#m"), { Total: 1, Row: { name: "Bo" } });
  eq([p.$("#t").textContent, p.$("#b").getAttribute("title")], ["2", "Bo!"], "set");
  p.window.vuka.client.props(p.$("#m"), { Total: 5, Row: {} });
  eq([p.$("#t").textContent, p.$("#b").getAttribute("title")], ["10", "!"], "a field JSON leaves out reads its zero");
});

test("a live patch's new mount brings new props, and the browser's states stay", async () => {
  const html = (p) => `<div data-vk-id="c1">${body(p)}</div>`;
  const p = page(file, html({ Total: 4, Row: { name: "Ann" } }), { live: true });
  p.ws().onopen();
  p.server({ type: "render", ref: 1, html: html({ Total: 4, Row: { name: "Ann" } }) });
  await loaded(p);
  p.fire("#tog", "click");
  p.server({ type: "patch", ref: 2, updates: [{ id: "c1", html: html({ Total: 7, Row: { name: "Cy" } }) }] });
  eq([p.$("#t").textContent, p.$("#b").getAttribute("title"), p.$("#b").hasAttribute("hidden"), p.$("#i").hasAttribute("data-on")], ["14", "Cy!", false, true], "patched");
});

test("a live parent's props patch over the render tree: new values, a keyed list's steps", async () => {
  const tp = { v: 1, p: ["Title", "Tasks"], lk: { Tasks: ["id"] }, s: [["x", ["len", ["p", "Tasks"]]], ["x", ["p", "Title"]], ["x", [".", ["idx", ["p", "Tasks"], 0, null], "name", ""]]] };
  const ts = [1, 2, 3, 4].map((id) => ({ id, name: "t" + id }));
  const attr = (p) => ' data-vk-c="' + j({ c: "h1", p }).replace(/'/g, "&#39;").replace(/"/g, "&#34;") + '"';
  const frame = { t: 0, s: ['<section id="m"', '><b id="n"><vk-t data-vk-b="{&#34;c&#34;:0}">', '</vk-t></b><i id="t"><vk-t data-vk-b="{&#34;c&#34;:1}">', '</vk-t></i><u id="f"><vk-t data-vk-b="{&#34;c&#34;:2}">', "</vk-t></u></section>"], d: [attr({ Title: "a", Tasks: ts }), "4", "a", "t1"] };
  const p = page(file, "<section id=\"m\"></section>", { live: true });
  p.ws().onopen();
  p.server({ type: "render", ref: 1, v: 2, trees: [{ id: "c0", full: true, tree: frame }] });
  await loaded(p, tp);
  const props = () => JSON.parse(p.$("#m").getAttribute("data-vk-c")).p;
  const shown = () => ["#n", "#t", "#f"].map((s) => p.$(s).textContent);
  eq(shown(), ["4", "a", "t1"], "rendered");
  p.server({ type: "patch", ref: 2, trees: [{ id: "c0", tree: { u: { 0: { cp: { Tasks: { k: [-1, 3, { m: 0, u: { id: 1, name: "one" } }, { n: { id: 9, name: "t9" } }] } } } } } }] });
  eq(props().Tasks.map((t) => t.id), [2, 3, 4, 1, 9], "the steps' order");
  eq(props().Tasks[3].name, "one", "a moved item's new value");
  eq(shown(), ["5", "a", "t2"], "the spots follow");
  p.server({ type: "patch", ref: 3, trees: [{ id: "c0", tree: { u: { 0: { cp: { Title: { v: "b" } } } } } }] });
  eq([shown(), props().Tasks.length], [["5", "b", "t2"], 5], "a value, the list kept");
  p.server({ type: "patch", ref: 4, trees: [{ id: "c0", tree: { u: { 0: attr({ Title: "c", Tasks: [] }) } } }] });
  eq(shown(), ["0", "c", ""], "the mount sent whole");
});

test("a nested client component takes its props from the outer's inputs, and a live patch's mount after", async () => {
  const outer = { v: 1, p: ["N"], st: ["open"], s: [["x", ["p", "N"]], ["comp", { Total: ["*", ["p", "N"], 2], On: ["st", "open"] }]] };
  const inner = { v: 1, p: ["Total", "On", "Name"], s: [["x", ["p", "Total"]], ["x", ["p", "On"]], ["x", ["p", "Name"]]] };
  const html = (n, on, name) => `<div data-vk-id="c1"><main id="o" data-vk-c='${j({ c: "h1", p: { N: n }, st: { open: open1 } })}'><b id="n"><vk-t data-vk-b='${j({ c: 0 })}'>${n}</vk-t></b>` +
    `<section id="i" data-vk-c='${j({ c: "h2", o: 1, p: { Total: n * 2, On: on, Name: name } })}'><vk-t id="t" data-vk-b='${j({ c: 0 })}'>${n * 2}</vk-t><vk-t id="on" data-vk-b='${j({ c: 1 })}'>${on}</vk-t><vk-t id="nm" data-vk-b='${j({ c: 2 })}'>${name}</vk-t></section>` +
    `<button id="tog" data-vk-js-click='${j([["state_toggle", open1]])}'></button></main></div>`;
  const p = page(file, html(2, false, "a"), { live: true });
  p.ws().onopen();
  p.server({ type: "render", ref: 1, html: html(2, false, "a") });
  for (const [h, prog] of [["h2", inner], ["h1", outer]]) {
    const f = p.fetches.find((f) => f.url === `http://test/_vuka/p/${h}.json`);
    if (!f) throw new Error("no fetch of " + h);
    p.reply(f, { body: JSON.stringify(prog), headers: { "content-type": "application/json" } });
    await settle();
  }
  const shown = () => ["#n", "#t", "#on", "#nm"].map((s) => p.$(s).textContent);
  eq(shown(), ["2", "4", "false", "a"], "bound");
  p.fire("#tog", "click");
  eq(shown(), ["2", "4", "true", "a"], "the outer's state reaches the inner's prop");
  p.window.vuka.client.props(p.$("#o"), { N: 5 });
  eq(shown(), ["5", "10", "true", "a"], "the outer's prop reaches the inner's");
  p.server({ type: "patch", ref: 2, updates: [{ id: "c1", html: html(7, true, "b") }] });
  eq(shown(), ["7", "14", "true", "b"], "a live patch: both mounts the server's, the inner's own prop too");
  p.fire("#tog", "click");
  eq(shown(), ["7", "14", "false", "b"], "still fed after the patch");
});

test("helpers: the twins load once, from the mount's tag", async () => {
  const hp = { v: 1, p: ["Total"], h: ["app.Money"], s: [["x", ["call", "app.Money", ["p", "Total"]]]] };
  const b = (t) => `<p id="m" data-vk-c='${j({ c: "h1", h: "tg", p: { Total: t } })}'><vk-t id="t" data-vk-b='${j({ c: 0 })}'>$${t / 100}</vk-t></p>`;
  const p = page(file, b(250));
  await loaded(p, hp);
  const s = p.doc.head.querySelector("script");
  eq(s && s.src, "http://test/_vuka/h/tg.js", "the twins' script");
  p.window.vuka.helper("app.Money", (c) => "$" + c / 100);
  s.onload();
  await settle();
  eq(p.$("#t").textContent, "$2.5", "bound");
  p.window.vuka.client.props(p.$("#m"), { Total: 300 });
  eq(p.$("#t").textContent, "$3", "followed");
});

test("derived twins: a program's hd, no script; a hand twin wins", async () => {
  const plural = [["0", "1"], ["?", ["==", ["l", "0"], 1], ["+", "1 ", ["l", "1"]], ["+", ["+", ["itoa", ["l", "0"]], " "], ["+", ["l", "1"], "s"]]]];
  const cut = [["0", "1"], ["?", ["<=", ["len", ["runes", ["l", "0"]]], ["l", "1"]], ["l", "0"], ["+", ["rstr", ["slice", ["runes", ["l", "0"]], 0, ["l", "1"]]], "…"]]];
  const dp = { v: 1, p: ["N", "S"], h: ["app.Plural", "app.Cut"], hd: { "app.Plural": plural, "app.Cut": cut },
    s: [["x", ["call", "app.Plural", ["p", "N"], "item"]], ["x", ["call", "app.Cut", ["p", "S"], 3]], ["x", ["chr", ["idx", ["runes", ["p", "S"]], 0, 0]]]] };
  const b = `<p id="m" data-vk-c='${j({ c: "h1", h: "tg", p: { N: 1, S: "日本語です" } })}'><vk-t id="a" data-vk-b='${j({ c: 0 })}'>1 item</vk-t> <vk-t id="b" data-vk-b='${j({ c: 1 })}'></vk-t> <vk-t id="c" data-vk-b='${j({ c: 2 })}'></vk-t></p>`;
  const p = page(file, b);
  await loaded(p, dp);
  eq(p.doc.head.querySelector("script"), null, "no twins' script");
  eq([p.$("#a").textContent, p.$("#b").textContent, p.$("#c").textContent], ["1 item", "日本語…", "日"], "bound");
  p.window.vuka.client.props(p.$("#m"), { N: 3, S: "ab" });
  eq([p.$("#a").textContent, p.$("#b").textContent, p.$("#c").textContent], ["3 items", "ab", "a"], "followed");
  const q = page(file, b);
  q.window.vuka.helper("app.Plural", () => "hand");
  await loaded(q, dp);
  eq(q.$("#a").textContent, "hand", "the hand twin");
});

test("a class switched by spots: each name its own slot", async () => {
  const cp = { v: 1, p: ["On"], st: ["open"], s: [["x", ["p", "On"]], ["x", ["st", "open"]]] };
  const p = page(file, `<p id="m" class="card" data-vk-c='${j({ c: "h1", p: { On: false }, st: { open: open1 } })}' data-vk-b-class='${j(["class", { card: true, on: { c: 0 }, open: { c: 1 } }])}'><button id="tog" data-vk-js-click='${j([["state_toggle", open1]])}'></button></p>`);
  await loaded(p, cp);
  p.fire("#tog", "click");
  eq(p.$("#m").className, "card open", "a state");
  p.window.vuka.client.props(p.$("#m"), { On: true });
  eq(p.$("#m").className, "card open on", "a prop");
});

test("Go's numbers: division, conversion, fmt's floats, strconv's fixed", async () => {
  const cases = [
    [["idiv", -7, 2], -3], [["%", -7, 2], -1], [["int", -2.7], -2], [["itoa", 42], "42"],
    [["ftoa", 1234567], "1.234567e+06"], [["ftoa", 100000], "100000"], [["ftoa", 0.0001], "0.0001"], [["ftoa", 0.00001], "1e-05"],
    [["ftoa", 1.5], "1.5"], [["ftoa", -2.25], "-2.25"], [["ftoa", 3], "3"], [["ftoa", 1e21], "1e+21"], [["ftoa", 123456789012], "1.23456789012e+11"],
    [["fixed", 0.5, 0], "0"], [["fixed", 2.5, 0], "2"], [["fixed", -0.001, 2], "-0.00"], [["fixed", 1.005, 2], "1.00"], [["fixed", 1234.5678, 2], "1234.57"], [["fixed", 3, 1], "3.0"],
    [["idx", ["p", "L"], 1, ""], "b"], [["idx", ["p", "L"], 5, ""], ""], [["idx", ["p", "M"], "k", 0], 3], [["idx", ["p", "M"], "constructor", 0], 0],
  ];
  const np = { v: 1, p: ["L", "M"], s: cases.map(([x]) => ["x", x]) };
  const p = page(file, `<div data-vk-c='${j({ c: "h1", p: { L: ["a", "b"], M: { k: 3 } } })}'>${cases.map((_, i) => `<vk-t id="c${i}" data-vk-b='${j({ c: i })}'></vk-t>`).join("")}</div>`);
  await loaded(p, np);
  eq(cases.map((_, i) => p.$("#c" + i).textContent), cases.map(([, w]) => String(w)));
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
