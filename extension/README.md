# ATR Browser Abilities extension

A Manifest V3 extension for Chrome (and other Chromium browsers: Edge and
Brave run the same build) that connects **your own browser** to your local
ATR browser daemon. It is the *watch tier* of ATR's browser abilities:

- it reports your open tabs (ID, URL, title) to the daemon, so
  `atr browser tabs` shows them next to the tabs of the browser ATR drives;
- for tabs or sites **you share** from its popup, it reads the parts of the
  page an approved watcher asks for (a declarative extract spec), so the
  daemon can raise events such as "new mail in Gmail".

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
| `background.js` | The service worker: the WebSocket to the daemon, the tab list, and `runExtract`, the only code that touches a page. |
| `popup.html`, `popup.js` | Pairing, and sharing a tab or a site. Deliberately plain. |

Nothing is minified, bundled or vendored; there is no build step.

## Permissions, and why

| Permission | Why |
|---|---|
| `tabs` | To list open tabs with their URL and title. You can turn the list off in the popup; shared tabs are still reported. |
| `scripting` | To run `runExtract` in a tab you shared, in an isolated world (page script cannot see or change it). |
| `storage` | The daemon port, this browser's token, and what you shared. Per-tab shares are kept in session storage and end when the browser closes. |
| `alarms` | A 30-second alarm restarts the connection if Chrome stopped the service worker while idle. |
| Optional host permissions (`https://*/*`, `http://*/*`) | **Requested one site at a time**, when you share a tab or a site from the popup, and only for that site. Nothing is granted at install. |

Incognito windows are not allowed (`"incognito": "not_allowed"`).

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

Open the extension's popup, enter the code, a name for this browser profile
(it becomes `atr://browser/<name>` in events) and the daemon's port, and
press **Pair**. The code is valid for five minutes, works once, and is
discarded after five wrong guesses; codes and attempts are rate-limited.

The daemon answers with a token for this profile, which the extension keeps
in `chrome.storage.local` and sends as the first message of every connection.
The daemon keeps only its SHA-256, in `~/.atr/extension-tokens.json` (mode
0600), bound to this extension's origin.

## Share a tab or a site

In the popup, on the tab you want watched:

- **Watch this tab**: this tab, while it stays on this site;
- **Watch every tab on <site>**: every tab on that origin.

Chrome asks for that site's permission the first time. Nothing you have not
shared is ever read; the daemon also only schedules watchers on tabs the
extension reports as shared, and the extension refuses any other.

Watchers themselves must be approved on the daemon side
(`atr watch approve`); see the docs.

## Revoke it

- From the terminal: `atr extension list`, then `atr extension revoke <name>`.
  The connection is closed at once, the token stops working, and the popup
  says it was revoked.
- From the browser: **Unpair** in the popup forgets the token locally (revoke
  it on the daemon too), or remove the extension.
