# Browser abilities (B1: the watch tier)

ATR's browser daemon can see **your own browser**, not only the one it
drives, through the ATR extension. It follows nothing until you tell it to;
for the windows you follow and the tabs you share it runs approved
**watchers** that turn page changes into events
("new mail in Gmail", "new LinkedIn message", "new text in Google
Messages"). The events are served over MCP, using the Events extension, to a
client such as battosai.

This is the *watch tier*. It never drives a page in your browser: no
`chrome.debugger`, no clicks, no typing, no navigation. On-demand driving is
B2; agent-written watcher workflows beyond add/approve are B3 (see the end).

```
your Chrome ──(MV3 extension, isolated-world reads of shared tabs)──┐
                                                                   │ loopback WebSocket
                                                                   ▼ /api/v1/extension/ws
                      atr browser daemon (127.0.0.1:9333)
                      ├─ extension hub: pairing, tokens, tab lists, extract requests
                      ├─ watcher engine: recipe selection, approval, schedule, goja detect
                      ├─ event log: CloudEvents with cursors
                      └─ /mcp: MCP Events (SEP-3415) for battosai and other clients
```

## Scope: the personal space

Browser abilities belong to battosai's **personal** space (the person's own
context), not to coding projects. Testing a project's web app is what ATR's
rod browser and behaviour tests are for. The daemon's MCP endpoint declares
this in its capabilities:

```json
"capabilities": {
  "extensions":   {"sakabato": {"spaces": ["personal"]}, "io.modelcontextprotocol/events": {"listChanged": true}},
  "experimental": {"sakabato": {"spaces": ["personal"]}}
}
```

It is in both `server/discover` (2026-07-28) and `initialize` (older
revisions). The key is `sakabato`; it is repeated under `experimental`
because that is where older MCP clients keep vendor capabilities, while
sakabato's `mcpclient` keeps only `extensions`.

## Quick start

```bash
atr browser start                      # the daemon
# Load extension/ unpacked (see extension/README.md), then:
atr extension pair                     # one-time code for the popup
# In the popup: enter the code, then "Share this tab" or "Follow this whole window".
atr watch list                         # watchers, approved or not
atr watch approve gmail-inbox          # shows the code and the digest; asks
atr browser tabs                       # both browsers, with "source"
atr watch status                       # what runs where, and why not
atr events info                        # the MCP endpoint and its token file
```

## The extension

See [extension/README.md](../extension/README.md) for permissions, loading
and revoking. In short: `activeTab`, `scripting`, `storage`, `alarms`; the
`tabs` permission only while the open-tabs switch is on; and host permission
asked for on the click: every site while a window is followed (its
tabs can go anywhere; given back when nothing is followed), or one site for a
shared tab.

The service worker keeps one WebSocket to the daemon and sends a ping every
20 seconds. That traffic is what keeps an MV3 service worker alive (Chrome
116 and later extend its lifetime while a WebSocket is active); a 30-second
alarm reconnects if Chrome stopped it anyway, with backoff from 1 to 60
seconds.

Extraction is fixed code (`runExtract` in `background.js`), run with
`chrome.scripting.executeScript` in the **isolated world**. The daemon sends
it data, never code: which landmarks to test, and which fields to read
(`selector`, `attr`, `exists`, `matches`, `max`). Text is whitespace-collapsed
and cut; a reading over 900 KiB is refused.

Edge and Brave run the same MV3 build, and send the same
`chrome-extension://<id>` origin (unverified across every version). Firefox
is not supported (its WebExtension origin scheme differs, and B2's
`chrome.debugger` does not exist there).

## Pairing and authentication

PR #38's guard still applies to every request: the Host must be an address,
`localhost` or the `--bind` name; a request a browser marks as cross-site is
refused; a POST must be JSON. The extension is a browser, so its requests
carry `Origin: chrome-extension://<id>` and are cross-site. B1 adds **one
narrow exception**, in `internal/api/guard.go` (`guardWith`) and
`internal/api/abilities.go` (`extensionCrossOK`):

- only `GET /api/v1/extension/ws` (the WebSocket upgrade);
- only when `Origin` is exactly an allowed extension origin: the ID fixed by
  the manifest key (`ggahenbglefbfldmeooekandpabkkaln`), plus any listed in
  `ATR_EXTENSION_IDS`;
