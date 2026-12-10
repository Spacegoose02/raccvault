# RaccVault build plan

## Stack

- **Backend:** Go (stdlib `net/http`), one static binary, no CGO.
- **Database:** SQLite (`modernc.org/sqlite`, pure Go) in WAL mode. Enough for a single-server self-hosted app; the schema avoids SQLite-only tricks so Postgres stays an option.
- **Storage:** plain files under `/data/files`, named by random id. Original name, size, SHA-256 and MIME type live in the database.
- **Frontend:** plain HTML, CSS and JavaScript embedded in the binary. No build step. Can move to a framework later if the UI grows.
- **Packaging:** multi-stage Dockerfile to a distroless image, `docker-compose.yml`, and an Unraid template.
- **Sync clients (Phase 4):** Go as well, so the Windows and Linux sync agent shares code (chunking, hashing, API client) with the server. Android viewer in Kotlin.

Why Go: tiny image, low RAM on an Unraid box, easy streaming of huge files, good fit for background workers and for cross-platform sync clients later.

## Phase 1: MVP (done)

Upload, download, share links, expiry, password downloads, download limits / burn after reading, expiry cleanup worker, username/password sign-in, SHA-256 checksums, basic rate limiting, Docker and Unraid config.

## Phase 2: Day-to-day use (done)

- SSO via Tinyauth / OIDC (trusted forward-auth header first, then native OIDC)
- Chunked and resumable uploads (tus protocol) for multi-GB files over flaky links
- In-browser previews (images, video, audio, PDF, text)
- Folders, folder sharing and on-the-fly zip downloads
- File request links (reverse drop: others upload to you)
- Trash / soft delete

## Phase 3: Multi-user and hardening (done)

- SSO providers (OIDC) configured inside the app

- More users, RBAC and per-share permissions
- Storage quotas and an admin dashboard
- Audit and access logs viewable in the UI
- Thumbnail and metadata background worker
- Deduplication via content-addressed storage (files already carry SHA-256)
- File versioning
- Malware scanning hook (ClamAV)

## Phase 3.5: Everyday polish (done)

- Test suite covering the HTTP API, plus CI
- Email alerts (request uploads, share downloads, quota, malware) with per-user choices
- "My shares" page
- File search and sortable listings

## Phase 4: Sync apps

- Windows and Linux folder sync agent
- Conflict resolution strategy (keep both, last-writer-wins with versioning)
- `.syncignore` rules with sensible defaults (Thumbs.db, .DS_Store, node_modules, lock files)
- Delta / block-level transfers
- Selective sync and on-demand virtual files
- Android and desktop viewers, Android auto-upload and share-sheet integration
