# Changelog

## Unreleased

### New
- **RaccVault Sync for Windows**: open it, sign in and pick what to sync. No terminal and no hand-made API token. It runs from a tray icon with sync now and pause, handles several folders or your whole RaccVault, and can start with Windows. Works with v1.1.2 servers. The terminal version (`raccvault-sync`) stays.

### Fixed
- `raccvault-sync setup` on a folder that was already synced with a different server folder deleted the local files the new one didn't have. It now merges the two.

## v1.1.2 (2026-12-23)

Fixes from a full review of the code. No database migration. Update the sync app along with the server.

### Before you upgrade
- **Behind a reverse proxy**: enter its address under Admin, Settings, **Reverse proxy IPs or ranges**. Until then all visitors share one sign-in limit, as before. Settings shows a hint with the address to add.
- **Single sign-on**: a first sign-in is now linked to an existing account only by an email address the provider has verified. If your provider doesn't verify addresses and you control who has which username there (Tinyauth, for example), turn on **Match existing accounts** for it. Accounts that are already linked keep working.
- **Read-only API tokens** of admins no longer open the admin API or other people's files, and see only the libraries a regular user would. Scripts that download backups need a full token.

### Fixed: lost files
- An upload of several files at once that failed part-way could permanently delete an existing file it had already updated, versions included. Files are now stored only once all of them have arrived.
- The sync app took a file it couldn't read (open in another program, no permission) for a deleted one and trashed it on the server. It now skips it, says so, and tries again next time.
- A WebDAV copy that broke off was saved as the current version. It's now discarded.
- Backups could miss files uploaded while they ran, and still pass the restore check. Each backup now holds exactly what its copy of the database needs.

### Fixed: security
- Read-only API tokens of admins could download the full backup, password hashes included.
- Someone could take over an account through single sign-on by picking the same username, or an unverified email address, at the provider.
- Download limits on share links could be bypassed by asking for part of a file. Link checkers no longer use up one-time links, and an interrupted download can be resumed for 24 hours in the browser that started it.
- Changing a password now signs that user out everywhere else. API tokens keep working until revoked.
- `ADMIN_PASSWORD` is applied once per value, so a restart no longer undoes a password changed in the app. To reset a forgotten password, set it to something other than its last value.

### Fixed: everything else
- Request links refused the 11th file within a minute.
- Sign-in and upload limits and the activity log can now go by each visitor's own address behind a reverse proxy.
- Emails about failed backups said "Malware found". A failing scheduled backup is also retried hourly instead of every ten minutes.
- Renaming, moving or restoring could leave two items with the same name in a folder.
- Folders deleted on a synced computer came back empty. Deleted folders are now removed on the other side too, if they're empty there.
- WebDAV and API uploads that don't announce their size ignored storage quotas.
- Two unnamed pastes within the same minute ended up as versions of one file, so the first link showed the second text.

### New
- Everyone can change their own password under Account.

## v1.1.1 (2026-12-10)

Documentation release. No code changes from v1.1.0, so there's no database migration and nothing to do beyond pulling the new tag.

### Docs
- **Unraid setup guide** ([docs/unraid.md](docs/unraid.md)): from an empty server to a working RaccVault, then users, libraries, backups and HTTPS behind a reverse proxy.
- **Feature tour** ([docs/tour.md](docs/tour.md)) with 29 screenshots, and a screenshot gallery at the top of the README.
- README install steps now download from GitHub, and the Unraid template is the first option.

### Changed
- The Unraid template's icon and project links point at GitHub (github.com/Spacegoose02/raccvault) instead of git.sgiu.net.
- `docker-compose.yml`, the Unraid template and the docs use the `raccvault:1.1.1` tag.

## v1.1.0 (2026-12-10)

