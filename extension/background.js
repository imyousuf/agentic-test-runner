// SPDX-License-Identifier: Apache-2.0
// Part of ATR (https://github.com/imyousuf/agentic-test-runner).

// ATR Browser Abilities: the watch tier.
//
// This service worker keeps one loopback WebSocket to the ATR browser daemon
// (ws://127.0.0.1:<port>/api/v1/extension/ws). It reports open tabs and, only
// for tabs or sites the person shared from the popup, runs the declarative
// extract steps that approved watchers ask for, in an isolated world. It
// never uses chrome.debugger, never clicks, types or navigates, and never
// runs code sent by the daemon: the daemon sends data (an extract spec), and
// runExtract below is the only code that touches a page.

const DEFAULT_PORT = 9333;
const PING_MS = 20000; // keeps the socket and this MV3 worker alive
const MAX_SNAPSHOT = 900 * 1024;
const MAX_TABS = 500;

let ws = null;
let status = { state: "idle", detail: "" };
let pingTimer = null;
let retryTimer = null;
let retryMs = 1000;
let tabsTimer = null;
let nextRequest = 1;
const pending = new Map(); // request ID -> resolve
let disconnecting = false;

async function settings() {
  return chrome.storage.local.get({
    port: DEFAULT_PORT,
    token: "",
    profile: "",
    sharedSites: [],
  });
}

// Shared tabs live in session storage: tab IDs mean nothing after a browser
// restart. Each records the origin it was shared at; navigating elsewhere
// ends the share.
async function sharedTabs() {
  const { sharedTabs = {} } = await chrome.storage.session.get("sharedTabs");
  return sharedTabs;
}

function originOf(url) {
  try {
    const u = new URL(url);
    if (u.protocol !== "https:" && u.protocol !== "http:") return null;
    return u.origin;
  } catch (e) {
    return null;
  }
}

function isShared(tab, s, st) {
  const o = originOf(tab.url || "");
  if (!o) return false;
  return s.sharedSites.includes(o) || st[tab.id] === o;
}

function setStatus(state, detail) {
  status = { state, detail: detail || "" };
  chrome.runtime.sendMessage({ cmd: "status-changed", status }).catch(() => {});
}

function send(msg) {
  if (ws && ws.readyState === WebSocket.OPEN) ws.send(JSON.stringify(msg));
}

async function connect(pair) {
  const s = await settings();
  if (!pair && !s.token) {
    setStatus("unpaired");
    return;
  }
  if (ws && (ws.readyState === WebSocket.OPEN || ws.readyState === WebSocket.CONNECTING)) {
    if (!pair) return;
    ws.onclose = null;
    ws.close();
  }
  clearTimeout(retryTimer);
  const port = Number(pair && pair.port ? pair.port : s.port) || DEFAULT_PORT;
  setStatus("connecting", `127.0.0.1:${port}`);
  const sock = new WebSocket(`ws://127.0.0.1:${port}/api/v1/extension/ws`);
  ws = sock;
  sock.onopen = () => {
    if (pair) {
      sock.send(JSON.stringify({ type: "pair", code: pair.code, label: pair.label, version: chrome.runtime.getManifest().version }));
    } else {
      sock.send(JSON.stringify({ type: "hello", token: s.token, version: chrome.runtime.getManifest().version }));
    }
  };
  sock.onmessage = (ev) => {
    let m;
    try { m = JSON.parse(ev.data); } catch (e) { return; }
    handle(m, port).catch((e) => console.warn("ATR:", e));
  };
  sock.onclose = async (ev) => {
    clearInterval(pingTimer);
    if (ws !== sock) return;
    ws = null;
    for (const resolve of pending.values()) resolve({ ok: false, error: "disconnected" });
    pending.clear();
    if (ev.code === 4001) {
      // Revoked, or a token the daemon does not know: forget it. After
      // "Disconnect" in the popup that is what was asked for.
      await chrome.storage.local.set({ token: "", profile: "" });
      if (disconnecting) {
        disconnecting = false;
        setStatus("unpaired");
      } else {
        setStatus("revoked", ev.reason || "the daemon refused this browser's token; pair again");
      }
      return;
    }
    if (ev.code === 4003) {
      setStatus("unpaired", ev.reason || "pairing refused");
      return;
    }
    if (ev.code === 4002) {
      setStatus("replaced", "another connection for this profile took over");
      return;
    }
    const st = await settings();
    if (!st.token) { setStatus("unpaired"); return; }
    setStatus("disconnected", `retrying in ${Math.round(retryMs / 1000)}s`);
    retryTimer = setTimeout(() => connect(), retryMs);
    retryMs = Math.min(retryMs * 2, 60000);
  };
}

