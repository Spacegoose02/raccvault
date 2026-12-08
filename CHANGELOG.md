# Changelog

## v1.0.0 (2026-12-08)

First tagged release of RaccVault.

### Highlights
- **Uploads**: chunked, resumable uploads (survive dropped connections and page reloads), drag and drop, and **paste to upload** with Ctrl+V / ⌘V for screenshots, copied photos and files copied in Explorer or Finder. Works on request pages too.
- **Sharing**: share links for files or whole folders, with expiry, optional password and download limit. Folder links offer an on-the-fly .zip.
- **File request links** so people without an account can upload into one of your folders.
- **Folders, previews and trash**: breadcrumbs, rename and move; in-browser previews for images, video, audio, PDF and text; trash with restore and auto-empty after `TRASH_DAYS`.
- **Sign-in**: SSO set up in the app (Tinyauth, Google, Authentik, Pocket ID, any OIDC provider), header/forward-auth SSO, and local passwords.
- **Admin**: users and quotas, **rename users and set display names** (a renamed built-in admin stays renamed across restarts), dashboard, and activity log.
- **Storage**: file versions, deduplication, image thumbnails, optional ClamAV malware scanning.

### Release plumbing
- The binary now carries its version: `raccvault --version`, `GET /version`, and the startup log line.
- Docker builds take `--build-arg VERSION=...`; the image is labelled with it. `docker-compose.yml` and the Unraid template use the `raccvault:1.0.0` tag.

### Upgrading
Databases from the MVP and Phase 2 builds migrate automatically on first start. Back up `/data` before upgrading.