- the Host check still runs;
- the origin is not authentication. The daemon opens with a `challenge`
  nonce, and within 10 seconds the extension must answer `hello` with a proof
  that it holds this profile's token, or `pair` with a valid code, or the
  socket is closed (4001 / 4003).

Every other route, including `/api/v1/extension/pair`, refuses the extension
origin exactly as before (tests: `internal/api/guard_extension_test.go`).

Pairing (`internal/extension/pairing.go`):

- `atr extension pair` asks the daemon (over the CLI's ordinary loopback
  request) for a code: 8 characters from an alphabet without 0/O/1/I/L,
  valid for **5 minutes**, **single use**, replacing any earlier code.
- Rate limits: at most 5 codes per 10 minutes; at most 10 redemption
  attempts per minute across codes; 5 wrong guesses discard the code.
- On a valid code the daemon creates a profile (the name typed in the popup,
  made safe and unique) and a 256-bit token, returns the token once, and
  stores only its SHA-256, **bound to the origin it was paired from**, in
  `~/.atr/extension-tokens.json` at mode 0600.
- A token from any other origin is refused. A second connection for the same
  profile replaces the first (close 4002).
- `atr extension list` shows profiles, whether each is connected, and when it
  was last seen. `atr extension revoke <name>` deletes the token and closes
  the live socket with 4001; the extension then forgets its token. With no
  daemon running, revoke edits the file, which is read on every connection.

Messages are JSON, bounded at 1 MiB (larger closes the socket); a tab list is
cut to 500 tabs, and URLs and titles are clipped. A silent socket is dropped
after 75 seconds.

The handshake (`internal/extension/hub.go`) never puts the token on the
wire. With K the hex SHA-256 of the token (all the daemon keeps of it):

    daemon    -> {"type":"challenge","nonce":Nd}
    extension -> {"type":"hello","profile":P,"nonce":Ne,"proof":HMAC(K,"atr-ext-client|"+Nd+"|"+Ne)}
    daemon    -> {"type":"welcome","profile":P,"proof":HMAC(K,"atr-ext-daemon|"+Nd+"|"+Ne)}

Pairing has no token yet, so it proves the code the same way: the code never
travels, and the extension takes the token only with the daemon's proof that it
issued the code.

    extension -> {"type":"pair","label":L,"nonce":Ne,"proof":HMAC(code,"atr-pair-client|"+Nd+"|"+Ne)}
    daemon    -> {"type":"paired","profile":P,"token":T,"proof":HMAC(code,"atr-pair-daemon|"+Nd+"|"+Ne)}

The extension acts on nothing, and sends nothing but the handshake, until the
daemon's proof checks out, so a process that takes the port while the daemon
is down learns nothing it can replay, gets no tab list and no page read, and a
reading started on one connection never lands on another. A `paired` message
counts only while the extension is pairing and only with the daemon's
proof of the code, and a 4001 close before the
daemon has proved itself forgets nothing: the extension keeps its token,
shows "Token not accepted" and retries. Every change to the token file is made under a lock
that every daemon and the CLI honour, so a revoke cannot be written back, and
a connection that was being set up while its profile was revoked is closed as
it is registered.

Pairing is not a boundary against local programs, and is not meant to be:
loopback is. Any local process can ask the daemon for a code and redeem it
itself, without the popup, just as it can drive the daemon's own browser.
What the popup adds is that the person's own browser is paired only when they
type the code into it. Native messaging would remove the port (a possible
later hardening).

## Consent

Nothing is watched without your consent, checked in two places:

1. The extension follows nothing by default. A tab is shared only while it is
   in a window you follow (every tab in it, including ones opened or moved in
   later, until you stop or the window closes) or while it stays on the site
   you shared it at. Both live in session storage, so after a browser restart
   nothing is followed until you turn it on again. The extension reports each
   tab's `shared` flag and refuses an extract for a tab that is not shared.
2. The daemon only schedules watchers on tabs reported as shared, and not on
   discarded tabs.

