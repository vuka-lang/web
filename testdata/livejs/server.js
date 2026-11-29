// Tests of live.js's server functions (@ui.Server): a push's inputs sent
// as form data by name, and a form posting to one enhanced, in node over
// dom.js: node server.js live.js
"use strict";
const { page } = require("./dom.js");
const file = process.argv[2];
const tests = [];
const test = (name, fn) => tests.push({ name, fn });
const j = (v) => JSON.stringify(v).replace(/&/g, "&amp;").replace(/'/g, "&#39;");
const settle = () => new Promise((r) => setImmediate(r));
const json = (body, status) => ({ status, body: JSON.stringify(body), headers: { "content-type": "application/json" } });

function eq(got, want, what) {
  const g = JSON.stringify(got), w = JSON.stringify(want);
  if (g !== w) throw new Error(`${what || "value"}\n   got  ${g}\n   want ${w}`);
}

test("a push of a server function posts its inputs by name", async () => {
  const chain = [["push", { m: "fn.sig", sv: ["id", "on", "note"], args: [7, { $read: { checked: true } }, "hi & bye"], result: true }]];
  const p = page(file, `<input id="b" type="checkbox" checked data-vk-js-click='${j(chain)}'>`);
  p.$("#b").checked = true;
  p.fire("#b", "click");
  const f = p.fetches[p.fetches.length - 1];
  eq([f.url, f.headers["Vk-Push"], String(f.body)], ["http://test/", "fn.sig", "id=7&on=true&note=hi+%26+bye"], "the call");
  p.reply(f, json({ value: "ok" }));
  await settle();
  eq(p.$("#b").hasAttribute("data-vk-pending"), false, "settled");
});

test("a server function's struct comes from the form; an argument's fields by their names", async () => {
  const chain = [["push", { m: "fn.sig", sv: ["id"], args: [3], form: true }]];
  const p = page(file, `<form><input name="name" value="Ann"><input name="note" value=""><button id="b" type="button" data-vk-js-click='${j(chain)}'></button></form>
    <button id="c" data-vk-js-click='${j([["push", { m: "fn.sig", sv: ["in"], args: [{ name: "Bo", tags: ["a", "b"] }] }]])}'></button>`);
  p.fire("#b", "click");
  eq(String(p.fetches[p.fetches.length - 1].body), "id=3&name=Ann&note=", "with the form");
  p.fire("#c", "click");
  eq(String(p.fetches[p.fetches.length - 1].body), "name=Bo&tags=a&tags=b", "a struct argument");
});

test("a form posting to a server function goes by fetch, then the page loads again", async () => {
  const p = page(file, `<main><form id="f" method="post" action="?q=1&amp;_vk_server=fn.sig"><input name="id" value="7"><input name="name" value="Cy"></form></main>`, { url: "http://test/orders?q=1" });
  const e = p.fire("#f", "submit");
  eq(e.defaultPrevented, true, "taken from the browser");
  const f = p.fetches[0];
  eq([f.url, f.headers["Vk-Push"], String(f.body), p.$("#f").getAttribute("aria-busy")], ["http://test/orders?q=1", "fn.sig", "id=7&name=Cy", "true"], "the post");
  p.fire("#f", "submit");
  eq(p.fetches.length, 1, "a second submit while the first is in flight");
  p.reply(f, json({}));
  await settle();
  await settle();
  eq(p.$("#f").hasAttribute("aria-busy"), false, "done");
  eq(p.loads, [["replace", "http://test/orders?q=1"]], "the page loaded again, as the plain form's 303 would");
});

test("a server function's refusal marks the form and says why", async () => {
  const p = page(file, `<form id="f" method="post" action="?_vk_server=fn.sig"><input name="id" value="7"></form>`);
  const errs = [];
  p.doc.addEventListener("vk:error", (e) => errs.push(e.detail.error || e.detail.message));
  p.fire("#f", "submit");
  p.reply(p.fetches[0], json({ error: { message: "an order needs a name" } }, 400));
  await settle();
  await settle();
  eq([p.$("#f").hasAttribute("data-vk-failed"), errs.includes("an order needs a name"), p.fetches.length], [true, true, 1], "refused");
});

test("a form of another kind, or one its own handler took, is the browser's", async () => {
  const p = page(file, `<form id="a" method="post" action="/elsewhere"></form><form id="b" method="post" action="?_vk_server=fn.sig" data-vk-js-submit='${j([["prevent", {}]])}'></form>`);
  eq(p.fire("#a", "submit").defaultPrevented, false, "a plain post");
  p.fire("#b", "submit");
  eq(p.fetches.length, 0, "its own handler's");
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
