// SPDX-License-Identifier: Apache-2.0
// Part of ATR (https://github.com/imyousuf/agentic-test-runner).

// The popup: pairing, the current tab's share toggles, and the watched
// sites. Sharing asks Chrome for that site's permission here, on the click,
// and only then records the share in the service worker. The popup shows
// whether a watcher is approved but never approves one: that is done in a
// terminal, with `atr watch approve`.

const $ = (id) => document.getElementById(id);
const ask = (msg) => chrome.runtime.sendMessage(msg);
const README = "https://github.com/imyousuf/agentic-test-runner/blob/main/extension/README.md";
const MAX_SITES = 5;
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
  const { status, settings, shared } = await ask({ cmd: "status" });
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
  $("siteName").textContent = origin ? hostOf(origin) : "this site";
  $("shareTab").disabled = $("shareSite").disabled = !origin;
  $("shareTab").checked = !!(origin && (shared[tab.id] === origin || settings.sharedSites.includes(origin)));
  $("shareSite").checked = !!(origin && settings.sharedSites.includes(origin));

  $("shareTab").onchange = async (e) => {
    const on = e.target.checked;
    if (on && !(await chrome.permissions.request({ origins: [origin + "/*"] }))) { e.target.checked = false; return; }
    await ask({ cmd: "share-tab", tabId: tab.id, origin, on });
    if (!on && settings.sharedSites.includes(origin)) await ask({ cmd: "share-site", origin, on: false });
    render();
  };
  $("shareSite").onchange = async (e) => {
    const on = e.target.checked;
    if (on && !(await chrome.permissions.request({ origins: [origin + "/*"] }))) { e.target.checked = false; return; }
    await ask({ cmd: "share-site", origin, on });
    render();
  };

  // Which watcher applies here, and may it run?
  $("recipe").classList.add("hidden");
  if (origin && connected) {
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

  // Watched sites: site shares and tab shares, with what the daemon last did.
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
  for (const o of settings.sharedSites) {
    rows.push({ name: hostOf(o) + " (all tabs)", meta: detail(o), stop: () => ask({ cmd: "share-site", origin: o, on: false }) });
  }
  for (const [id, o] of Object.entries(shared)) {
    if (settings.sharedSites.includes(o)) continue;
    rows.push({ name: hostOf(o), meta: detail(o), stop: () => ask({ cmd: "share-tab", tabId: Number(id), origin: o, on: false }) });
  }
  const ul = $("sites");
  ul.textContent = "";
  if (!rows.length) ul.appendChild(el("li", "empty", "Nothing shared yet."));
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
$("shareList").onchange = async (e) => { await ask({ cmd: "share-tab-list", on: e.target.checked }); };
$("help").href = README;
chrome.runtime.onMessage.addListener((m) => { if (m.cmd === "status-changed") render(); });
render();