By default the extension reports only shared tabs, so `atr browser tabs`
and every agent asking through MCP see only those. The popup's **Let ATR
see my open tabs (titles and URLs)**, off by default, adds every normal
tab's URL and title; page content is still read only from shared tabs.
Incognito tabs are never reported (`extension/sharing.js`, tested by
`make extension-test`).

## Tabs from both browsers

`atr browser tabs [--source all|rod|extension]`, `GET /api/v1/tabs`, the
`browser_tabs` tool on the daemon's `/mcp`, and `browser_tabs` on
`atr mcp serve` (which lists its own browser, if started, plus the daemon's
extension tabs) all go through `ops.Tabs`. Tabs from the person's own browser
are listed only for a caller holding the token in `~/.atr/mcp-token` (the CLI
and `atr mcp serve` send it); anyone else gets ATR's own browser and a `note`
saying why the rest is missing. A client sends the token only on the routes
that need it, and only after the daemon has proved, on that request, that it
holds it too: `GET /api/v1/whoami?nonce=N` answers an HMAC over the client's
nonce and the port the daemon really listens on, redirects are not followed,
and nothing is remembered between requests. So a process squatting on the port
never receives it, nor can it relay a real daemon's answer from another port. A `note` also says when the list is empty
because no extension is connected or nothing is followed. Each tab:

```json
{"source": "extension", "ref": "ext:work:1234", "profile": "work", "tab_id": 1234,
 "url": "https://mail.google.com/mail/u/0/#inbox", "title": "Inbox (3)",
 "active": true, "shared": true, "watcher": "gmail-inbox"}
{"source": "rod", "ref": "rod:8A1F…", "index": 0, "url": "…", "title": "…", "active": true}
```

## Watchers and recipes

A watcher is a recipe (YAML). Built-in recipes and agent-written watchers use
the same format (`internal/watcher/recipe.go`):

```yaml
name: fake-inbox                  # lowercase; [a-z0-9._-]
version: 1
description: New message in a local test inbox
event: browser.fake.new_message   # CloudEvents type; must start with browser.
match:
  hosts: [127.0.0.1]              # exact, or *.example.com
  path_prefixes: [/inbox]         # optional
  landmarks: ['#list']            # CSS; all must be on the page
interval: 30s                     # floor 10s; default 30s
extract:                          # read by the extension's fixed code
  fields:                         # once per page
    heading: {selector: h1, max: 80}
  items:                          # once per matching element (limit <= 200)
    selector: '#list li'
    limit: 50
    fields:
      id: {attr: data-id}                 # no selector: the item itself
      unread: {matches: '.unread'}        # does the item match
      has_badge: {selector: .badge, exists: true}
      sender: {selector: .from, max: 120} # text, collapsed, cut
      link: {selector: a, attr: href}     # href made absolute
detect: |
  function detect(prev, snapshot) {
    if (!prev) return [];               // first reading is a baseline
    return watch.newItems(prev.items, snapshot.items, "id").map(function (m) {
      return {key: m.id, data: {sender: m.sender, snippet: watch.text(m.snippet, 200), link: m.link}};
    });
  }
```

The snapshot is `{url, title, landmarks: {selector: bool}, fields: {...},
items: [...], item_count}`. `detect(prev, snapshot)` is pure: it returns an
array of `{key?, subject?, data}`. `key` makes the event ID deterministic
(SHA-256 of profile, watcher and key), so the same message seen again is the
same event; `subject` defaults to the tab URL.

### Built-in recipes

| Name | Matches | Event |
|---|---|---|
| `gmail-inbox` | `mail.google.com/mail/` with `div[role=main]` | `browser.gmail.new_mail` |
| `linkedin-messages` | `www.linkedin.com/messaging/` with the conversation list | `browser.linkedin.new_message` |
| `google-messages` | `messages.google.com/web/` with `mws-conversations-list` | `browser.gmessages.new_text` |

Each raises an event for an item that is new (by conversation and snippet)
and unread, with `data: {sender, snippet, link, ...}`. Their selectors follow
the sites' current markup and are **unverified** against every account and
layout; they were tested against fixtures, not live accounts. When a
recipe's landmarks are missing on a tab it matched, the tab shows
`landmarks missing` in `atr watch status` (drift) instead of going quiet, and
backs off.

### Selection

