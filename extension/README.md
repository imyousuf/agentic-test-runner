# ATR Browser Abilities extension

A Manifest V3 extension for Chrome (and other Chromium browsers: Edge and
Brave run the same build) that connects **your own browser** to your local
ATR browser daemon. It is the *watch tier* of ATR's browser abilities:

- it reports your open tabs (ID, URL, title) to the daemon, so
  `atr browser tabs` shows them next to the tabs of the browser ATR drives;
- for tabs or sites **you share** from its popup, it reads the parts of the
  page an approved watcher asks for (a declarative extract spec), so the
  daemon can raise events such as "new mail in Gmail".

<p>
  <img src="../docs/images/extension-popup-light.png" width="320" alt="The ATR popup, light: connected; the current tab (mail.google.com) shared; Watching for: new mail (Gmail), not approved, with the atr watch approve hint; two watched sites with their last check">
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
| `tabs` | To see which tabs you shared, to mark them with a badge, and, only if you turn on **Let ATR see my open tabs**, to list all your open tabs. |
| `scripting` | To run `runExtract` in a tab you shared, in an isolated world (page script cannot see or change it). |
| `storage` | The daemon port, this browser's token, and what you shared. Per-tab shares are kept in session storage and end when the browser closes. |
| `alarms` | A 30-second alarm restarts the connection if Chrome stopped the service worker while idle. |
| Optional host permissions (`https://*/*`, `http://*/*`) | **Requested one site at a time**, when you share a tab or a site from the popup, and only for that site. Nothing is granted at install. |

Incognito windows are not allowed (`"incognito": "not_allowed"`).

**What the daemon learns about your tabs.** By default, only the tabs you
shared (their ID, URL and title). Anything that asks the daemon,
`atr browser tabs` or an agent through MCP, sees only those. The toggle
**Let ATR see my open tabs (titles and URLs)** at the bottom of the popup,
off by default, sends the URL and title of every normal tab too, so an agent
can see what you have open; it still reads no page you did not share.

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

## Share a tab or a site

Open the popup on the tab you want watched:

- **Share this tab**: this tab, while it stays on this site;
- **Share all tabs on <site>**: every tab on that origin.

Chrome asks for that site's permission the first time. A shared tab shows a
dot on the ATR toolbar icon ("Shared with ATR" on hover); nothing is drawn
in the page. Nothing you have not shared is ever read; the daemon also only
schedules watchers on tabs the extension reports as shared, and the
extension refuses any other.

If a watcher applies to the tab, the popup says what it watches for
("Watching for: new mail (Gmail)") and whether it is approved. The popup
never approves code: it tells you the command, `atr watch approve <name>`,
which shows what the watcher reads and its code before you agree.

**Watched sites** lists what you shared, with the watcher and its last
check, and a **Stop** button for each.

## Revoke it

- From the terminal: `atr extension list`, then `atr extension revoke <name>`.
  The connection is closed at once, the token stops working, and the popup
  says it was revoked.
- From the browser: **Disconnect** in the popup revokes this profile on the
  daemon and forgets the token (offline, it only forgets it), or remove the
  extension.
