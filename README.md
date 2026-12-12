# Give one, get one

A vending machine for small good things. You drop in a song, a quote, a tip, a snack combo or a wildcard, and a stranger's slip prints out of the tray as a thermal receipt. You can save it as a Story-sized picture or report it.

- **Front end** (`web/`): static HTML, CSS and JS, hosted on GitHub Pages.
- **Back end** (`cmd/hub`, `internal/...`): one small Go server with SQLite, run as a single Alwaysdata site. It's a hub: the vending machine lives under `/vending`, the portfolio site ([prakhar224pratap.github.io](https://prakhar224pratap.github.io)) under `/portfolio`, the racing game [Sunset Apex](https://prakhar224pratap.github.io/sunset-apex/) under `/game`, and more projects can be mounted beside them under their own path.
  - `internal/hub`: shared by every project. Rate limits kept in `hub.db`, so a nap doesn't reset them, and a record of each start and stop.
  - `internal/vending`: the vending machine, in `vending.db`.
  - `internal/portfolio`: the portfolio's endpoints (`wake`, `knock` and the dead drop), in `portfolio.db`.
  - `internal/game`: Sunset Apex's leaderboard and ghosts, in `game.db`.

## How it works

| Piece | What it does |
|---|---|
| `GET /vending/stats` | Total swaps, today's swaps (IST), active slips per slot, and a fresh form token. Counts are cached in memory for 30 s and refreshed after every swap. |
| `POST /vending/swap` | Validates the slip, stores it and draws a different active slip from the same slot in one transaction. The draw is random, weighted `1/sqrt(served+1)`, so new slips surface fast but nobody can predict the next one. It skips your own slips and the last 30 you've seen (kept in the browser's localStorage). |
| `POST /vending/report` | One report per visitor per slip per day. Three distinct reporters flag a slip: it stops being drawn but is never deleted. |
| `GET /watchdog` | For the watchdog (`../watchdog`, a Convex cron every 40 minutes). Runs the dead drop's sweep, reads all three databases, and reports memory, the account's disk total (symlinks such as Alwaysdata's own snapshots are not followed) and the newest verified backup's age and size. No secret: it shows only sizes, ages and "ok". Cached for a minute, and left out of the visitor numbers `wake` shows. Answers 503 if a database or the sweep fails. |
| `GET /game/board?track=`, `GET /game/ghost/{id}`, `POST /game/laps` | Sunset Apex's leaderboard. A lap is three initials, a car, a time and its ghost (the car's position ten times a second). The hub checks the replay against the track's length and the car's top speed and acceleration before keeping it, and keeps the 50 fastest per track; slower ones are deleted. The board also returns each car's fastest lap, so a player can race a ghost in their own car. 240 reads and 12 laps an hour per visitor. |
| `GET /portfolio/wake` | For the portfolio's `wake` shell command. Says whether this request woke the sleeping site and how long it slept, how often it woke in the last 30 days, memory and database sizes, and every kind of visitor data the hub keeps, with counts. Stores nothing. |
| `GET /portfolio/token`, `POST /portfolio/drop`, `POST /portfolio/drop/check` | The portfolio's dead drop (shell commands `send` and `check`). A message waits, unread, until I read it once; its text is deleted 10 minutes later, or 24 hours after that first read if I keep it to answer later. My reply waits until the sender collects it once with their ticket, then is deleted 10 minutes later too. Only a SHA-256 of the 128-bit ticket is stored. Unread messages and uncollected replies go after 14 days, and the last trace of a conversation after 30. A signed form token, a honeypot and 3 messages a day per visitor keep bots out; the drop refuses new messages when 50 are unread. My phone gets a push with the message length only, never the text. |
| `GET /portfolio/admin/drops`, `POST /portfolio/admin/drops/{id}/read`, `POST /portfolio/admin/drops/{id}/reply`, `POST /portfolio/admin/drops/{id}/keep` | My side of the dead drop, behind the admin secret or the inbox key. Use the phone inbox (`GET /portfolio/inbox`) or `deploy/drop.sh`. |
| `POST /portfolio/admin/pair`, `POST /portfolio/inbox/pair` | Phone pairing: the first (admin secret only) pushes a one-time link to my phone; the second trades its code for the inbox key, once, within 10 minutes. |
| `GET /vending/admin/flagged`, `POST /vending/admin/restore/{id}`, `POST /vending/admin/hide/{id}` | Moderation, behind `Authorization: Bearer <ADMIN_SECRET>`. A restored slip is marked approved, so reports no longer auto-flag it. |