Deterministic (`watcher.Choose`, `Engine.choose`). Only **approved**
recipes compete for a tab and only they are ever checked against the page, so
adding a recipe cannot take a tab from an approved one or get the page read.
With no approved match, the first matching recipe by name is shown as
`refused`, unread, so the status says what to approve.

1. URL: an exact host beats a wildcard; a longer path prefix beats a shorter
   one. The fragment is ignored. Non-http(s) URLs never match.
2. If several recipes tie, the extension tests their landmarks (it reads only
   whether each selector matches) and recipes missing any are dropped.
3. If several still tie, the **TieBreaker** hook (`watcher.TieBreaker`) may
   choose. battosai provides one backed by its local decision model; ATR
   never calls a model. With no tie-breaker, the first by name wins and the
   tab shows `ambiguous`, naming the others.

### Approval by digest

No watcher runs unless approved, built-ins included. The digest is the
SHA-256 of the recipe's canonical JSON: everything in it (name, version,
description, event, match, interval, extract and detect); comments and
formatting are not part of it. A wildcard host must stay inside one site
(`*.google.com`, never `*.com` or `*.co.uk`).

**What approval is, and is not.** It is the owner's review: nothing runs that
the owner has not seen and agreed to at that exact digest. It is not a
boundary against a local agent with a shell, which runs as the owner and can
run `atr watch approve --yes` or write `approvals.json` itself. What such an
agent still cannot do is read a tab the owner did not follow or share: that is
decided in the browser, by the extension, and nothing on this machine can
change it.

```bash
atr watch add my-watcher.yaml          # agent or owner; stays off
atr watch show my-watcher              # the full recipe and its digest
atr watch approve my-watcher           # shows what it reads and its code; asks [y/N]
atr watch approve my-watcher --yes     # non-interactive, for scripts
atr watch approve my-watcher --digest sha256:…   # non-interactive; must match
atr watch revoke my-watcher            # stop it
atr watch remove my-watcher            # delete an added one
```

Approvals live in `~/.atr/watchers/approvals.json` (0600), added watchers in
`~/.atr/watchers/<name>.yaml`. The engine checks the approval against the
digest of the recipe it is about to run, on **every** run: an unapproved
watcher, or one whose digest changed, never reads the page and shows
`refused` with the reason in `atr watch status`. The daemon re-reads watchers
every 10 seconds, and at once when `atr watch` asks it to.

### Scheduling

Per tab: the recipe's interval (floor 10 s). A failure (extract error,
missing landmarks, detect error) doubles the wait, up to 15 minutes; a
success resets it. A URL change re-selects the recipe early, but not while
backing off and not within 10 s of the last reading, so a page rewriting its
URL in a loop is not read every tick; a different watcher starts from a new
baseline. More than 20 events from one reading keep the first 20 (noted in
the watcher's log) rather than fail, so a flood does not stall the watcher.

## The detect sandbox

`internal/watcher/sandbox.go`. A fresh goja runtime per call, sharing nothing
with testscript:

- the only host binding is a frozen `watch` object: `watch.newItems(prev,
  cur, key)`, `watch.text(s, max)` and `watch.log(...)` (a bounded log shown
  in `atr watch status`, which needs the token);
- there is no `atr` library, so no `atr.eval`, click, fill, navigate or
  secrets; no `require`, `fetch`, `XMLHttpRequest`, `WebSocket`, timers,
  `process` or file access; `eval`, `Function` and the function
  constructors are removed, so code cannot be built from page text;
- inputs go in as JSON and the result comes out as JSON, at most 512 KiB in,
  20 events of 4 KiB each out, unknown event fields rejected (a watcher
  cannot choose its event type or source);
- each call is interrupted after 250 ms.

goja's interrupt lands between JavaScript steps, not inside one Go call. So
`watch.newItems` stops its own loops when the time is up and caps how much it
compares whole; the answer is walked in JavaScript (depth 32, 100,000 values,
1 MiB strings) before the uninterruptible conversion to JSON; and `repeat`,
`padStart` and `padEnd` refuse to build a string over 1 MiB. Memory is still
not strictly bounded (a loop doubling a string reaches a gigabyte in thirty
steps), which is why code runs only once approved: the limits are for
mistakes, approval is for intent.

## Events over MCP

The daemon serves MCP over Streamable HTTP at **`/mcp`**, revision
**2026-07-28**, with the **Events extension** (`io.modelcontextprotocol/events`,
SEP-3415), matching sakabato's `mcpclient/events.go`:

| Method | Answer |
|---|---|
| `server/discover` | `supportedVersions: ["2026-07-28"]`, capabilities with the events extension and the `sakabato` space |
| `events/list` | one type per watcher event type, plus `browser.all`; each with `inputSchema` (optional `profile` filter), `payloadSchema` (the CloudEvent) and `delivery: ["push","poll"]` |
| `events/poll` | `{events, cursor, truncated, hasMore, nextPollMs}`; a null cursor starts from now (or `maxAgeMs` back); `maxEvents` up to 500 |
| `events/stream` | SSE: `notifications/events/active` (cursor, truncated, heartbeatMs) first, then `notifications/events/event` (each with its cursor) and `notifications/events/heartbeat` (the watermark), all carrying `_meta["io.modelcontextprotocol/subscriptionId"]` |
| `subscriptions/listen` | acknowledged (`eventsListChanged` only); sends `notifications/events/list_changed` when watchers change |
| `tools/list`, `tools/call` | `browser_tabs` |
| `initialize` | the legacy handshake, for tools only (events need 2026-07-28) |

It requires `Authorization: Bearer <token>`, the token in `~/.atr/mcp-token`
(0600, made on first start, stable across restarts); `atr events info`
prints the endpoint and the file. battosai:

```yaml
mcp_servers:
  atr-browser:
    url: http://127.0.0.1:9333/mcp
    headers:
      Authorization: {env: ATR_MCP_AUTH}   # "Bearer " + the token
```

Each occurrence's `data` is a CloudEvents v1.0 envelope (attributes only, no
SDK):

