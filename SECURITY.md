# Security

## Threat model

feedreader is a **multi-user application for a private network**. Every page
needs a sign-in, and each account sees only its own data. Users are treated as
untrusted by one another, but not by the administrator, who controls the
server and its database file. Its security still rests on where you run it:

- Put it behind a reverse proxy that only admits clients from your network
  (example: [deploy/Caddyfile.snippet](deploy/Caddyfile.snippet)), and make sure
  only the proxy can reach feedreader's port: bind `FR_LISTEN` to the right
  interface and firewall the port. Then check from another machine on your
  network that the port really is closed. The default listen address is
  `127.0.0.1:8080`.
- Never expose it directly to the internet. For remote access use a VPN such as
  Tailscale or WireGuard.
- Over plain HTTP the session cookie travels in clear text: anyone who can
  watch your network traffic can take over a session. Serve it over HTTPS
  (the reverse proxy) if you share the network with people you don't trust.
- **With `FR_SIGNUP=invite` (the default) every invited user can make the
  server fetch addresses on your own network and see what comes back**,
  because a feed URL can point anywhere and private addresses are allowed
  unless you set `FR_FETCH_PRIVATE=deny`. That is the accepted cost of
  following feeds hosted on your LAN: invite only people you would trust with
  that. `FR_SIGNUP=open` turns private fetches off by default, for everyone
  (the administrator's LAN feeds too). Accounts created while sign-up was
  open stay when you switch back to `invite`, and private fetches then
  become allowed for them too.

Within that model the application defends against attacks that reach a LAN
service through the user's own browser or through hostile feed content:

| Threat | Mitigation |
| --- | --- |
| Guessing or stealing a sign-in | Passwords are stored as argon2id hashes (19 MiB, 2 passes; re-hashed on sign-in when the parameters change), at least 12 characters. At most two hashes run at once; a sign-in for an unknown username costs the same as for a real one. After 5 wrong passwords for a username, each further try waits longer, up to 15 minutes (no lockout, so nobody can lock another person out). Sessions are 256-bit random tokens stored only as SHA-256 hashes, in an `HttpOnly`, `SameSite=Lax` cookie (`__Host-` and `Secure` when you sign in over HTTPS); they end after 7 days unused or 30 days in all, are replaced at every sign-in, end at sign-out (a POST), and all others end when the password changes. Pages are sent with `Cache-Control: no-store`. |
| Taking the first account before you do | The setup link is printed to the log only while no administrator exists. Its 256-bit code is in the URL fragment (never sent in a request line, so never in access logs), compared in constant time, and works once: the account is claimed with a single conditional update. |
| Misusing invite links | Single-use, valid for 7 days, revocable, stored only as SHA-256 hashes; the code is in the URL fragment. Without a live invite no password is hashed and nothing is revealed about usernames. At most 20 unused invites, 50 accounts. Only the administrator can see the Users page (everyone else gets 404). |
| One user reading or changing another's data | Every query on user data is scoped to the signed-in account in the storage layer, and the database refuses (by trigger) to link one user's rows to another's. Ids are never reused. Requests for another user's ids answer 404, as for ids that do not exist. |
| One user exhausting the server for everyone | Per-account caps (500 sources, 200 folders, 1000 tags, 50 digests, 100 transcripts waiting), checked inside the statement that inserts. On-demand fetches are paced per account (refreshing everything: 5, then one every 5 minutes; one source: 10, then one every 30 seconds; add-flow checks: 20, then one every 15 seconds), on top of the server-wide fetch limits below. |
| Making the server fetch addresses on your network (SSRF) | With `FR_FETCH_PRIVATE=deny` (the default only under `FR_SIGNUP=open`) every connection is checked at dial time, so redirects and DNS rebinding are covered. Loopback, RFC 1918, link-local (including cloud metadata), CGNAT, ULA, unspecified, multicast, reserved and documentation ranges are refused, as are IPv4 addresses written as IPv6 (IPv4-mapped, NAT64, 6to4, Teredo). `HTTP(S)_PROXY` is ignored, since through a proxy the check could not see the target. With `allow` (the default otherwise) private addresses can be fetched: see above. |
| Malicious feed HTML (XSS) | All feed HTML is sanitized with an allow-list (bluemonday) before storage; the UI renders summaries only as escaped plain text; `html/template` auto-escaping and URL filtering; strict Content-Security-Policy (`script-src 'self'`, no inline script or style). |
| Cross-site request forgery from other websites | Go's `http.CrossOriginProtection` rejects cross-origin state-changing requests (`Sec-Fetch-Site` / `Origin` checks); all state changes use POST. |
| DNS rebinding (a hostile web page whose host name is pointed at your server) | Host allowlist: requests whose `Host` is not `localhost`, an IP literal, the `FR_LISTEN` host or a name in `FR_ALLOWED_HOSTS` are refused with 421 before any handler runs; `X-Forwarded-Host` is ignored. |
| Clickjacking | `frame-ancestors 'none'` and `X-Frame-Options: DENY`. |
| Leaking your server's host name to third parties | `Referrer-Policy: no-referrer`; outbound links use `rel="noopener noreferrer"`. |
| Oversized or hostile feeds | 10 MB cap on the decompressed body (gzip-bomb safe), request timeouts, at most 5 redirects, http/https only. Because parsing can need far more memory than the document's size, documents are also checked against structural limits before parsing (nesting depth 100, 200,000 XML elements and attributes, 64 namespaces in scope, 10,000 items; 200,000 JSON values), and each HTML field is bounded before and after sanitizing. Titles are capped at 200 characters and URLs at 2048 bytes. |
| Abusing "subscribe anyway" (a YouTube channel whose feed is down) to store a source that was never checked | The confirm form only carries the user's consent; the server decides. It stores such a subscription only for the canonical YouTube channel feed URL (never a channel's *Videos only* or *Shorts only* feed), built from a channel ID matching the `UC` + 22 characters format, after its own fetch of that feed answered `404` or `5xx`, and after a page of that channel served from YouTube named the same channel: `https://www.youtube.com/channel/<id>` (built from that ID alone, one request), or the channel's own `@handle`, `/c/…` or `/user/…` page fetched moments before to resolve the URL. The channel name read from that page is reduced to one line of plain text of at most 200 characters and rendered escaped. |
| Hostile answers to transcript requests (off until turned on in the UI; `FR_TRANSCRIPTS=false` forbids them) | At most two requests each time a video is checked, both to `www.youtube.com`: a POST to its player API, and a GET of the caption URL from that answer, made only when it is `https://www.youtube.com/api/timedtext` for the same video. Neither follows a redirect, so the signed caption URL reaches no other host. Each time a video is queued (by a poll, or by the user’s button) it is checked a bounded number of times, hours apart: at most 3 failed tries (one when its caption track is over the size cap), one more check after an answer without captions, and every 6 hours for at most a week while it has not aired; after a refusal (of a transcript request or of a request of the YouTube fallback, which share this pause) nothing is requested for at least an hour, also after a restart. Answers get the same size cap and timeouts as feeds and are decoded within fixed limits (4 MB player answer, 200 caption tracks); the transcript is cut at 200,000 characters, stored as plain text and shown only as escaped text, loaded only when its tab is opened. Requests are made only while all three switches allow them (`FR_TRANSCRIPTS`, the user's own setting, the source's), checked when a video is queued and again before each request; turning a switch on queues nothing. The "Fetch transcript" button (a POST, behind the same cross-origin protection as every action) only queues a video of a YouTube source: it cannot make requests faster than the queue's 10-second spacing and refusal pause, and a fetched transcript is never requested again. |
| Hostile answers from YouTube's web API, read when a channel's feed is down (`FR_YOUTUBE_FALLBACK`, on by default; `false` turns it off) | Only after a channel's feed (or its *Videos only* / *Shorts only* list) answered `404` or `5xx` without `Retry-After` (with one it is a rate limit: nothing more is asked of that host), never for a healthy feed or with the switch off. Two fixed endpoints on `www.youtube.com`, both POST without redirects and without cookies, API key or account: `/youtubei/v1/browse` (one per tab the source follows, at most 2) and `/youtubei/v1/player` (one per video not stored yet, at most 15); no URL is ever taken from an answer, and no page is fetched to learn a client version. Requests go one at a time, at least a second apart across all sources and the add flow, inside the source's poll (still one request in flight per source). Answers are capped before decoding (2 MB per tab, 256 KB per video, also while reading, so a compressed answer is never inflated further) and read without allocating for what is skipped; only the selected tab that matches the request is read (never the page header, other tabs or further pages), at most 15 video IDs of 11 base64url characters each. A video's details are kept only when the answer is about that video of that same channel and dates it in RFC 3339, no more than an hour ahead (clock skew); title (4 KB), description (32 KB) and channel name (1 KB) are cut while decoding, then stored through the same path as feed entries (plain text, escaped), with the link, GUID and thumbnail built from the video ID alone. A refusal (`401`, `403`, `429`, a redirect, a web page, a bot check) pauses every request to YouTube's web API, transcripts included, for at least an hour, also across a restart; while paused, no such request is made. A failure is recorded as the feed's own, as without the fallback. |
| Choosing a YouTube channel's *Videos only* or *Shorts only* feed to make feedreader fetch something else | The feed URL of a mode is built only from a channel ID matching the `UC` + 22 characters format (`https://www.youtube.com/feeds/videos.xml?playlist_id=UULF…` or `UUSH…`); the form only names the mode, and the server rebuilds the URL from the channel ID of the YouTube channel feed being added or switched. No other host is contacted. A mode feed that fails is never replaced by the channel's feed. It is never stored as a new source before its feed answered: a switch only marks the source so that the new list's first document follows the initial-add rule, and its failures are shown (⚠ after 3) like any source's, never as *Waiting for the first fetch*. |
| SQL injection | Parameterized queries only. |
| Credentials in feed URLs (`https://user:password@…`, a token as the user name, or a token in the query) leaking into logs | Log lines, error messages and stored fetch errors show such URLs with their whole userinfo and every query value replaced by `xxxxx` (the parameter names stay, and so do the public `channel_id`, `playlist_id`, `v` and `list` of YouTube's URLs). A token in the path cannot be told apart and is shown. A source's last error, shown to its user, names the kind of failure, never the addresses the server dialled or resolved. |

YouTube's web API (`/youtubei/`), which video transcripts and the fallback for a channel whose feed is down use, is not a documented or public API: YouTube's `robots.txt` disallows it, as it disallows `/feeds/videos.xml`, and its terms may not allow automated use. feedreader uses it only for what you ask for (transcripts once you turn them on, the fallback when a feed is down), from your own connection, slowly. Turn either off with `FR_TRANSCRIPTS=false` or `FR_YOUTUBE_FALLBACK=false` if you do not want it.

Out of scope: protection against the administrator, or anyone with access to the
server's data directory, who can read every account's data; and protection of
the session cookie over plain HTTP against someone who can watch the network.

## Reporting a vulnerability

Please report security issues privately through GitHub's
[private vulnerability reporting](https://docs.github.com/en/code-security/security-advisories/guidance-on-reporting-and-writing-information-about-vulnerabilities/privately-reporting-a-security-vulnerability)
("Security" tab → "Report a vulnerability") rather than opening a public issue.
