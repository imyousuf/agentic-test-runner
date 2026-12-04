// SPDX-License-Identifier: Apache-2.0
// Run with: node --test extension/test (or make extension-test).

const test = require("node:test");
const assert = require("node:assert");
const { tabsToReport, isShared } = require("../sharing.js");

const tabs = [
  { id: 1, windowId: 1, url: "https://mail.google.com/mail/u/0/#inbox", title: "Inbox (3)", active: true },
  { id: 2, windowId: 1, url: "https://bank.example/accounts", title: "My bank" },
  { id: 3, windowId: 2, url: "https://www.linkedin.com/messaging/", title: "Messaging" },
  { id: 4, windowId: 3, url: "https://secret.example/", title: "Private", incognito: true },
  { id: 5, windowId: 2, url: "chrome://settings", title: "Settings" },
  { id: 6, windowId: 2, url: "https://news.example/", title: "News" },
];
const shared = { 1: "https://mail.google.com" };
const off = { shareTabList: false };

test("by default nothing is followed and nothing is reported", () => {
  assert.deepStrictEqual(tabsToReport(tabs, off, {}, {}), []);
  assert.deepStrictEqual(tabsToReport(tabs, {}, undefined, undefined), []);
});

test("a shared tab is reported, and an unshared tab's title does not leak", () => {
  const out = tabsToReport(tabs, off, shared, {});
  assert.deepStrictEqual(out.map((t) => t.tab_id), [1]);
  assert.ok(!out.some((t) => t.title === "My bank"), "an unshared tab's title leaked");
});

test("following a window covers every web tab in it, and only in it", () => {
  const out = tabsToReport(tabs, off, {}, { 2: true });
  assert.deepStrictEqual(out.map((t) => t.tab_id), [3, 6]);
  assert.ok(out.every((t) => t.shared));
});

test("a followed window's tab stays followed when it moves to another site", () => {
  assert.strictEqual(isShared({ id: 3, windowId: 2, url: "https://elsewhere.example/" }, {}, { 2: true }), true);
});

test("a tab moved out of a followed window is no longer followed", () => {
  assert.strictEqual(isShared({ id: 3, windowId: 9, url: "https://www.linkedin.com/" }, {}, { 2: true }), false);
});

test("a tab opened in a followed window later is followed", () => {
  assert.strictEqual(isShared({ id: 77, windowId: 2, url: "https://new.example/" }, {}, { 2: true }), true);
});

test("non-web pages and incognito tabs are never followed", () => {
  assert.strictEqual(isShared({ id: 5, windowId: 2, url: "chrome://settings" }, {}, { 2: true }), false);
  assert.strictEqual(isShared({ id: 4, windowId: 3, url: "https://secret.example/", incognito: true }, {}, { 3: true }), false);
});

test("with the tab-list toggle on, every normal tab is listed, and only followed or shared ones are marked shared", () => {
  const out = tabsToReport(tabs, { shareTabList: true }, shared, { 2: true });
  assert.deepStrictEqual(out.map((t) => [t.tab_id, t.shared]), [[1, true], [2, false], [3, true], [5, false], [6, true]]);
});

test("a tab share ends when the tab leaves the site it was shared on", () => {
  assert.strictEqual(isShared({ id: 1, windowId: 1, url: "https://evil.example/" }, shared, {}), false);
});