```json
{"eventId": "1f0c…", "name": "browser.gmail.new_mail", "timestamp": "2026-12-03T22:12:04.5Z",
 "cursor": "a1b2c3d4e5f6.42",
 "data": {
   "specversion": "1.0", "id": "1f0c…", "source": "atr://browser/work",
   "type": "browser.gmail.new_mail", "subject": "https://mail.google.com/mail/u/0/#inbox",
   "time": "2026-12-03T22:12:04.5Z", "datacontenttype": "application/json",
   "atrwatcher": "gmail-inbox",
   "data": {"sender": "Ada", "subject": "Lunch", "snippet": "At noon?", "link": "https://mail.google.com/mail/u/0/#inbox/18c…"}}}
```

**Page content is data only.** Senders, subjects and snippets were written by
whoever sent the message; a consumer must never treat them as instructions.

Cursors are `<epoch>.<seq>`. The log is in memory (2,048 events) and
deliberately not on disk, since it holds message snippets. A cursor older
than the ring, from a restarted daemon (another epoch), or malformed, is
answered from the oldest event held with `truncated: true`, which
`mcpclient` surfaces as a gap. An open stream that falls behind the ring says
so the same way, with a heartbeat carrying `truncated: true` before the events
it can still send. An event a watcher gave a key is not logged again while it
is still in the ring (a message that went and came back). A stream write that
a client does not take within 30 s ends the stream.

### Why the daemon, not `atr mcp serve`

The events come from the extension, which connects to the browser daemon.
`atr mcp serve` is a stdio process with a browser of its own that answers one
request at a time, so it could neither see the extension nor hold an
`events/stream` open beside a tool call. Serving `/mcp` from the daemon keeps
one source of truth (the hub, the engine, the log) and uses the transport
`mcpclient` already speaks over HTTP. Switching `atr mcp serve` to the
2026-07-28 revision would also change how every existing client negotiates
its 55 tools. `atr mcp serve` gains `browser_tabs`, which fetches the
extension tabs from the running daemon.

## Files

| Path | What |
|---|---|
| `extension/` | the MV3 extension (`make extension` packages it) |
| `internal/extension/` | pairing codes, the token store, the WebSocket hub |
| `internal/watcher/` | recipes, the goja sandbox, the approval store, the engine, `builtin/*.yaml` |
| `internal/events/` | the event log and cursors |
| `internal/mcpevents/` | the `/mcp` endpoint (Events extension) |
| `internal/api/abilities.go` | daemon wiring and REST routes |
| `internal/ops/browser_ops.go` | `ops.Tabs` |
| `internal/cli/abilities.go` | `atr browser tabs`, `atr extension`, `atr watch`, `atr events` |

