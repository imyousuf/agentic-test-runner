// SPDX-License-Identifier: Apache-2.0
// Run with: node --test extension/test (or make extension-test).

const test = require("node:test");
const assert = require("node:assert");
const { tabsToReport, isShared } = require("../sharing.js");

const tabs = [
  { id: 1, windowId: 1, url: "https://mail.google.com/mail/u/0/#inbox", title: "Inbox (3)", active: true },
  { id: 2, windowId: 1, url: "https://bank.example/accounts", title: "My bank" },
  { id: 3, windowId: 1, url: "https://www.linkedin.com/messaging/", title: "Messaging" },
  { id: 4, windowId: 2, url: "https://secret.example/", title: "Private", incognito: true },
  { id: 5, windowId: 1, url: "chrome://settings", title: "Settings" },
];
const shared = { 1: "https://mail.google.com" };
const sites = ["https://www.linkedin.com"];

test("with the toggle off (the default), only shared tabs are reported", () => {
  const out = tabsToReport(tabs, { sharedSites: sites, shareTabList: false }, shared);
  assert.deepStrictEqual(out.map((t) => t.tab_id), [1, 3]);
  assert.ok(out.every((t) => t.shared));
  assert.ok(!out.some((t) => t.title === "My bank"), "an unshared tab's title leaked");
});

test("an unset toggle is off", () => {
  const out = tabsToReport(tabs, { sharedSites: [] }, {});
  assert.deepStrictEqual(out, []);
});

test("with the toggle on, every normal tab is listed, and only shared ones are marked shared", () => {
  const out = tabsToReport(tabs, { sharedSites: sites, shareTabList: true }, shared);
  assert.deepStrictEqual(out.map((t) => [t.tab_id, t.shared]), [[1, true], [2, false], [3, true], [5, false]]);
});

test("incognito tabs are never reported", () => {
  const out = tabsToReport(tabs, { sharedSites: ["https://secret.example"], shareTabList: true }, {});
  assert.ok(!out.some((t) => t.tab_id === 4));
});

test("a tab share ends when the tab leaves the site it was shared on", () => {
  const moved = { id: 1, url: "https://evil.example/" };
  assert.strictEqual(isShared(moved, { sharedSites: [] }, shared), false);
});
