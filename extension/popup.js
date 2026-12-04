// SPDX-License-Identifier: Apache-2.0
// Part of ATR (https://github.com/imyousuf/agentic-test-runner).

// The popup: pairing, following this window, sharing the current tab, and
// what is followed. Nothing is followed until the person turns it on here.
// Chrome's permission is asked for here, on the click (following a window
// needs every site, since its tabs can go anywhere; sharing a tab needs only
// its site), and only then is the choice recorded in the service worker. The popup shows
// whether a watcher is approved but never approves one: that is done in a
// terminal, with `atr watch approve`.

const $ = (id) => document.getElementById(id);
const ask = (msg) => chrome.runtime.sendMessage(msg);
const README = "https://github.com/imyousuf/agentic-test-runner/blob/main/extension/README.md";
const MAX_SITES = 5;
const ALL_SITES = ["https://*/*", "http://*/*"];
let showAll = false;

function originOf(url) {
  try {
    const u = new URL(url);
    return u.protocol === "https:" || u.protocol === "http:" ? u.origin : null;
  } catch (e) {
    return null;
  }
}

function hostOf(origin) {
  try { return new URL(origin).host; } catch (e) { return origin; }
}

function ago(iso) {
  if (!iso || iso.startsWith("0001")) return "not checked yet";
  const s = Math.max(0, Math.round((Date.now() - Date.parse(iso)) / 1000));
  if (s < 60) return `checked ${s}s ago`;
  if (s < 3600) return `checked ${Math.round(s / 60)}m ago`;
  return `checked ${Math.round(s / 3600)}h ago`;
}

function el(tag, cls, text) {
  const e = document.createElement(tag);
  if (cls) e.className = cls;
  if (text !== undefined) e.textContent = text;
  return e;
}

// The tab the popup is about: the active one, or ?tab=<id> (used to render
// the popup in a tab of its own, for screenshots and tests).
async function currentTab() {
  const id = Number(new URLSearchParams(location.search).get("tab"));
  if (id) return chrome.tabs.get(id);
  const [tab] = await chrome.tabs.query({ active: true, currentWindow: true });
  return tab;
}

function renderHeader(status, settings) {
  const paired = !!settings.token;
  $("profile").textContent = paired ? settings.profile : "";
  const dot = $("dot");
  dot.className = "dot";
  let text;
  if (status.state === "revoked") {
    text = "Revoked";
    dot.classList.add("bad");
  } else if (status.state === "refused") {
    // Refused before anything proved it was the daemon: kept, and retried.
    text = "Token not accepted";
    dot.classList.add("bad");
  } else if (!paired) {
    text = "Not paired";
  } else if (status.state === "connected") {
    text = "Connected";
    dot.classList.add("ok");
  } else if (status.state === "connecting" || status.state === "idle") {
    text = "Connecting…";
  } else {
    text = "Daemon not running";
    dot.classList.add("bad");
  }
  $("connText").textContent = text;
}

