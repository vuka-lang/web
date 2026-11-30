// Tests of live.js's client components inside frames (client-components.md
// §11, step 6): rows the browser makes, the inner component and all, are
// the server's render of the same inputs byte for byte; they keep their
// instances as the list moves, across a resume, and when the server
// renders them. The cases are a Go render's (TestLiveJSClientComps).
// node clientcomps.js live.js cases.json
"use strict";
const fs = require("fs");
const { page } = require("./dom.js");
const [file, casesFile] = process.argv.slice(2);
const { cases, programs } = JSON.parse(fs.readFileSync(casesFile, "utf8"));
const tests = [];
const test = (name, fn) => tests.push({ name, fn });
const settle = () => new Promise((r) => setImmediate(r));

function eq(got, want, what) {
  const g = JSON.stringify(got), w = JSON.stringify(want);
  if (g !== w) throw new Error(`${what || "value"}\n   got  ${g}\n   want ${w}`);
}
const unesc = (s) => s.replace(/&#34;/g, '"').replace(/&lt;/g, "<").replace(/&gt;/g, ">").replace(/&#39;/g, "'").replace(/&amp;/g, "&");
const mountOf = (html) => JSON.parse(unesc(/data-vk-c="([^"]*)"/.exec(html)[1]));
// as is the case's markup with its outer's place made the page's: each
// render names the outer instance afresh
const as = (name, scope) => cases[name].split(mountOf(cases[name]).i).join(scope);
const inner = (html) => html.slice(html.indexOf(">") + 1, html.lastIndexOf("</ul>"));

async function loaded(p) {
  for (let i = 0; i < 3; i++) {
    for (const f of p.fetches.filter((f) => f.url.includes("/_vuka/p/") && !f.done)) {
      f.done = true;
      p.reply(f, { body: programs[/\/p\/([^/]+)\.json$/.exec(f.url)[1]], headers: { "content-type": "application/json" } });
      await settle();
    }
  }
}
async function at(name, opts) {
  const p = page(file, `<main>${cases[name]}</main>`, opts);
  await loaded(p);
  return p;
}
const root = (p) => p.$("#m");
const scope = (p) => mountOf(root(p).outerHTML).i;
const props = (name) => mountOf(cases[name]).p;
const to = (p, name) => p.window.vuka.client.props(root(p), props(name));
const lis = (p) => [...root(p).children];
const keys = (p) => lis(p).map((li) => li.getAttribute("data-vk-key"));
const quiet = (p) => eq(p.logs.filter((l) => l.startsWith("warn") || l.startsWith("error")), [], "no warnings");

test("rows the browser makes are the server's render of the same inputs", async () => {
  for (const [from, want] of [["none", "two"], ["one", "three"], ["three", "moved"], ["three", "less"], ["two", "odd"], ["odd", "none"]]) {
    const p = await at(from);
    to(p, want);
    eq(inner(root(p).outerHTML), inner(as(want, scope(p))), `${from} → ${want}`);
    quiet(p);
  }
});

test("a made row's inner component is bound: its handlers, its states, its spots", async () => {
  const p = await at("none");
  to(p, "two");
  const span = () => lis(p)[1].querySelector("span");
  eq(span().hasAttribute("hidden"), false, "shown");
  p.fire(lis(p)[1].querySelector("button"), "click");
  eq([span().hasAttribute("hidden"), lis(p)[0].querySelector("span").hasAttribute("hidden")], [true, false], "its own state, no other row's");
  const mount = mountOf(span().outerHTML);
  eq(mount.st.on.s.startsWith(scope(p) + "/1/2:"), true, "its state named by its place");
  quiet(p);
});

test("a row keeps its instance as the list moves, and when it comes back its state", async () => {
  const p = await at("three");
  const before = new Map(lis(p).map((li) => [li.getAttribute("data-vk-key"), [li, li.querySelector("span")]]));
  p.fire(lis(p)[1].querySelector("button"), "click");
  to(p, "moved");
  eq(keys(p), ["3", "1", "2"], "the new order");
  eq(lis(p).map((li) => before.get(li.getAttribute("data-vk-key"))[0] === li && before.get(li.getAttribute("data-vk-key"))[1] === li.querySelector("span")), [true, true, true], "the same rows, the same instances");
  eq(lis(p).map((li) => li.querySelector("span").hasAttribute("hidden")), [false, false, true], "row 2's state went with it");
  to(p, "less");
  eq(keys(p), ["1", "3"], "row 2 removed");
  to(p, "three");
  eq([keys(p), lis(p)[1].querySelector("span").hasAttribute("hidden")], [["1", "2", "3"], true], "row 2 made again: its place names the same state");
  quiet(p);
});

test("a fed prop changes a shown instance through its mount, its pending effects kept", async () => {
  const p = await at("two");
  const span = lis(p)[0].querySelector("span");
  const rows = props("two").Rows.map((r) => ({ ...r }));
  rows[0].name = "renamed";
  p.window.vuka.client.props(root(p), { Rows: rows });
  eq([lis(p)[0].querySelector("span") === span, span.querySelector("vk-t").textContent, mountOf(span.outerHTML).p.name], [true, "renamed", "renamed"], "the same instance, its new props");
  quiet(p);
});

test("a made row survives a resume, and the server's render of it reconciles", async () => {
  const p = await at("one", { live: true });
  const wrap = (html) => `<div data-vk-id="c1">${html}</div>`;
  p.ws().onopen();
  const s = scope(p);
  p.server({ type: "render", ref: 1, html: wrap(as("one", s)) });
  await loaded(p);
  to(p, "two");
  const made = lis(p)[1], span = made.querySelector("span");
  p.fire(made.querySelector("button"), "click");
  // the connection drops; the resume's render is the server's of what it had
  p.ws().onclose({ code: 1006 });
  await settle();
  p.tick(30000);
  p.ws().onopen();
  p.server({ type: "render", ref: 2, html: wrap(as("two", s)) });
  eq([keys(p), lis(p)[1] === made, made.querySelector("span") === span], [["1", "2"], true, true], "the made row is the server's: one row, the same instance");
  eq(span.hasAttribute("hidden"), true, "its state the browser's: the same state, by its place");
  eq(root(p).querySelectorAll("span").length, 2, "no duplicate");
  // the server moves and renames: its render wins for the props
  const html = as("moved", s).replace("row &lt;c&gt;", "server's");
  p.server({ type: "patch", ref: 3, updates: [{ id: "c1", html: wrap(html) }] });
  eq(keys(p), ["3", "1", "2"], "the server's order");
  eq([lis(p)[2] === made, lis(p)[2].querySelector("span").hasAttribute("hidden")], [true, true], "the made row kept, its state too");
  quiet(p);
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