### New
- **Library (Unraid shares)**: admins pick folders that already exist on the server (mounted read-only at `/library`, e.g. `/mnt/user`) and choose who sees each one. People browse, preview, download, zip and share them from a new Library tab without copying anything into RaccVault.
- **Sync app** (`raccvault-sync`, Windows / Linux / macOS): keeps a local folder and a RaccVault folder in step both ways. Conflicts keep both copies, `.syncignore` skips files, moves and copies are linked on the server instead of re-uploaded, and a guard stops it if most of a folder vanishes at once.
- **Backups**: under Admin, Backup. Scheduled incremental backups to a folder such as `/backups` (keeps the newest N), a one-click Download backup (.tar), and an integrity check that re-reads every stored file against its SHA-256 and checks the database. Admins get an alert if anything is damaged. `raccvault verify-backup` and `raccvault restore` bring a backup back.
- **Two-factor sign-in** with any authenticator app, plus 10 single-use recovery codes. Admins can reset it for someone who lost their phone.
- **API tokens** (Account page): full or read-only, optional expiry. Send as `Authorization: Bearer rv_…`; no browser session needed.
- **Share with people**: the Share dialog now has a People section. Pick another user on the server; they see the item under a new **Shared with me** tab, can browse, preview, download and zip it, and for folders marked "can upload", add files (stored as the owner's). Owners see "shared with …" on the item and can remove people at any time; recipients can remove things they no longer want to see.
- **Offsite backups to S3-compatible storage** (Backblaze B2, Wasabi, AWS, Cloudflare R2, MinIO) under Admin, Backup: incremental, SHA-256-checked before upload, multipart for big files, its own keep-N pruning. `raccvault restore -s3` restores straight from the bucket.
- **WebDAV** at `/dav/`: mount RaccVault as a network drive in Explorer, Finder, Linux file managers or rclone. Sign in with your username and an API token (read-only tokens give a read-only drive). Connection details are on the Account page.
- **Video and PDF thumbnails** in the file list (ffmpeg and pdftoppm, now in the Docker image). Existing videos and PDFs get thumbnails in the background after the upgrade. The image is now based on Alpine (it was distroless) so these tools and a shell for `raccvault restore` are available; `docker build --target slim` builds the old minimal image without them.
- **Light theme**: RaccVault follows your device's light or dark setting, or pick one under Account. Share and request pages follow it too.
- **Installable app**: add RaccVault to your phone's home screen (Install button under Account on Android and desktop Chrome/Edge; Add to Home Screen on iPhone). On Android the installed app appears in the share sheet, so you can send photos and files to RaccVault from any app and pick the folder.
- **End-to-end encrypted request links**: set up a key under Account (protected by a passphrase only you know), then tick "Encrypt in the uploader's browser" on a request link. Uploaders' browsers encrypt files and names before sending; you decrypt in your browser. The server only stores ciphertext and refuses plain uploads to such links.
- **Paste text to get a link**: a Paste text button (or Ctrl+V with text on the Files page) saves the text into a Pastes folder and copies a share link. The share page shows the text with a Copy button. Burn-after-reading links need a click on "Show text", so chat apps that preview links don't use them up. Also available as `POST /api/pastes` for scripts.
- **Search**: a search box on the Files page finds files and folders by name across all your folders, and shows where each one lives.
- **Sorting**: click Name, Size or Added to sort; the choice is remembered. Works on search results too.
- **My shares**: a new tab listing every share link you've made, with status (working, expired, limit reached, in trash), downloads and expiry. Revoke from there, or clear out dead links in one go.
- **Email alerts**: admins add an SMTP server under Admin, Settings, Email (with a "Send test email" button). Everyone picks their alerts under Account (click your name): uploads through request links, downloads of share links, storage at 90% / 100%, and malware blocked. Bursts are bundled into one email.
- **Account page**: set your own email address and display name, alerts, two-factor sign-in and API tokens.

### Fixed
- Admins could create a user whose name differed from an existing one only by case ("Bob" next to "bob"). Sign-in ignores case, so the two clashed. That's now refused.

### Under the hood
- A test suite (`go test ./...`, 113 tests that drive the real HTTP API, the sync engine, WebDAV and S3, plus a Node test for the browser encryption) and a CI workflow.
- Database schema v9 (alert preferences, API tokens, library shares, two-factor, encryption keys, sharing with people). Upgrades run automatically on first start; take a backup first.

### Upgrading from v1.0.0
- Back up `/data` first. The database moves to schema v9 on first start and older builds can't open it afterwards.
- The default Docker image is now Alpine-based (adds ffmpeg, pdftoppm and a shell). Use `docker build --target slim` for the old minimal image without video/PDF thumbnails.
- `docker-compose.yml` and the Unraid template now use the `raccvault:1.1.0` tag. Both now mount `/mnt/user` read-only at `/library` for the Library; change or drop that line if you don't want it.
- The Docker image also ships `raccvault-sync`; standalone builds for Windows, Linux and macOS are attached to the release.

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
