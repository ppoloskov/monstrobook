# Roadmap

Monstrobook currently tracks **Audiobookshelf v2.38.0** compatibility with zero
unexpected Twin-Server Differential Oracle findings (`make verify` passing
across HTTP, all 26 SQLite tables, 3-audience Socket.IO, filesystem/`metadata.json`,
outbound stubs, and bidirectional TS↔Go rollback).

## Planned Features

- [ ] **Kubernetes / Env-Var Configuration** (`internal/config/`,
      `internal/settings/`): extend `Server.WithEnv` / `Email` runtime overlays
      (without polluting `absdatabase.sqlite`) for `OIDC_*`, `SMTP_*`,
      `SCANNER_DISABLE_WATCHER`, `ALLOWED_ORIGINS`, `LOG_LEVEL`, `BACKUP_*`,
      `TRUSTED_PROXIES`, and headless `INIT_ROOT_*` bootstrap.
- [ ] **Organize / Rename Audiobooks on Disk**: template-driven on-disk library
      organization (e.g. `Author/Series/Title`) with dry-run preview, safe
      atomic file moves within library roots, and DB path/inode reconciliation.
- [ ] **Configurable M4B Transcode Source Backups** (`internal/tools/encode.go`,
      `internal/config/`): allow enabling/disabling source audio file backups
      during `encode-m4b` and configuring the backup directory (currently
      `<metadata>/cache/items/<itemID>`).
- [ ] **Pure-Go WebP Cover Encoding**: extend the in-process JPEG/PNG cover
      resizer (`internal/media/`) with pure-Go WebP encoding to remove the
      remaining `libwebp` FFmpeg fallback for `format=webp` covers.

## Open Decisions

| Question                                  | Default until decided |
|-------------------------------------------|-----------------------|
| Run `ANALYZE` at boot (upstream does)     | no                    |
| Port upstream's boot-time `cleanDatabase` | no                    |