**Spam protection, with no CAPTCHA and no third-party calls:**
- a hidden honeypot field
- a signed form token that must be at least 1.5 s old
- 5 swaps an hour per visitor, kept in `hub.db` so the limit survives the site sleeping
- plain text only: links are allowed only in the song slot, and only to Spotify, YouTube or Apple Music
- `MODERATION_MODE=queue` to hold new slips for approval during a spam wave

**Privacy:** the hub's code never stores or logs raw IPs. A visitor is a salted hash of their IP that changes every IST day; it is used only for rate limits, reports, and not handing you back your own slip. Alwaysdata's own access logs (`~/admin/logs/http/`) do record the IP, user agent and path of every request, outside this code's control; the page footer says so.

## Run it locally

You need Go 1.24 or newer (`sudo apt install golang-go`).

```bash
go test ./...                        # 34 tests
go build -o hub ./cmd/hub
DATA_DIR=data ./hub seed seed/vending.json
DATA_DIR=data ./hub                  # API on http://127.0.0.1:8080
python3 -m http.server 8000 --directory web   # page on http://localhost:8000
```

When the page is opened from `localhost`, it talks to `http://127.0.0.1:8080`. Anywhere else, it uses the `api-base` meta tag in `web/index.html`, which is `https://prakhar.alwaysdata.net`.

## Settings (environment variables)

| Variable | Default | Meaning |
|---|---|---|
| `IP`, `PORT` | `127.0.0.1`, `8080` | Alwaysdata sets these for you. |
| `DATA_DIR` | `data` | Where `vending.db`, `hub.db`, `portfolio.db`, the generated `secret` file and the optional `admin-secret` and `ntfy-topic` files live. |
| `ALLOWED_ORIGINS` | `http://localhost:8000,http://127.0.0.1:8000` | Comma-separated sites allowed to call the API (CORS). `https://prakhar224pratap.github.io` covers both the vending machine and the portfolio. |
| `ADMIN_SECRET` | empty (admin off) | At least 24 characters. Better left unset: `deploy.sh` copies the git-ignored `.admin-secret` file to `DATA_DIR/admin-secret` (mode 600), which wins over the variable. Alwaysdata writes a site's environment into its site log on every start, so a secret set there ends up in `~/admin/logs/sites/`. |
| `MODERATION_MODE` | `live` | `queue` holds new slips until you restore them. |
| `SWAPS_PER_HOUR` | `5` | Per visitor. |
| `TRUST_PROXY` | `true` | Read the visitor IP from `X-Real-IP`, which Alwaysdata's proxy sets. `X-Forwarded-For` is ignored: the proxy passes a visitor's own copy through untouched, so it can be forged. |
| `HUB_SECRET` | generated | Overrides the random secret in `DATA_DIR/secret` that signs form tokens and salts visitor hashes. |

## Deploy

### 1. Alwaysdata (the API)

1. **Upload:** run `deploy/deploy.sh`. It tests, builds a static Linux binary, uploads it with the seed file, `backup.sh` and the admin secret to `~/vending`, and seeds the database. The running hub notices the new binary on its next request and restarts itself. It uses your existing SSH key for `prakhar@ssh-prakhar.alwaysdata.net`.
2. **Site** (one time): in the Alwaysdata admin, go to **Web → Sites** and edit `prakhar.alwaysdata.net`, or add a site on that address.
   - **Type:** User program
   - **Command:** `/home/prakhar/vending/hub`
   - **Working directory:** `/home/prakhar/vending`
   - **Environment**, one per line:
     - `DATA_DIR=/home/prakhar/vending/data`
     - `ALLOWED_ORIGINS=https://prakhar224pratap.github.io`
   - Leave the idle time at the default 30 minutes. The site sleeps when nobody visits and wakes on the next request.
3. **Scheduled tasks** (one time, in **Advanced → Scheduled tasks**):
   - **Daily backup:** `/home/prakhar/vending/backup.sh` (set up for 22:30 server time, 03:00 IST). It first runs `hub sweep` for the dead drop (see below), then copies `vending.db` and `game.db` to `~/vending/backups`: the copy is written as `.tmp`, checked with `PRAGMA quick_check`, and only then gets its name, so every `vending-*.db` and `game-*.db` there is whole. It keeps 30 days; Alwaysdata's own backups only cover 3 days.
   - **Weekly phone test:** `/home/prakhar/vending/ping-phone.sh`. One push down the same path a dead-drop notification takes (Alwaysdata → the relay on Convex → ntfy → the phone). If a hop is broken it exits non-zero and Alwaysdata mails the error.
