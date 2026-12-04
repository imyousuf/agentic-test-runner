// SPDX-License-Identifier: Apache-2.0
// Part of ATR (https://github.com/imyousuf/agentic-test-runner).

// ATR Browser Abilities: the watch tier.
//
// This service worker keeps one loopback WebSocket to the ATR browser daemon
// (ws://127.0.0.1:<port>/api/v1/extension/ws). It follows nothing until the
// person says so in the popup: a window they follow, or a tab they share. For
// those tabs only, it reports them and runs the declarative
// extract steps that approved watchers ask for, in an isolated world. It
// never uses chrome.debugger, never clicks, types or navigates, and never
// runs code sent by the daemon: the daemon sends data (an extract spec), and
// runExtract below is the only code that touches a page.

const DEFAULT_PORT = 9333;
const PING_MS = 20000; // keeps the socket and this MV3 worker alive
const MAX_SNAPSHOT = 900 * 1024;

let ws = null;
let status = { state: "idle", detail: "" };
let pingTimer = null;
let retryTimer = null;
let retryMs = 1000;
let tabsTimer = null;
let nextRequest = 1;
const pending = new Map(); // request ID -> resolve

async function settings() {
  const s = await chrome.storage.local.get({ port: DEFAULT_PORT, token: "", profile: "" });
  // "Let ATR see my open tabs": off unless turned on, and only for this
  // browser session, like everything else that decides what is followed.
  const { shareTabList = false } = await chrome.storage.session.get("shareTabList");
  return { ...s, shareTabList };
}

// Shared tabs and followed windows live in session storage: their IDs mean
// nothing after a browser restart, and following has to be asked for again.
// A shared tab records the origin it was shared at; navigating elsewhere ends
// the share. A followed window covers every tab in it until the person stops
// or the window closes.
async function sharedTabs() {
  const { sharedTabs = {} } = await chrome.storage.session.get("sharedTabs");
  return sharedTabs;
}

async function followedWindows() {
  const { followedWindows = {} } = await chrome.storage.session.get("followedWindows");
  return followedWindows;
}

// Early builds could share a whole site and keep the open-tabs switch across
// restarts. That followed tabs nobody had asked about, so both are gone;
// forget anything left over.
chrome.storage.local.remove(["sharedSites", "shareTabList"]).catch(() => {});

const ALL_SITES = ["https://*/*", "http://*/*"];

// forgetEverything ends every follow and share and gives back what Chrome
// granted for them: on revoke, on Disconnect, and before a new pairing, so
// nothing chosen for one daemon carries over to the next.
function forgetEverything() {
  return mutate(async () => {
    const st = await sharedTabs();
    await chrome.storage.session.set({ sharedTabs: {}, followedWindows: {}, shareTabList: false });
    const origins = [...new Set(Object.values(st))].map((o) => o + "/*");
    await chrome.permissions.remove({ origins: [...ALL_SITES, ...origins] }).catch(() => {});
    await chrome.permissions.remove({ permissions: ["tabs"] }).catch(() => {});
  });
}

// originOf, isShared and tabsToReport (what may be told to the daemon).
importScripts("sharing.js");

function setStatus(state, detail) {
  status = { state, detail: detail || "" };
  chrome.runtime.sendMessage({ cmd: "status-changed", status }).catch(() => {});
}

// send writes to sock, only while it is still the current connection and
// the daemon on it has proved itself. Work started on one connection (a
// reading, a tab list) never lands on another, nor on anything that has not
// passed the handshake.
function send(msg, sock = ws) {
  if (sock && sock === ws && sock.readyState === WebSocket.OPEN && sock.atr && sock.atr.authed) {
    sock.send(JSON.stringify(msg));
  }
}

// mutate serialises every change to what is followed or shared: each one
// reads the latest state inside its turn, so two changes at once cannot
// write back a share the other had ended.
let mutating = Promise.resolve();

// credGen counts the person's decisions about credentials: a new pairing and
// a Disconnect (or a revoke) each move it on. A pairing commits its token only
// if nothing has been decided since it started, and only in the same queue as
// those decisions, so a slow pairing can neither override a newer pairing or
// a Disconnect nor be lost to an ordinary dropped connection.
let credGen = 0;

// forgetAll records the decision and queues forgetting both the token and
// everything followed, in one step, at the moment it is called: callers call
// it before any await, so a share or pairing the person makes afterwards is
// queued after it and is not wiped by it.
function forgetAll() {
  credGen++;
  const both = Promise.all([
    mutate(() => chrome.storage.local.set({ token: "", profile: "" })),
    forgetEverything(),
  ]);
  return both;
}
function mutate(fn) {
  const next = mutating.then(fn, fn);
  mutating = next.catch(() => {});
  return next;
}