async function handle(m, port) {
  switch (m.type) {
    case "paired":
      await chrome.storage.local.set({ token: m.token, profile: m.profile, port });
      // fall through to welcome
    case "welcome":
      retryMs = 1000;
      setStatus("connected", m.profile);
      clearInterval(pingTimer);
      pingTimer = setInterval(() => send({ type: "ping" }), PING_MS);
      sendTabs();
      break;
    case "extract":
      send(await extract(m));
      break;
    case "reply": {
      const resolve = pending.get(m.id);
      pending.delete(m.id);
      if (resolve) resolve({ ok: !!m.ok, data: m.data, error: m.error });
      break;
    }
    case "pong":
      break;
  }
}

// request asks the daemon a question for the popup ("match",
// "watch-status", "disconnect"), about this profile only.
function request(kind, url) {
  if (!ws || ws.readyState !== WebSocket.OPEN) return Promise.resolve({ ok: false, error: "not connected" });
  const id = "r" + nextRequest++;
  return new Promise((resolve) => {
    pending.set(id, resolve);
    send({ type: "request", id, kind, url });
    setTimeout(() => {
      if (pending.delete(id)) resolve({ ok: false, error: "no answer" });
    }, 3000);
  });
}

// The badge marks shared tabs: a dot on the toolbar icon, "Shared with ATR"
// on hover. Nothing is drawn in the page.
async function updateBadges() {
  const s = await settings();
  const st = await sharedTabs();
  const tabs = await chrome.tabs.query({});
  for (const t of tabs) {
    const on = !!s.token && isShared(t, s, st);
    chrome.action.setBadgeText({ tabId: t.id, text: on ? "●" : "" }).catch(() => {});
    chrome.action.setTitle({ tabId: t.id, title: on ? "Shared with ATR" : "ATR" }).catch(() => {});
    if (on) chrome.action.setBadgeBackgroundColor({ tabId: t.id, color: "#0f7b7b" }).catch(() => {});
  }
}

// The profile is named after the browser (chrome, edge, brave, ...); the
// daemon makes it unique.
function browserName() {
  const brands = (navigator.userAgentData && navigator.userAgentData.brands) || [];
  const known = brands.map((b) => b.brand).find((b) => /edge|brave|opera|vivaldi|chrom/i.test(b) && !/not.a.brand/i.test(b));
  const b = (known || "chrome").toLowerCase();
  if (b.includes("edge")) return "edge";
  if (b.includes("brave")) return "brave";
  if (b.includes("opera")) return "opera";
  if (b.includes("vivaldi")) return "vivaldi";
  return b.includes("chromium") ? "chromium" : "chrome";
}

async function extract(m) {
  const reply = { type: "result", id: m.id };
  try {
    const tab = await chrome.tabs.get(m.tab_id);
    const s = await settings();
    if (!isShared(tab, s, await sharedTabs())) {
      return { ...reply, ok: false, error: "this tab is not shared" };
    }
    const [res] = await chrome.scripting.executeScript({
      target: { tabId: m.tab_id },
      world: "ISOLATED",
      func: runExtract,
      args: [m.spec || {}],
    });
    const snapshot = res && res.result;
    if (!snapshot) return { ...reply, ok: false, error: "the page returned nothing" };
    if (JSON.stringify(snapshot).length > MAX_SNAPSHOT) {
      return { ...reply, ok: false, error: "the reading is too large" };
    }
    return { ...reply, ok: true, snapshot };
  } catch (e) {
    return { ...reply, ok: false, error: String(e && e.message ? e.message : e).slice(0, 300) };
  }
}

