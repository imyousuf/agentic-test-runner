# ATR Browser Abilities extension

A Manifest V3 extension for Chrome (and other Chromium browsers: Edge and
Brave run the same build) that connects **your own browser** to your local
ATR browser daemon. It is the *watch tier* of ATR's browser abilities:

- it follows nothing until you tell it to. In its popup you can **follow a
  window** (every tab in it, including new ones) or **share a tab**;
- for those tabs only, it reports them (ID, URL, title) to the daemon, so
  `atr browser tabs` shows them next to the tabs of the browser ATR drives,
  and reads the parts of the page an approved watcher asks for (a
  declarative extract spec), so the daemon can raise events such as "new
  mail in Gmail". Listing every open tab is a separate switch, off by
  default.

<p>
  <img src="../docs/images/extension-popup-light.png" width="320" alt="The ATR popup, light: connected; the current tab (mail.google.com) shared, with Follow this whole window off; Watching for: new mail (Gmail), not approved, with the atr watch approve hint; two followed tabs with their last check">
  <img src="../docs/images/extension-popup-dark.png" width="320" alt="The same popup in the dark scheme">
</p>

(The Gmail tab in the screenshot is a local look-alike page; no Google
account was involved.)

It never clicks, types, navigates or runs code it was sent, and it does not
use `chrome.debugger` (no "being debugged" bar). Driving real tabs is a later,
separate milestone. Licence: Apache-2.0, like the rest of ATR (see
[LICENSE](../LICENSE)).

The whole design, including the daemon side, is in
[docs/browser-abilities.md](../docs/browser-abilities.md).

## Files

| File | What it is |
|---|---|
| `manifest.json` | MV3 manifest. Its `key` fixes the extension ID to `ggahenbglefbfldmeooekandpabkkaln`, so an unpacked copy has the same ID everywhere, and the daemon can check it exactly. |
| `background.js` | The service worker: the WebSocket to the daemon, the badge, and `runExtract`, the only code that touches a page. |
| `sharing.js` | What may be told to the daemon about tabs (pure functions; tested by `make extension-test`). |
| `test/` | Node tests (`node --test`, no packages); not packaged. |
| `popup.html`, `popup.js`, `popup.css` | Pairing, sharing the current tab or its site, the watched sites, and disconnecting. |

Nothing is minified, bundled or vendored; there is no build step.
`make extension-test` runs the tests with Node's built-in runner.

## Permissions, and why

| Permission | Why |
|---|---|
| `activeTab` | So the popup can see the tab it was opened on. |
| `scripting` | To run `runExtract` in a followed or shared tab, in an isolated world (page script cannot see or change it). |
| `storage` | The daemon port and this browser's token. What you follow and share, and the open-tabs switch, are kept in session storage and end when the browser closes. |
| `alarms` | A 30-second alarm restarts the connection if Chrome stopped the service worker while idle. |
| Optional host permissions (`https://*/*`, `http://*/*`) | Asked for on the click: every site when you follow a window (its tabs can go anywhere), or one site when you share a tab. Given back when nothing needs them, and on revoke or Disconnect. Nothing is granted at install. |
| Optional `tabs` | Asked for only when you turn on **Let ATR see my open tabs**, and given back when you turn it off. Without it the extension cannot see the address or title of a tab it was not given. |

Incognito windows are not allowed (`"incognito": "not_allowed"`).

**What the daemon learns about your tabs.** By default, nothing. After that,
only the tabs in windows you follow and the tabs you share (their ID, URL,
title, and whether one of them has the focus). Anything that asks the daemon,
`atr browser tabs` or an agent through MCP, sees only those. The toggle
**Let ATR see my open tabs (titles and URLs)** at the bottom of the popup,
off by default and only for this browser session, sends the URL and title of
every normal tab too, so an agent can see what you have open; it still reads
no page you did not follow or share.

## Load it unpacked

1. Open `chrome://extensions` (Edge: `edge://extensions`, Brave:
   `brave://extensions`) and turn on **Developer mode**.
2. **Load unpacked**, and pick this `extension/` directory.

Or build the zip with `make extension` (it lands in
`bin/atr-extension-<version>.zip`; the same sources give the same bytes).

The daemon accepts the extension ID above. A build published under another ID
(a store listing, a fork) must be allowed explicitly on the daemon:
`ATR_EXTENSION_IDS=<id>[,<id>...] atr browser start`.

## Pair it

```bash
atr browser start            # the daemon (default port 9333)
atr extension pair           # prints a one-time code, e.g. ABCD-EFGH
```

Open the extension's popup, enter the code and press **Pair**. For a daemon
on another port than 9333, `atr extension pair` prints the port with the
code (`ABCD-EFGH:9471`); enter it as printed. The profile is named after
the browser (`chrome`, `edge`, `brave`, ...; the daemon adds a number if the
name is taken) and appears as `atr://browser/<name>` in events. The code is valid for five minutes, works once, and is
discarded after five wrong guesses; codes and attempts are rate-limited.

The daemon answers with a token for this profile, which the extension keeps
in `chrome.storage.local` and sends as the first message of every connection.
The daemon keeps only its SHA-256, in `~/.atr/extension-tokens.json` (mode
0600), bound to this extension's origin.

## Follow a window or share a tab

The extension follows nothing until you tell it to. In the popup:

- **Follow this whole window**: every tab in this window, on whatever site it is,
  including tabs you open or move into it later, until you turn it off or
  close the window. Chrome asks once for permission to read all sites, since
  a followed window's tabs can go anywhere; it is given back when nothing is
  followed any more.
- **Share this tab**: just this tab, while it stays on this site. Chrome asks
  for that site's permission the first time.

Both last only for this browser session: after a restart nothing is followed
until you turn it on again. A followed or shared tab shows a dot on the ATR
toolbar icon ("Shared with ATR" on hover); nothing is drawn in the page.
Nothing else is ever read; the daemon also only schedules watchers on tabs the
extension reports as shared, and the extension refuses any other.

If a watcher applies to the tab, the popup says what it watches for
("Watching for: new mail (Gmail)") and whether it is approved. The popup
never approves code: it tells you the command, `atr watch approve <name>`,
which shows what the watcher reads and its code before you agree.

**Following** lists the windows you follow and the tabs you share, with the
watcher and its last check, and a **Stop** button for each.

## Revoke it

- From the terminal: `atr extension list`, then `atr extension revoke <name>`.
  The connection is closed at once, the token stops working, and the popup
  says it was revoked.
- From the browser: **Disconnect** in the popup revokes this profile on the
  daemon and forgets the token (offline, it only forgets it), or remove the
  extension.