4. **Check:** `curl -s https://prakhar.alwaysdata.net/vending/stats`

### 2. GitHub Pages (the page)

Push this folder to a GitHub repository, for example `vending-machine`. Then, in **Settings → Pages**, set **Source** to **GitHub Actions**. `.github/workflows/pages.yml` publishes `web/` on every push to `main`, at `https://prakhar224pratap.github.io/vending-machine/`.

## The dead drop

**On the phone:** tap a "Someone left a message" notification, or open `https://prakhar.alwaysdata.net/portfolio/inbox`. The first time, pair the phone: run `deploy/drop.sh pair` on the laptop and tap the "Connect this phone" notification. The link carries a one-time code (valid 10 minutes, usable once, kept in the URL fragment so it never reaches a log) that the page trades for the inbox key (`~/.config/vending-machine/inbox-key`, copied to `DATA_DIR/inbox-key` by `deploy.sh`). Typing the key also works. The page keeps the key in that phone's browser, and lists, reads and answers messages. The key opens only the dead drop, not the vending machine's moderation; ten wrong keys an hour per visitor are allowed, then it stops answering. The page is served by the hub itself under a strict Content-Security-Policy.

**On the laptop:**

```bash
deploy/drop.sh                       # list: state and length, never the text
deploy/drop.sh read 3                # show message 3; its text is deleted 10 minutes later
deploy/drop.sh keep 3                # keep it 24 h from the first read, to answer later
deploy/drop.sh reply 3 "Thanks, ..." # the sender collects it with their ticket
deploy/drop.sh pair                  # push a one-time link that unlocks the phone inbox
```

New messages ping my phone with the length only, never the text. ntfy.sh refuses anonymous pushes from Alwaysdata's shared IP (429), so the hub sends them through a small relay in the DWC monitor's Convex app (`dwc-monitor/convex-app/convex/http.ts`), which forwards to a private ntfy topic that only Convex knows. The relay needs a Bearer secret and can't post anywhere else.

- `~/.config/vending-machine/push-relay`: the relay URL and its secret, two lines. `deploy.sh` copies it to `DATA_DIR/push-relay` (mode 600; a file, not an environment variable, because Alwaysdata copies a site's environment into its site log).
- Convex settings: `RELAY_SECRET` (the same secret) and `RELAY_NTFY_TOPIC` (the topic, also in `~/.config/vending-machine/ntfy-topic`). Subscribe to that topic in the ntfy app.
- Without a relay file, the hub falls back to `DATA_DIR/ntfy-topic` (and an optional `ntfy-token`) and pushes to ntfy.sh directly. A failed push is retried once after 20 s; the message stays in the drop either way.

**When the dead drop deletes.** Alwaysdata runs the hub only while it serves requests and stops it after about 30 idle minutes, so the deleting cannot wait for the next visitor. After every dead-drop request the store sets one timer for the next deletion that falls due, so a read message or a collected reply is deleted ten minutes later on the minute (the hub is still up then). Whatever falls due while the site sleeps, such as a pinned message's day running out or the 14-day expiry, is deleted when the hub next starts or stops, and every night by `hub sweep` from `backup.sh`: at most a day late, never early. After a sweep that deleted anything, the write-ahead log is checkpointed and truncated, so older copies of the deleted text do not linger in `portfolio.db-wal`; `portfolio.db` and its side files are owner-only (`0600`).

`portfolio.db` uses SQLite's `secure_delete`, so deleted text is overwritten on disk, and `backup.sh` deliberately leaves it out: a backup would keep what the dead drop promises to delete. Alwaysdata's own nightly backups of the home folder (kept 3 days) can still hold a copy, and the page says so.

## Moderation

```bash
deploy/admin.sh flagged        # what's flagged or waiting
deploy/admin.sh restore 412    # put it back (approves pending slips too)
deploy/admin.sh hide 412       # take it out for good
```

To hold everything for review during a spam wave, set `MODERATION_MODE=queue` in the site's environment and restart the site.

## Before going public

- Put a real contact address in the footer of `web/index.html`, replacing the dashed "contact address to be added" placeholder. Alwaysdata is in France, where hosts must be able to act on abuse reports.
- Add more house slips to `seed/vending.json` whenever you like. Re-running the seed skips the ones already there.