// runExtract runs in the page's isolated world: it can read the DOM, and
// page script cannot see or change it. It reads only what the spec names.
function runExtract(spec) {
  const clean = (s, max) => {
    s = String(s == null ? "" : s).replace(/\s+/g, " ").trim();
    max = max || 200;
    return s.length > max ? s.slice(0, max) : s;
  };
  const q = (root, sel) => {
    if (!sel) return root;
    try { return root.querySelector(sel); } catch (e) { return null; }
  };
  const read = (root, f) => {
    const el = q(root, f.selector);
    if (f.matches) {
      try { return !!el && el.matches(f.matches); } catch (e) { return false; }
    }
    if (f.exists) return !!el;
    if (!el) return null;
    if (f.attr) {
      let v = el.getAttribute(f.attr);
      if (v == null) return null;
      if (f.attr === "href" || f.attr === "src") {
        try { v = new URL(v, location.href).href; } catch (e) {}
      }
      return clean(v, f.max || 2000);
    }
    return clean(el.textContent, f.max);
  };
  const out = { url: location.href, title: document.title, landmarks: {} };
  for (const l of spec.landmarks || []) {
    let ok = false;
    try { ok = !!document.querySelector(l); } catch (e) {}
    out.landmarks[l] = ok;
  }
  if (spec.fields) {
    out.fields = {};
    for (const [k, f] of Object.entries(spec.fields)) out.fields[k] = read(document, f);
  }
  if (spec.items) {
    let els = [];
    try { els = Array.from(document.querySelectorAll(spec.items.selector)); } catch (e) {}
    out.item_count = els.length;
    out.items = els.slice(0, spec.items.limit || 50).map((el) => {
      const o = {};
      for (const [k, f] of Object.entries(spec.items.fields || {})) o[k] = read(el, f);
      return o;
    });
  }
  return out;
}

async function collectTabs() {
  const s = await settings();
  const st = await sharedTabs();
  const all = await chrome.tabs.query({});
  const out = [];
  for (const t of all) {
    if (t.incognito) continue;
    const shared = isShared(t, s, st);
    out.push({
      tab_id: t.id, window_id: t.windowId, url: t.url || "", title: t.title || "",
      active: !!t.active, shared, status: t.status || "", discarded: !!t.discarded,
    });
    if (out.length >= MAX_TABS) break;
  }
  return out;
}

function sendTabs() {
  clearTimeout(tabsTimer);
  tabsTimer = setTimeout(async () => {
    updateBadges();
    if (!ws || ws.readyState !== WebSocket.OPEN) return;
    send({ type: "tabs", tabs: await collectTabs() });
  }, 300);
}

chrome.tabs.onCreated.addListener(sendTabs);
chrome.tabs.onRemoved.addListener(sendTabs);
chrome.tabs.onReplaced.addListener(sendTabs);
chrome.tabs.onActivated.addListener(sendTabs);
chrome.tabs.onUpdated.addListener((id, change) => {
  if (change.url || change.title || change.status || change.discarded !== undefined) sendTabs();
});
chrome.storage.onChanged.addListener(sendTabs);

// An alarm restarts the connection if the worker was stopped while idle.
chrome.alarms.create("atr-keepalive", { periodInMinutes: 0.5 });
chrome.alarms.onAlarm.addListener((a) => { if (a.name === "atr-keepalive") connect(); });
chrome.runtime.onStartup.addListener(() => connect());
chrome.runtime.onInstalled.addListener(() => connect());

// The popup's requests. Sharing asks for the site's host permission in the
// popup itself (it needs the click); here it is only recorded.
chrome.runtime.onMessage.addListener((msg, sender, reply) => {
  (async () => {
    switch (msg.cmd) {
      case "status":
        return { status, settings: await settings(), shared: await sharedTabs() };
      case "pair": {
        const code = String(msg.code || "").replace(/[\s-]/g, "").toUpperCase();
        if (!/^[A-Z0-9]{8}$/.test(code)) return { error: "Enter the 8-character code, like ABCD-EFGH." };
        const port = Number(msg.port) || DEFAULT_PORT;
        await chrome.storage.local.set({ port });
        await connect({ code, label: browserName(), port });
        return { ok: true };
      }
      case "request":
        return request(msg.kind, msg.url);
      case "disconnect":
        // Revoke this profile on the daemon; the 4001 close that follows
        // clears the token. Offline, just forget it here.
        if (ws && ws.readyState === WebSocket.OPEN) {
          disconnecting = true;
          await request("disconnect");
        } else {
          await chrome.storage.local.set({ token: "", profile: "" });
          setStatus("unpaired");
        }
        return { ok: true };
      case "share-tab": {
        const st = await sharedTabs();
        if (msg.on) st[msg.tabId] = msg.origin; else delete st[msg.tabId];
        await chrome.storage.session.set({ sharedTabs: st });
        return { ok: true };
      }
      case "share-site": {
        const s = await settings();
        const sites = s.sharedSites.filter((o) => o !== msg.origin);
        if (msg.on) sites.push(msg.origin);
        await chrome.storage.local.set({ sharedSites: sites });
        return { ok: true };
      }
      case "reconnect":
        await connect();
        return { ok: true };
    }
    return { ok: false };
  })().then(reply);
  return true;
});

connect();
