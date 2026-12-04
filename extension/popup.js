// SPDX-License-Identifier: Apache-2.0
// Part of ATR (https://github.com/imyousuf/agentic-test-runner).

// The popup: pairing, and per-tab or per-site consent. Watching a tab or a
// site asks Chrome for that site's host permission here, on the click, and
// only then records the share in the service worker.

const $ = (id) => document.getElementById(id);
const ask = (msg) => chrome.runtime.sendMessage(msg);

function originOf(url) {
  try {
    const u = new URL(url);
    return u.protocol === "https:" || u.protocol === "http:" ? u.origin : null;
  } catch (e) {
    return null;
  }
}

const words = {
  idle: "Starting…",
  unpaired: "Not paired.",
  connecting: "Connecting to",
  connected: "Connected as",
  disconnected: "Disconnected;",
  revoked: "Revoked:",
  replaced: "Replaced:",
};

async function render() {
  const { status, settings, shared } = await ask({ cmd: "status" });
  $("status").textContent = `${words[status.state] || status.state} ${status.detail || ""}`.trim();
  const paired = !!settings.token;
  $("pair").classList.toggle("hidden", paired);
  $("paired").classList.toggle("hidden", !paired);
  $("port").value = settings.port;
  if (!paired) return;

  const [tab] = await chrome.tabs.query({ active: true, currentWindow: true });
  const origin = tab ? originOf(tab.url || "") : null;
  $("tabLine").textContent = origin ? `This tab: ${tab.title || origin}` : "This tab cannot be watched.";
  $("shareTab").disabled = $("shareSite").disabled = !origin;
  $("origin").textContent = origin || "this site";
  $("shareTab").checked = !!(tab && origin && shared[tab.id] === origin);
  $("shareSite").checked = !!(origin && settings.sharedSites.includes(origin));
  $("shareList").checked = settings.shareTabList;

  const ul = $("sites");
  ul.textContent = "";
  for (const o of settings.sharedSites) {
    const li = document.createElement("li");
    li.textContent = o + " ";
    const b = document.createElement("button");
    b.textContent = "Stop";
    b.onclick = async () => { await ask({ cmd: "share-site", origin: o, on: false }); render(); };
    li.appendChild(b);
    ul.appendChild(li);
  }
  if (!settings.sharedSites.length) {
    const li = document.createElement("li");
    li.className = "muted";
    li.textContent = "none";
    ul.appendChild(li);
  }

  $("shareTab").onchange = async (e) => {
    const on = e.target.checked;
    if (on && !(await chrome.permissions.request({ origins: [origin + "/*"] }))) { e.target.checked = false; return; }
    await ask({ cmd: "share-tab", tabId: tab.id, origin, on });
    render();
  };
  $("shareSite").onchange = async (e) => {
    const on = e.target.checked;
    if (on && !(await chrome.permissions.request({ origins: [origin + "/*"] }))) { e.target.checked = false; return; }
    await ask({ cmd: "share-site", origin, on });
    render();
  };
}

$("pairBtn").onclick = async () => {
  await ask({ cmd: "pair", code: $("code").value.trim(), label: $("label").value.trim(), port: $("port").value });
  setTimeout(render, 500);
};
$("unpairBtn").onclick = async () => { await ask({ cmd: "unpair" }); render(); };
$("shareList").onchange = async (e) => { await ask({ cmd: "share-tab-list", on: e.target.checked }); };
chrome.runtime.onMessage.addListener((m) => { if (m.cmd === "status-changed") render(); });
render();