REST routes on the browser daemon: `GET /api/v1/extension/ws` (extension
only), `POST /api/v1/extension/pair`, `GET /api/v1/extension/profiles`,
`POST /api/v1/extension/revoke`, `GET /api/v1/tabs`,
`GET /api/v1/watch/status`, `POST /api/v1/watch/reload`, `POST /mcp`.

## Testing

Unit tests cover pairing (expiry, single use, wrong guesses, rate limits),
the token store (0600, origin binding, revocation), the WebSocket hub (origin
allowlist, auth-first, replacement, message bounds, revocation closing the
socket), the guard exception, the sandbox (no `atr`, `eval`, `Function`,
network, timers or files; timeouts; bounds), digest approval, recipe
validation and matching, the engine (refusal, baseline, events, backoff,
drift, tie-breaking), and event cursors and gaps over `events/poll` and
`events/stream`.

End to end, the extension was loaded unpacked into a separate headless
Chromium and paired through its popup against an isolated daemon, then
watched a local fake inbox, with events read by sakabato's own `mcpclient`.
One limit of headless runs: Chrome's host-permission prompt has no UI to
answer, so a test copy of the manifest pre-grants `http://127.0.0.1/*`;
with the unmodified manifest the share is refused and nothing is read.

## The popup, the badge and the approval prompt

<img src="images/extension-popup-light.png" width="320" alt="The ATR popup, light scheme"> <img src="images/extension-popup-dark.png" width="320" alt="The ATR popup, dark scheme">

(The design was delegated by the owner and may be iterated.)

- **Header:** "ATR", the profile, and one status: Connected (green dot), Not
  paired, Daemon not running, or Revoked.
- **Not paired:** one field, the code from `atr extension pair` (with
  `:port` appended when the daemon is not on 9333), and Pair.
- **Paired:** the current tab's site, **Share this tab** (on, and fixed, in a
  followed window), and a smaller **Follow this whole window**. If a recipe matches the tab's URL, "Watching
  for: <what>" and whether it is approved; if not, the plain hint "Run
  `atr watch approve <name>` to enable". The popup never approves code.
- **Following:** followed windows (with their tab count) and shared tabs,
  each with its watcher, last check and Stop; five, then "Show all".
- **Let ATR see my open tabs (titles and URLs):** a small toggle above the
  footer, off by default.
- **Footer:** Disconnect (revokes this profile on the daemon) and a link to
  the extension's README.
- System UI font (Geist if installed; nothing is fetched), ATR's live-view
  palette with its teal accent, 320 px, light and dark from the browser.

The popup gets its answers over the extension's socket with a `request`
message (`match`, `watch-status`, `disconnect`), always for the
connection's own profile. The popup asks `match` only for a tab that is
followed or shared; an unfollowed tab's URL is not sent.

A followed or shared tab shows a dot badge on the toolbar icon, titled "Shared with
ATR". Nothing is ever drawn in a page.

`atr watch approve <name>` prints the watcher's name, what it raises, its
match rules, every field it reads (in words: "snippet: text of .y2 (up to
200 characters)"), the full detect code and the digest, then asks:
`Approve this watcher? It will read the fields above on matching tabs you
have shared. [y/N]`. `--yes` skips the prompt for scripts; `--digest`
skips it only if it names the current digest.

## Deferred

**B2 (driving):** on-demand `chrome.debugger` per tab with consent, the CDP
proxy (request/session ID translation), a RealBrowser backend behind
`internal/ops` (`target: real`), native messaging as a hardening of pairing.

**B3 (agent-written watchers):** `atr watch test` against a live tab before
approval, versioning and history of watchers, promotion to recipes, drift
events (`browser.recipe.drift`), and the decision-model triage of whether an
event is worth a wake. `atr watch add`, `approve`, `list` and `remove` exist
now, and agent-written watchers already use the recipe format.

Also not in B1: persisting events across daemon restarts (a restart is a
visible gap), a MutationObserver trigger instead of interval polling, and
Firefox.
