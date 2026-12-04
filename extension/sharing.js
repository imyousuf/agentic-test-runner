// SPDX-License-Identifier: Apache-2.0
// Part of ATR (https://github.com/imyousuf/agentic-test-runner).

// What the extension may tell the daemon about tabs. Pure functions, shared
// by the service worker (importScripts) and the tests (node --test).

const MAX_TABS = 500;

function originOf(url) {
  try {
    const u = new URL(url);
    if (u.protocol !== "https:" && u.protocol !== "http:") return null;
    return u.origin;
  } catch (e) {
    return null;
  }
}

// isShared: the tab's site is shared, or the tab itself was shared at the
// origin it is still on.
function isShared(tab, settings, sharedTabs) {
  const o = originOf(tab.url || "");
  if (!o) return false;
  return settings.sharedSites.includes(o) || sharedTabs[tab.id] === o;
}

// tabsToReport is the tab list sent to the daemon. By default only shared
// tabs are in it: the list of everything open reaches whatever agent asks
// `atr browser tabs`, so it is sent only when the person turned on
// "Let ATR see my open tabs" (settings.shareTabList). Incognito tabs never.
function tabsToReport(tabs, settings, sharedTabs) {
  const out = [];
  for (const t of tabs) {
    if (t.incognito) continue;
    const shared = isShared(t, settings, sharedTabs);
    if (!shared && !settings.shareTabList) continue;
    out.push({
      tab_id: t.id, window_id: t.windowId, url: t.url || "", title: t.title || "",
      active: !!t.active, shared, status: t.status || "", discarded: !!t.discarded,
    });
    if (out.length >= MAX_TABS) break;
  }
  return out;
}

if (typeof module !== "undefined") module.exports = { originOf, isShared, tabsToReport, MAX_TABS };
