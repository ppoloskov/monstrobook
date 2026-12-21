# Audible listening progress sync

Monstrobook can link each user to an Audible marketplace and keep listening
progress in sync in both directions. The official Audiobookshelf web UI is
unchanged. Audible controls live on a small standalone page served by the Go
backend.

## Where to open it

Sign in to Monstrobook first, then open:

- `/audible` when `ROUTER_BASE_PATH` is empty
- `/audiobookshelf/audible` with the default base path

The page reads the same `localStorage.token` that the official web UI stores
and calls the authenticated `/api/me/audible` routes.

## Connect

1. Choose a marketplace: `us`, `uk`, `de`, `fr`, `ca`, `au`, `jp`, `in`, `it`,
   `es`, or `br`.
2. Start login. Monstrobook creates a PKCE verifier, device serial, and Amazon
   OAuth URL.
3. Sign in with your own browser. Amazon finishes on a maplanding URL that
   contains `openid.oa2.authorization_code`.
4. Paste that full redirect URL back into the page. Monstrobook exchanges the
   code, registers the device, and stores the credentials.

The first successful connect runs one full-library sync in the background so
existing Audible positions can land in Monstrobook. Disconnecting removes the
stored link and best-effort deregisters the device.

## Real-time per-book sync

**Audible sync enabled** governs event-driven sync for one book at a time:

- Opening a book (`GET /api/items/{id}` or `GET /api/me/progress/{id}`) or
  starting playback (`POST /api/items/{id}/play`) pulls that title from
  Audible. Newest timestamp wins. Play waits for the pull so the session
  starts at the fresh position.
- Play waits at most the user's pull timeout (default 3 seconds, range 1–30).
  If Audible is slow, playback continues with the local position.
- The same user/item is not pulled again for 45 seconds, so UI refreshes do
  not spam Audible.
- While a session is playing, `POST /api/session/{id}/sync` queues a push of
  that title. Pushes are throttled to once every 3 minutes per user/item.
- Session close, idle reap, offline local-session upload, and
  `PATCH /api/me/progress/{id}` flush promptly when the position moved by at
  least 5 seconds since the last Audible sync.
- Push calls run in the background and do not delay playback responses.

## Scheduled full-library sweep

The sweep is separate from real-time sync and **defaults to Off** for newly
connected accounts. Turn it on only if you start brand-new books in the
Audible app and want them to appear in Continue Listening before you open
them in Monstrobook. Frequencies: Off, Daily (24h), 12h, 6h, 1h, 30m, 15m, or
a custom interval from 5 minutes to 7 days.

**Sync Now** still runs an on-demand full-library sync.

## Matching and conflict rules

- Books match Audible by `books.asin`. If that value is blank, Monstrobook
  looks for a `[B00…]` / 10-character ASIN tag in the item `relPath` or `path`.
- Pull: `GET /1.0/annotations/lastpositions?asins=…`, chunked in groups of 25.
- Push: `PUT /1.0/lastpositions/{asin}` with `asin`, `position_ms`, and `acr`.
  The ACR comes from the last-positions payload, a cached value, or a license
  request. A missing ACR skips that title and does not fail the rest of the
  sync.
- Newest timestamp wins. Differences under 5 seconds are ignored so the two
  sides do not ping-pong.
- Access tokens refresh automatically through `POST /auth/token` and the new
  tokens are saved.

## Storage and rollback

Audible credentials, pending logins, ACR cache, and per-user settings live in
`{CONFIG_PATH}/audible.sqlite`, encrypted with AES-256-GCM using a key derived
from the server token secret. The Audiobookshelf `absdatabase.sqlite` schema
is unchanged, so TypeScript rollback still opens the library database. Opening
an older sidecar file keeps existing `interval_minutes` values and adds
`pull_timeout_seconds` (default 3) when that column is missing.

Tokens are never written to logs or returned by the status API.

## API

All `/api/me/audible` routes require the signed-in user.

| Method | Path | Purpose |
|---|---|---|
| `GET` | `/api/me/audible` | Connection, marketplace, enabled flag, sweep interval (`0` = off), pull timeout, last sync, last result |
| `POST` | `/api/me/audible/connect` | Start login; body `{ "marketplace": "us" }` |
| `POST` | `/api/me/audible/complete` | Finish login; body `{ "redirectUrl": "…" }` |
| `PATCH` | `/api/me/audible` | `{ "enabled": true, "intervalMinutes": 0, "pullTimeoutSeconds": 3 }` |
| `POST` | `/api/me/audible/sync` | Manual full-library sync |
| `DELETE` | `/api/me/audible` | Disconnect |
| `GET` | `/audible` | Settings page |
