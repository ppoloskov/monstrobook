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

Disconnecting removes the stored link and best-effort deregisters the device.

## Sync rules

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

Each user can enable or disable automatic sync and set the interval in
minutes (presets 15, 30, 60, 360, 720, 1440, or a custom value from 5 minutes
to 7 days). **Sync now** runs immediately even when automatic sync is off.

## Storage and rollback

Audible credentials, pending logins, ACR cache, and per-user settings live in
`{CONFIG_PATH}/audible.sqlite`, encrypted with AES-256-GCM using a key derived
from the server token secret. The Audiobookshelf `absdatabase.sqlite` schema
is unchanged, so TypeScript rollback still opens the library database.

Tokens are never written to logs or returned by the status API.

## API

All `/api/me/audible` routes require the signed-in user.

| Method | Path | Purpose |
|---|---|---|
| `GET` | `/api/me/audible` | Connection, marketplace, enabled flag, interval, last sync, last result |
| `POST` | `/api/me/audible/connect` | Start login; body `{ "marketplace": "us" }` |
| `POST` | `/api/me/audible/complete` | Finish login; body `{ "redirectUrl": "…" }` |
| `PATCH` | `/api/me/audible` | `{ "enabled": true, "intervalMinutes": 60 }` |
| `POST` | `/api/me/audible/sync` | Manual sync |
| `DELETE` | `/api/me/audible` | Disconnect |
| `GET` | `/audible` | Settings page |
