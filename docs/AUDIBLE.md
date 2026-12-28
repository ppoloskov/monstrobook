# Audible listening progress sync

Monstrobook can link each user to one or more Audible accounts and keep
listening progress in sync in both directions. The official Audiobookshelf
web UI is unchanged. Audible controls live on a small standalone page served
by the Go backend.

## Where to open it

Sign in to Monstrobook first, then open:

- `/audible` when `ROUTER_BASE_PATH` is empty
- `/audiobookshelf/audible` with the default base path

The page reads the same `localStorage.token` that the official web UI stores
and calls the authenticated `/api/me/audible` routes.

## Connect

1. Choose a marketplace: `us`, `uk`, `de`, `fr`, `ca`, `au`, `jp`, `in`, `it`,
   `es`, or `br`. An optional label distinguishes accounts, for example
   `US Personal` and `UK Family`.
2. Start login. Monstrobook creates a PKCE verifier, device serial, and Amazon
   OAuth URL.
3. Sign in with your own browser. Amazon finishes on a maplanding URL that
   contains `openid.oa2.authorization_code`.
4. Paste that full redirect URL back into the page. Monstrobook exchanges the
   code, registers the device, and appends a new linked account. An omitted
   label defaults to the uppercase marketplace code.

Each successful connect runs one background sync for the new account when
Audible sync is enabled. Disconnecting one account, or all accounts, removes
the stored link and best-effort deregisters the device.

## Real-time per-book sync

**Audible sync enabled** is the user-level master switch for event-driven
sync of one book at a time:

- Opening a book (`GET /api/items/{id}` or `GET /api/me/progress/{id}`) or
  starting playback (`POST /api/items/{id}/play`) pulls that title from the
  enabled linked accounts that own the ASIN. Newest timestamp wins. Play
  waits for the pull so the session starts at the fresh position.
- Play waits at most the user's pull timeout (default 3 seconds, range 1–30).
  If Audible is slow, playback continues with the local position. Opening or
  playing a book pulls on that timeout. If the local position is newer,
  Monstrobook queues a background push instead of waiting for ACR or
  ownership lookups. That push rechecks Audible and does not overwrite a
  newer remote position.
- The same user/item is not pulled again for 45 seconds, so UI refreshes do
  not spam Audible.
- While a session is playing, `POST /api/session/{id}/sync` queues a push of
  that title to every enabled linked account that owns the ASIN.
  Pushes are throttled to once every 3 minutes per user/item. Failed or
  skipped pushes use the same throttle so playback ticks do not retry Audible
  on every update.
- Session close, idle reap, offline local-session upload, and
  `PATCH /api/me/progress/{id}` flush promptly when the position moved by at
  least 5 seconds since the last Audible sync.
- Push calls run in the background and do not delay playback responses.

## Scheduled full-library sweep

The sweep is separate from real-time sync and **defaults to Off**. Turn it on
only if you start brand-new books in the Audible app and want them to appear
in Continue Listening before you open them in Monstrobook. Frequencies: Off,
Daily (24h), 12h, 6h, 1h, 30m, 15m, or a custom interval from 5 minutes to
7 days.

**Sync Now** syncs every enabled linked account, or one account when the
request names `accountId`.

## Matching and conflict rules

- Books match Audible by `books.asin`. If that value is blank, Monstrobook
  looks for a `[B00…]` / 10-character ASIN tag in the item `relPath` or `path`.
- An account owns an ASIN when its ACR cache already has that ASIN, or when
  lastpositions reports `Exists`. `DoesNotExist` means the title has never
  been played in Audible; it does not mean unowned. When a push is needed and
  ownership is still unknown, Monstrobook checks
  `GET /1.0/library/{asin}?response_groups=product_attrs`: the account owns
  the title when `item.asin` matches, and does not own it on HTTP 404. A
  full-library sync pages `GET /1.0/library` from page 1 once per account
  instead of checking each book. Library listing pages are 1-based; `page=0`
  is rejected. Negative ownership is remembered briefly so playback ticks do
  not recheck it. Pull does not perform these library checks. A sidecar ACR
  does not prove ownership.
- When more than one account owns the same ASIN, the newest Audible timestamp
  wins.
- Pull: `GET /1.0/annotations/lastpositions?asins=…`, chunked in groups of 25.
  Live lastpositions responses include `position_ms`, `last_updated`, and
  `status`, and do not include `acr`. Pull does not fetch ACR.
- Push: `PUT /1.0/lastpositions/{asin}` with `asin`, `position_ms`, and `acr`.
  ACR lookup runs only when a push is needed, in this order: the saved ACR
  cache, Libation's sidecar `<title> [<ASIN>].metadata.json` beside the audio
  file (`ContentReference.acr` when `ContentReference.asin` matches), then
  `GET /1.0/content/{asin}/metadata?response_groups=content_reference&drm_type=Adrm&quality=High`
  (`content_metadata.content_reference.acr`). The chosen ACR is cached per
  account and ASIN. The sidecar is read-only; Monstrobook never writes the
  media folder. Sidecar ACR is encoding-specific, so a rejected sidecar push
  falls back to the Audible metadata ACR and replaces the cache. A sidecar
  does not prove account ownership. An account without an ACR for that ASIN
  is skipped and the skip is logged.
- Newest timestamp wins. Differences under 5 seconds are ignored so the two
  sides do not ping-pong.
- Access tokens refresh automatically through `POST /auth/token` and the new
  tokens are saved.

## Storage and rollback

Audible credentials, pending logins, ACR cache, linked accounts, and per-user
settings live in `{CONFIG_PATH}/audible.sqlite`, encrypted with AES-256-GCM
using a key derived from the server token secret. The Audiobookshelf
`absdatabase.sqlite` schema is unchanged, so TypeScript rollback still opens
the library database. Opening an older single-account sidecar preserves that
account as a linked account, copies its settings into `user_settings`, and
rekeys the ACR cache by account id.

Tokens are never written to logs or returned by the status API.

## API

All `/api/me/audible` routes require the signed-in user.

| Method | Path | Purpose |
|---|---|---|
| `GET` | `/api/me/audible` | User settings, linked accounts, last sync, last result |
| `POST` | `/api/me/audible/connect` | Start login; body `{ "marketplace": "us", "label": "US Personal" }` |
| `POST` | `/api/me/audible/complete` | Finish login and append an account; body `{ "redirectUrl": "…", "label": "…" }` |
| `PATCH` | `/api/me/audible` | User settings `{ "enabled": true, "intervalMinutes": 0, "pullTimeoutSeconds": 3 }` |
| `PATCH` | `/api/me/audible/accounts/{accountId}` | `{ "label": "…", "enabled": true }` |
| `POST` | `/api/me/audible/sync` | Sync all enabled accounts, or `{ "accountId": "…" }` |
| `DELETE` | `/api/me/audible/accounts/{accountId}` | Disconnect one account |
| `DELETE` | `/api/me/audible` | Disconnect every account |
| `GET` | `/audible` | Settings page |