async function render() {
  const { status, settings, shared, followed } = await ask({ cmd: "status" });
  renderHeader(status, settings);
  const paired = !!settings.token;
  $("pair").classList.toggle("hidden", paired);
  $("paired").classList.toggle("hidden", !paired);
  $("footer").classList.toggle("hidden", !paired);
  $("seeTabs").classList.toggle("hidden", !paired);
  if (status.state === "revoked" && !paired) $("pairError").textContent = "This browser was revoked. Pair it again.";
  if (status.state === "unpaired" && status.detail) $("pairError").textContent = status.detail;
  if (!paired) return;

  $("shareList").checked = !!settings.shareTabList;
  const connected = status.state === "connected";
  const tab = await currentTab();
  const origin = tab ? originOf(tab.url || "") : null;
  $("site").textContent = origin ? hostOf(origin) : "This page cannot be shared";
  const windowFollowed = !!(tab && followed[tab.windowId]);
  $("followWindow").disabled = !tab || tab.incognito;
  $("followWindow").checked = windowFollowed;
  // In a followed window the tab is covered already; its own toggle shows
  // that and stays out of the way.
  $("shareTab").disabled = !origin || windowFollowed;
  $("shareTab").checked = !!(origin && (windowFollowed || shared[tab.id] === origin));

  $("followWindow").onchange = async (e) => {
    const on = e.target.checked;
    if (on && !(await chrome.permissions.request({ origins: ALL_SITES }))) { e.target.checked = false; return; }
    await ask({ cmd: "follow-window", windowId: tab.windowId, on });
    if (!on) await dropAllSitesIfUnused();
    render();
  };
  $("shareTab").onchange = async (e) => {
    const on = e.target.checked;
    if (on && !(await chrome.permissions.request({ origins: [origin + "/*"] }))) { e.target.checked = false; return; }
    await ask({ cmd: "share-tab", tabId: tab.id, origin, on });
    render();
  };

  // Which watcher applies here, and may it run?
  $("recipe").classList.add("hidden");
  // Asked only for a tab that is followed or shared: an unfollowed tab's
  // address is not sent to the daemon just because the popup was opened.
  if (origin && connected && $("shareTab").checked) {
    const m = await ask({ cmd: "request", kind: "match", url: tab.url });
    const r = m && m.ok && m.data && m.data.recipe;
    if (r) {
      $("recipeName").textContent = r.description || r.name;
      const state = $("recipeState");
      state.textContent = "";
      if (r.approved) {
        state.textContent = "Approved";
      } else {
        state.append("Not approved. Run ", el("code", "", `atr watch approve ${r.name}`), " to enable.");
      }
      $("recipe").classList.remove("hidden");
    }
  }

  // What is followed: windows and shared tabs, with what the daemon last did.
  let watched = [];
  if (connected) {
    const w = await ask({ cmd: "request", kind: "watch-status" });
    watched = (w && w.ok && w.data && w.data.tabs) || [];
  }
  const rows = [];
  const detail = (o) => {
    const ts = watched.filter((t) => originOf(t.url) === o);
    const r = ts.find((t) => t.recipe);
    const last = ts.map((t) => t.last_run).filter((x) => x && !x.startsWith("0001")).sort().pop();
    const what = r ? (r.recipe.description || r.recipe.name) + (r.recipe.approved ? "" : " · not approved") : "no watcher";
    return `${what} · ${ago(last)}`;
  };
  const all = await chrome.tabs.query({});
  for (const id of Object.keys(followed)) {
    const n = all.filter((t) => t.windowId === Number(id) && originOf(t.url || "")).length;
    const here = tab && tab.windowId === Number(id) ? "This window" : "Another window";
    rows.push({
      name: `${here} (${n} tab${n === 1 ? "" : "s"})`,
      meta: watchedIn(watched, all.filter((t) => t.windowId === Number(id)).map((t) => t.id)),
      stop: async () => { await ask({ cmd: "follow-window", windowId: Number(id), on: false }); await dropAllSitesIfUnused(); },
    });
  }
  for (const [id, o] of Object.entries(shared)) {
    rows.push({ name: hostOf(o), meta: detail(o), stop: () => ask({ cmd: "share-tab", tabId: Number(id), origin: o, on: false }) });
  }
  const ul = $("sites");
  ul.textContent = "";
  if (!rows.length) ul.appendChild(el("li", "empty", "Nothing followed. ATR sees nothing until you turn it on."));
  for (const row of showAll ? rows : rows.slice(0, MAX_SITES)) {
    const li = el("li");
    li.append(el("span", "name", row.name), el("span", "meta", row.meta));
    const b = el("button", "", "Stop");
    b.onclick = async () => { await row.stop(); render(); };
    li.appendChild(b);
    ul.appendChild(li);
  }
  $("showAll").classList.toggle("hidden", showAll || rows.length <= MAX_SITES);
}

// watchedIn sums up what the daemon last did in a followed window's tabs.
function watchedIn(watched, tabIds) {
  const ts = watched.filter((t) => tabIds.includes(t.tab_id));
  const names = [...new Set(ts.filter((t) => t.recipe).map((t) =>
    (t.recipe.description || t.recipe.name) + (t.recipe.approved ? "" : " · not approved")))];
  const last = ts.map((t) => t.last_run).filter((x) => x && !x.startsWith("0001")).sort().pop();
  return `${names.length ? names.join(", ") : "no watcher"} · ${ago(last)}`;
}

// Following a window asked for every site. Give that back once nothing is
// followed, unless a tab share still relies on it.
async function dropAllSitesIfUnused() {
  const { shared, followed } = await ask({ cmd: "status" });
  if (Object.keys(followed).length || Object.keys(shared).length) return;
  await chrome.permissions.remove({ origins: ALL_SITES }).catch(() => {});
}

$("pairBtn").onclick = async () => {
  $("pairError").textContent = "";
  // "ABCD-EFGH", or "ABCD-EFGH:9471" for a daemon on another port, as
  // `atr extension pair` prints it.
  const [code, port] = $("code").value.trim().split(":");
  const res = await ask({ cmd: "pair", code, port });
  if (res && res.error) $("pairError").textContent = res.error;
  setTimeout(render, 600);
};
$("code").onkeydown = (e) => { if (e.key === "Enter") $("pairBtn").click(); };
$("showAll").onclick = () => { showAll = true; render(); };
$("disconnect").onclick = async () => { await ask({ cmd: "disconnect" }); render(); };
// Listing every open tab needs Chrome's "tabs" permission, asked for here and
// given back when the switch is turned off.
$("shareList").onchange = async (e) => {
  const on = e.target.checked;
  if (on && !(await chrome.permissions.request({ permissions: ["tabs"] }))) { e.target.checked = false; return; }
  await ask({ cmd: "share-tab-list", on });
  if (!on) await chrome.permissions.remove({ permissions: ["tabs"] }).catch(() => {});
};
$("help").href = README;
chrome.runtime.onMessage.addListener((m) => { if (m.cmd === "status-changed") render(); });
render();