async function connect(pair) {
  // Every connection belongs to the decision current when it was asked for;
  // one overtaken while it waited here (by a Disconnect or a pairing) opens
  // nothing.
  const gen = pair ? pair.gen : credGen;
  // Read in the queue, so a wipe already queued (Disconnect, revoke, a new
  // pairing) has happened: an old token is never picked up after the
  // decision that dropped it.
  const s = await mutate(() => settings());
  if (gen !== credGen) return;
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
  // Nothing is sent until the daemon's challenge arrives, and nothing it
  // says is acted on until it has proved it holds this browser's token (see
  // the handshake in internal/extension/hub.go). Whatever else may be
  // listening on the port while the daemon is down learns nothing and gets
  // nothing done.
  sock.atr = { pair, authed: false, gen };
  sock.onmessage = (ev) => {
    let m;
    try { m = JSON.parse(ev.data); } catch (e) { return; }
    handle(m, port, sock).catch((e) => console.warn("ATR:", e));
  };
  sock.onclose = async (ev) => {
    clearInterval(pingTimer);
    if (ws !== sock) return;
    ws = null;
    for (const resolve of pending.values()) resolve({ ok: false, error: "disconnected" });
    pending.clear();
    if (ev.code === 4001 && !(sock.atr && sock.atr.authed)) {
      // Refused before anything proved it was the daemon. That may be the
      // daemon not knowing the token, or whatever else holds the port, so
      // nothing is forgotten on its word: retry later, and the popup says
      // to pair again if it keeps happening.
      setStatus("refused", ev.reason || "the daemon did not accept this browser's token; pair again if this persists");
      retryTimer = setTimeout(() => connect(), retryMs);
      retryMs = Math.min(retryMs * 2, 60000);
      return;
    }
    if (ev.code === 4001) {
      // Revoked by the daemon this browser authenticated to: forget the
      // token. (Disconnect detaches its socket first, so it never gets here.)
      // A connection older than the latest decision, say one a new pairing
      // is replacing, speaks for a token that is already being replaced.
      if (sock.atr.gen !== credGen) return;
      await forgetAll();
      setStatus("revoked", ev.reason || "the daemon refused this browser's token; pair again");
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

const VERSION = chrome.runtime.getManifest().version;

async function hmacHex(keyText, msg) {
  const enc = new TextEncoder();
  const key = await crypto.subtle.importKey("raw", enc.encode(keyText), { name: "HMAC", hash: "SHA-256" }, false, ["sign"]);
  const sig = await crypto.subtle.sign("HMAC", key, enc.encode(msg));
  return [...new Uint8Array(sig)].map((b) => b.toString(16).padStart(2, "0")).join("");
}

async function sha256Hex(text) {
  const d = await crypto.subtle.digest("SHA-256", new TextEncoder().encode(text));
  return [...new Uint8Array(d)].map((b) => b.toString(16).padStart(2, "0")).join("");
}

function nonce() {
  const b = crypto.getRandomValues(new Uint8Array(32));
  return btoa(String.fromCharCode(...b)).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
}

async function handle(m, port, sock) {
  const st = sock.atr;
  // Every await below can outlive the connection: a new pairing or a
  // Disconnect replaces or clears ws meanwhile. A stale socket's step must
  // then do nothing, or it would write back what that replaced.
  const stale = () => sock !== ws;
  if (m.type === "challenge") {
    if (st.daemonNonce || typeof m.nonce !== "string") return;
    st.daemonNonce = m.nonce;
    if (st.pair) {
      // Prove the code rather than send it: whatever answers on a mistyped
      // port learns nothing it can use, and cannot pose as the daemon.
      st.extNonce = nonce();
      const proof = await hmacHex(st.pair.code, `atr-pair-client|${st.daemonNonce}|${st.extNonce}`);
      if (stale()) return;
      sock.send(JSON.stringify({ type: "pair", label: st.pair.label, nonce: st.extNonce, proof, version: VERSION }));
      return;
    }
    const s = await settings();
    st.key = await sha256Hex(s.token);
    st.extNonce = nonce();
    const proof = await hmacHex(st.key, `atr-ext-client|${st.daemonNonce}|${st.extNonce}`);
    if (stale()) return;
    sock.send(JSON.stringify({ type: "hello", profile: s.profile, nonce: st.extNonce, proof, version: VERSION }));
    return;
  }
  if (m.type === "welcome" && !st.authed && !st.pair && st.extNonce) {
    const want = await hmacHex(st.key, `atr-ext-daemon|${st.daemonNonce}|${st.extNonce}`);
    if (stale()) return;
    if (m.proof !== want) {
      setStatus("disconnected", "something other than the ATR daemon answered on this port");
      sock.close();
      return;
    }
    st.authed = true;
  } else if (m.type === "paired" && !st.authed && st.pair && st.extNonce && m.token) {
    // Only the daemon that issued the code can prove it.
    const want = await hmacHex(st.pair.code, `atr-pair-daemon|${st.daemonNonce}|${st.extNonce}`);
    if (m.proof !== want) {
      if (!stale()) setStatus("unpaired", "something other than the ATR daemon answered on this port");
      sock.close();
      return;
    }
    const saved = await mutate(async () => {
      if (st.gen !== credGen) return false; // re-paired or disconnected since
      await chrome.storage.local.set({ token: m.token, profile: m.profile, port });
      return true;
    });
    // Decided by the counter alone, not by whether this connection is still
    // up: a valid pairing that arrived just as the connection dropped is
    // kept, and the next connect uses it.
    if (!saved) return;
    if (stale()) {
      if (!ws) connect(); // carry on with the saved token on a new connection
      return;
    }
    st.authed = true;
  } else if (!st.authed) {
    return; // nothing is obeyed before the daemon has proved itself
  }
  switch (m.type) {
    case "paired":
    case "welcome":
      retryMs = 1000;
      setStatus("connected", m.profile);
      clearInterval(pingTimer);
      pingTimer = setInterval(() => send({ type: "ping" }), PING_MS);
      sendTabs();
      break;
    case "extract":
      send(await extract(m), sock);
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
  const fw = await followedWindows();
  const tabs = await chrome.tabs.query({});
  for (const t of tabs) {
    const on = !!s.token && isShared(t, st, fw);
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
    const st = await sharedTabs();
    const fw = await followedWindows();
    if (!isShared(tab, st, fw)) {
      return { ...reply, ok: false, error: "this tab is not shared" };
    }
    // The page can change between that check and the injection. A shared tab
    // may be read only at the site it was shared at; a followed window's tab
    // only while it is still in that window (checked again below).
    const only = fw[tab.windowId] ? null : st[tab.id];
    const [res] = await chrome.scripting.executeScript({
      target: { tabId: m.tab_id },
      world: "ISOLATED",
      func: runExtract,
      args: [m.spec || {}, only],
    });
    const snapshot = res && res.result;
    if (!snapshot) return { ...reply, ok: false, error: "the page returned nothing" };
    const now = await chrome.tabs.get(m.tab_id).catch(() => null);
    const still = await mutate(async () => !!now && isShared({ ...now, url: snapshot.url }, await sharedTabs(), await followedWindows()));
    if (!still) {
      return { ...reply, ok: false, error: "the tab stopped being shared while it was read" };
    }
    if (new TextEncoder().encode(JSON.stringify(snapshot)).length > MAX_SNAPSHOT) {
      return { ...reply, ok: false, error: "the reading is too large" };
    }
    return { ...reply, ok: true, snapshot };
  } catch (e) {
    return { ...reply, ok: false, error: String(e && e.message ? e.message : e).slice(0, 300) };
  }
}

// runExtract runs in the page's isolated world: it can read the DOM, and
// page script cannot see or change it. It reads only what the spec names.
function runExtract(spec, onlyOrigin) {
  if (location.protocol !== "https:" && location.protocol !== "http:") return null;
  if (onlyOrigin && location.origin !== onlyOrigin) return null;
  const clean = (s, max) => {
    s = String(s == null ? "" : s).replace(/\s+/g, " ").trim();
    max = Math.min(max || 200, 4000);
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
    out.items = els.slice(0, Math.min(spec.items.limit || 50, 200)).map((el) => {
      const o = {};
      for (const [k, f] of Object.entries(spec.items.fields || {})) o[k] = read(el, f);
      return o;
    });
  }
  return out;
}

async function collectTabs() {
  return tabsToReport(await chrome.tabs.query({}), await settings(), await sharedTabs(), await followedWindows());
}

function sendTabs() {
  clearTimeout(tabsTimer);
  tabsTimer = setTimeout(async () => {
    updateBadges();
    const sock = ws;
    if (!sock || !sock.atr || !sock.atr.authed) return;
    // Collected and sent in the queue: a change to what is followed that
    // came first is in it, and one that comes after sends a fresh list.
    await mutate(async () => send({ type: "tabs", tabs: await collectTabs() }, sock));
  }, 300);
}

chrome.tabs.onCreated.addListener(sendTabs);
chrome.tabs.onRemoved.addListener(sendTabs);
chrome.tabs.onReplaced.addListener(sendTabs);
chrome.tabs.onActivated.addListener(sendTabs);
chrome.tabs.onAttached.addListener(sendTabs); // moved into a window
chrome.tabs.onDetached.addListener(sendTabs); // moved out of one
chrome.tabs.onUpdated.addListener(async (id, change) => {
  // A tab share ends for good when the tab leaves the site it was shared at;
  // coming back later does not share it again.
  // Without the "tabs" permission Chrome hides the URL of a page on a site
  // the extension may not read, so ask for the tab rather than trust
  // change.url: no URL means it left.
  // The URL that came with this event is taken now, so leaving and coming
  // straight back still ends the share.
  const left = change.url !== undefined ? originOf(change.url) : undefined;
  await mutate(async () => {
    const st = await sharedTabs();
    if (st[id]) {
      const t = left === undefined ? await chrome.tabs.get(id).catch(() => null) : null;
      if (left !== undefined ? left !== st[id] : (!t || originOf(t.url || "") !== st[id])) {
        delete st[id];
        await chrome.storage.session.set({ sharedTabs: st });
      }
    }
  });
  if (change.url || change.title || change.status || change.discarded !== undefined) sendTabs();
});
chrome.tabs.onRemoved.addListener((id) => mutate(async () => {
  const st = await sharedTabs();
  if (st[id]) {
    delete st[id];
    await chrome.storage.session.set({ sharedTabs: st });
  }
}));
chrome.storage.onChanged.addListener(sendTabs);

// A closed window's ID is not reused while the browser runs, but following
// ends with the window all the same: nothing is left recorded for it.
chrome.windows.onRemoved.addListener((id) => mutate(async () => {
  const fw = await followedWindows();
  if (fw[id]) {
    delete fw[id];
    await chrome.storage.session.set({ followedWindows: fw });
  }
}));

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
        return { status, settings: await settings(), shared: await sharedTabs(), followed: await followedWindows() };
      case "pair": {
        const code = String(msg.code || "").replace(/[\s-]/g, "").toUpperCase();
        if (!/^[A-Z0-9]{8}$/.test(code)) return { error: "Enter the 8-character code, like ABCD-EFGH." };
        // The port is saved only once the pairing succeeds ("paired"), so a
        // mistyped one never gets the old token sent to it.
        const port = Number(msg.port) || DEFAULT_PORT;
        // Taken now, before any wait: a Disconnect or another pairing that
        // comes while this one is still starting moves credGen past it.
        const gen = ++credGen;
        // The old connection ends now, before any wait, so nothing granted
        // from here on reaches the daemon it was talking to; its token goes
        // with it.
        if (ws) { const old = ws; ws = null; old.onclose = null; old.close(); }
        clearTimeout(retryTimer);
        clearInterval(pingTimer);
        mutate(() => chrome.storage.local.set({ token: "", profile: "" }));
        await forgetEverything(); // queued before the connection is opened
        await connect({ code, label: browserName(), port, gen });
        return { ok: true };
      }
      case "share-tab-list":
        await mutate(() => chrome.storage.session.set({ shareTabList: !!msg.on }));
        return { ok: true };
      case "request":
        return request(msg.kind, msg.url);
      case "disconnect": {
        // Decided now, before any wait: forgetting is queued at once, so
        // nothing the person does next is undone by this. Revoking on the
        // daemon is best effort: the request is sent, not waited for.
        const done = forgetAll();
        const sock = ws;
        ws = null;
        clearTimeout(retryTimer);
        clearInterval(pingTimer);
        if (sock) {
          sock.onclose = null;
          if (sock.readyState === WebSocket.OPEN && sock.atr && sock.atr.authed) {
            sock.send(JSON.stringify({ type: "request", id: "r" + nextRequest++, kind: "disconnect" }));
          }
          sock.close();
        }
        await done;
        setStatus("unpaired");
        return { ok: true };
      }
      case "share-tab":
        await mutate(async () => {
          const st = await sharedTabs();
          if (msg.on) st[msg.tabId] = msg.origin; else delete st[msg.tabId];
          await chrome.storage.session.set({ sharedTabs: st });
        });
        return { ok: true };
      case "follow-window":
        await mutate(async () => {
          const fw = await followedWindows();
          if (msg.on) fw[msg.windowId] = true; else delete fw[msg.windowId];
          await chrome.storage.session.set({ followedWindows: fw });
        });
        return { ok: true };
      case "reconnect":
        await connect();
        return { ok: true };
    }
    return { ok: false };
  })().then(reply);
  return true;
});

connect();
