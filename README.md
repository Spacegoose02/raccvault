<p align="center"><img src="docs/logo.png" alt="RaccVault logo" width="200"></p>

# RaccVault

Self-hosted file sharing for Docker / Unraid. Upload files, then hand out share links that can expire, need a password, or stop working after N downloads.

Single Go binary, SQLite database, files stored on disk. The Docker image runs as `99:100` (Unraid's `nobody:users`).

**[Set it up on Unraid](docs/unraid.md)** · **[Take the tour](docs/tour.md)** · [Releases](https://github.com/Spacegoose02/raccvault/releases)

<p align="center"><img src="docs/screenshots/files-photos.png" alt="The Files page with photo thumbnails and a share link" width="800"></p>

<table>
  <tr>
    <td><a href="docs/tour.md#share-links"><img src="docs/screenshots/share-dialog.png" alt="Making a share link"></a></td>
    <td><a href="docs/tour.md#share-links"><img src="docs/screenshots/share-page-folder.png" alt="A shared folder as the recipient sees it"></a></td>
    <td><a href="docs/tour.md#file-request-links"><img src="docs/screenshots/request-page.png" alt="A file request page"></a></td>
  </tr>
  <tr>
    <td align="center">Share links with expiry, password and download limits</td>
    <td align="center">What the recipient sees</td>
    <td align="center">Request links: anyone can upload to you</td>
  </tr>
  <tr>
    <td><a href="docs/tour.md#library"><img src="docs/screenshots/library.png" alt="Library of existing Unraid shares"></a></td>
    <td><a href="docs/tour.md#admin"><img src="docs/screenshots/admin-dashboard.png" alt="Admin dashboard"></a></td>
    <td><a href="docs/tour.md#admin"><img src="docs/screenshots/admin-backup-status.png" alt="Backups"></a></td>
  </tr>
  <tr>
    <td align="center">Library: share Unraid folders without copying</td>
    <td align="center">Admin dashboard</td>
    <td align="center">Backups with an integrity check</td>
  </tr>
</table>

## Features

- **Uploads** that are chunked and resumable: drag and drop, paste a copied photo or screenshot with Ctrl+V / ⌘V, multi-GB files, survives dropped connections and even page reloads (it picks up where it left off)
- **Folders** with breadcrumbs, rename and move, **search** across all folders, and sortable columns (name, size, date)
- **Library**: browse, preview, download and share folders that already live on the server, such as Unraid user shares, without copying them in. Mounted read-only; admins choose which folders appear and who can open them
- **Backups with an integrity check**: scheduled, incremental backups to a folder and/or offsite to S3-compatible storage (Backblaze B2, Wasabi, AWS, R2, MinIO) (only changed files are copied, the last N kept), a one-click downloadable backup, and a check that re-reads every stored file against its SHA-256. Admins are alerted if anything is damaged
- **Two-factor sign-in** with any authenticator app, plus single-use recovery codes. Admins can reset it for someone who lost their phone
- **WebDAV**: mount your files as a network drive in Windows Explorer, macOS Finder, Linux file managers, phone file apps or rclone (`/dav/`, sign in with an API token)
- **API tokens** for scripts and the sync app, full or read-only (never admin access), with expiry
- **My shares**: every share link you've made in one list, with status, downloads and one-click revoke
- **Email alerts** (optional, any SMTP server): uploads through your request links, downloads of your share links, storage nearly full, malware blocked. Each person picks their own; bursts arrive as one email
- **Installable phone app** (PWA): add RaccVault to your home screen; on Android, share photos and files into it from any app
- **Light and dark themes**: follows your device, or pick one under Account
- **Share with people on your server**: share a file or folder with another RaccVault user. It shows up under their Shared with me tab; folders can be view-only or "can upload" (uploads count against the owner's storage)
- **Paste text to get a link**: paste notes, a config or a log (or just press Ctrl+V on the Files page) and get a share link that shows the text with a copy button. Expiry, password and burn-after-reading work as for any link; bots that preview links can't use up a one-time view
- **Share links** for files *or whole folders*: expiry (1h / 1d / 7d / 30d / never), optional password, optional download limit (1 = burn after reading). Folder links list every file and offer a one-click **.zip** built on the fly
- **In-browser previews** for images, video, audio, PDF and text/code, in the app and on share pages
- **File request links**: send someone a link and they can upload into one of your folders without an account (optional file limit and expiry)
- **End-to-end encrypted request links** (optional): files are encrypted in the uploader's browser, file names included, and only your browser can decrypt them with your passphrase. The server, its backups and its admin only ever see scrambled data
- **Trash**: deletes go to the trash first; restore or delete forever. Auto-emptied after 30 days (configurable)
- **SSO set up inside the app**: add Tinyauth, Google, Authentik, Pocket ID or any OpenID Connect provider under Admin, Settings and get a "Sign in with ..." button. Header SSO (forward auth) is there too, plus local username/password
- **Users and quotas**: add, disable or delete users, make them admins, and give each one a storage quota (or a site-wide default)
- **Admin dashboard** with disk space, storage used, users, shares and recent uploads
- **Activity log** of sign-ins, uploads, downloads, shares, deletes and settings changes, with filters
- **File versions**: uploading a file with the same name in the same folder keeps the old one as a version you can download or restore. Share links keep working and serve the newest version
- **Deduplication**: identical files are stored once on disk
- **Thumbnails** for images, videos (a frame from a few seconds in) and PDFs (the first page). Video and PDF thumbnails use ffmpeg and pdftoppm, which the Docker image includes; the `slim` build target leaves them out
- **Malware scanning** with ClamAV (optional): infected files are blocked or deleted
- Optional auto-delete of a file after a set time, and a background cleanup worker
- Login, share-password and request-upload rate limiting
- SHA-256 for every file, shown on share pages and sent as `X-Checksum-SHA256`

## Run on Unraid

The full walkthrough, with screenshots, is in **[docs/unraid.md](docs/unraid.md)**. The short version:

Prebuilt image (amd64 and arm64): **`ghcr.io/spacegoose02/raccvault:latest`**, or pin a release such as `ghcr.io/spacegoose02/raccvault:1.1.2`. The Unraid template and `docker-compose.yml` use it, so the build steps below are only needed to run your own changes.

### Option A: Unraid Docker template

```sh
mkdir -p /mnt/user/appdata/raccvault-src /mnt/user/appdata/raccvault /mnt/user/backups/raccvault
chown -R 99:100 /mnt/user/appdata/raccvault /mnt/user/backups/raccvault
cd /mnt/user/appdata/raccvault-src
wget -qO- https://github.com/Spacegoose02/raccvault/archive/refs/tags/v1.1.2.tar.gz | tar xz --strip-components=1
docker build --build-arg VERSION=1.1.2 -t raccvault:1.1.2 .
cp unraid/raccvault.xml /boot/config/plugins/dockerMan/templates-user/my-raccvault.xml
```

Then Docker tab, Add Container, pick **raccvault** from the template list, set the admin password, Apply.

### Option B: docker compose (Compose Manager plugin or CLI)

```sh
git clone https://github.com/Spacegoose02/raccvault.git /mnt/user/appdata/raccvault-src
cd /mnt/user/appdata/raccvault-src
echo "ADMIN_PASSWORD=change-me" > .env
docker compose up -d --build
```

Open `http://<unraid-ip>:8080` and sign in as `admin`.

### Behind a reverse proxy

Set `PUBLIC_URL=https://files.example.com` so share links use your domain, and `SECURE_COOKIES=true` once it is served over HTTPS. Uploads are sent in 16 MB chunks, so the proxy's body size limit only needs to be above that (nginx / SWAG / NPM: `client_max_body_size 32m;` or `0`). Then enter the proxy's address, or its Docker network such as `172.18.0.0/16`, in **Admin, Settings** under **Reverse proxy IPs or ranges**. RaccVault then reads each visitor's address from `X-Forwarded-For`; without it, everyone shares the proxy's address and one sign-in limit. Upgrading from an older version migrates the database automatically on start; back up `/data` first if you like.

## Settings live in the app

Sign in as an admin and open **Admin, Settings**. Sign-in methods, SSO providers, quotas, trash and version limits, log retention and malware scanning are all set there and saved in the database. The environment variables below only seed those settings the very first time RaccVault starts; after that the app's own settings win.

Locked yourself out? Start the container once with `FORCE_PASSWORD_LOGIN=true` to bring back the username and password form, fix the setting, then remove it.

## SSO with Tinyauth (OpenID Connect)

1. In Tinyauth, create an OIDC client (see the [Tinyauth OIDC docs](https://tinyauth.app/docs/guides/oidc/)). Set its trusted redirect URI to the one shown in RaccVault's Settings, which is `https://files.example.com/auth/oidc/callback` (your `PUBLIC_URL` plus `/auth/oidc/callback`).
2. In RaccVault, go to **Admin, Settings, Sign-in** and click **Add provider**:
   - **Name on the sign-in button**: `Tinyauth`
   - **Issuer URL**: your Tinyauth address, for example `https://auth.example.com`
   - **Client ID** and **Client secret**: from step 1
   - **Extra scopes**: `groups` if you want admin rights from a group
   - **Admin groups**: for example `admins` (optional)
   - **Create an account for anyone who signs in with it**: on to let any Tinyauth user in, off to only allow people who already have a RaccVault account
   - **Match existing accounts by username or email**: on to link people to the RaccVault account with the same username or email the first time they sign in. Leave it off for providers where people choose their own username or email (Google, public Keycloak realms), or anyone could claim to be `admin`. When off, only a verified email address is matched
   - **Show on the sign-in page**
3. Save. The sign-in page now has a **Sign in with Tinyauth** button. Once it works you can turn off password sign-in in the same screen.

The same works for Google, Authentik, Authelia, Keycloak, Pocket ID and other OIDC providers. Client secrets are never sent back to the browser; leave the field empty when editing to keep the stored one.

### Header SSO (forward auth)

If you'd rather keep Tinyauth as forward auth in front of the whole app, turn on **Header SSO** in Settings. RaccVault then trusts the `Remote-User` header, but only from the trusted proxy IPs or CIDRs you enter (keep that to your proxy, nothing wider). Let share links, request links and static assets through without login, or outside people can't open them:

```
tinyauth.apps.raccvault.path.allow: ^/(s|r|static)/
```

## Malware scanning (ClamAV)

Run a ClamAV container next to RaccVault, for example:

```yaml
  clamav:
    image: clamav/clamav:stable
    container_name: clamav
    restart: unless-stopped
```

Then in **Admin, Settings, Malware scanning** turn it on, set the address to `clamav:3310` (or `<unraid ip>:3310`), and click **Test** to send the harmless EICAR test file. New uploads are scanned in the background; infected files are blocked from download or deleted, depending on the setting.

## Network drive (WebDAV)

Your files are available over WebDAV at `https://files.example.com/dav/`. Sign in with your username and an **API token** (Account page); a read-only token gives a read-only drive. Your account password also works if you don't use two-factor sign-in.

- **Windows**: This PC, Map network drive, "Connect to a website that you can use to store your documents and pictures", then the address. Windows needs https for this.
- **macOS**: Finder, Go, Connect to Server, then the address.
- **Linux**: `davs://files.example.com/dav/` in Files or Dolphin, or `rclone config` (type `webdav`, vendor `other`).

Deletes go to your RaccVault trash, overwrites keep the old file as a version, and uploads count against your quota. `.DS_Store`, `._*`, `Thumbs.db` and `desktop.ini` files are refused, so they don't clutter your folders. Behind a reverse proxy, make sure it passes the WebDAV methods (PROPFIND, MKCOL, MOVE, COPY, LOCK) and doesn't limit upload size.

## Encrypted request links

On your Account page, **Set up encryption** with a passphrase. Your browser makes a key pair, locks the private half with the passphrase, and stores only that locked copy and the public key on the server. Then tick **Encrypt in the uploader's browser** when you make a request link.

People who use the link see a note that their files are end-to-end encrypted. Their browser encrypts each file (and its name) for your key before sending it (ECDH P-256, HKDF-SHA256, AES-256-GCM in 1 MiB chunks, with every chunk authenticated). The files show up with a 🔒 and a **Decrypt** button; the first time, you type your passphrase, after which real names appear and files download already decrypted. The passphrase stays in that browser tab only.

Things to know:

- **Nobody can recover a lost passphrase.** Not you, not an admin. Keep it in a password manager.
- Decrypting happens in the browser, so very large files (several GB) need a lot of memory.
- The page must be served over https (or localhost) for browsers to allow the encryption.
- ClamAV can't scan encrypted files, and they have no previews or thumbnails.
- Encrypted uploads can't resume after the uploader reloads the page (the key only lives in that page); dropped connections still resume.

## Backups

Under **Admin, Backup**:

- **Back up now / on a schedule** into a folder you map into the container, such as `/backups`. Put it on a different disk from appdata (another array share, an Unassigned Device, or a NAS mount). Each backup is a consistent copy of the database plus any stored files not already in the backup folder, so after the first one they are quick. RaccVault keeps the newest N and removes files no kept backup needs.
- **Offsite copy to S3-compatible storage** (Backblaze B2, Wasabi, AWS S3, Cloudflare R2, MinIO…): tick it under Schedule and fill in endpoint, bucket and keys. It runs with each backup, uploads only new files, checks each file against its SHA-256 before sending, and keeps its own number of snapshots. Use a key limited to that bucket; turn on the bucket's versioning or object lock for ransomware protection.
- **Download backup** gives you the same thing as a single `.tar` file.
- **Integrity check** re-reads every stored file and compares it with its SHA-256, and runs SQLite's own check on the database. It can run on a schedule (weekly by default). Admins get an email alert (Security alerts) if something is missing or damaged, naming the affected files.

Every backup is checked too: files are hashed as they're copied, so a backup never holds a silently damaged copy.

### Restoring

Stop RaccVault, then run the restore from the same image with the same volumes:

```sh
# check a backup without changing anything
docker run --rm -v /mnt/user/backups/raccvault:/backups:ro raccvault:1.1.2 verify-backup -from /backups
# restore the newest backup into /data (the current database is kept as raccvault.db.before-restore)
docker run --rm -v /mnt/user/appdata/raccvault:/data -v /mnt/user/backups/raccvault:/backups:ro \
  raccvault:1.1.2 restore -from /backups -force
# or restore a downloaded .tar, or pick an older snapshot with -snapshot <name>
# or restore straight from S3 (S3_REGION, S3_PREFIX and S3_PATH_STYLE=1 if you use them)
docker run --rm -v /mnt/user/appdata/raccvault:/data -e S3_ENDPOINT=https://s3.us-west-004.backblazeb2.com \
  -e S3_BUCKET=my-backups -e S3_ACCESS_KEY=... -e S3_SECRET_KEY=... raccvault:1.1.2 restore -s3 -force
```

Restoring verifies every file before it writes anything, and stops if the backup itself is damaged.

## Sync app (Windows, Linux, macOS)

The sync app keeps a folder on your computer and a folder in RaccVault in step, both ways. There's nothing to install: it's one program.

### Windows

1. Open `RaccVault-Sync.exe` and sign in with your RaccVault address, username and password (and two-factor code, if you use one). If you use single sign-on, paste an API token with full access as the password.
2. Choose what to sync: your RaccVault files onto this PC, or a folder on this PC into RaccVault.

It then syncs every minute from the tray icon, which shows how it's going. Right-click it to sync now, pause or quit; click it to add folders or see recent activity. It starts with Windows unless you untick that. Each PC gets its own API token, listed under Account, so you can cut off a lost laptop by deleting it.

Windows may warn about an unknown publisher the first time, because the app isn't signed: choose **More info**, then **Run anyway**.

### Terminal (Linux, macOS, Windows)

1. In RaccVault, open Account (click your name) and create an API token.
2. Link a folder:
   ```sh
   raccvault-sync setup -server https://files.example.com -token rv_... -remote "Laptop/Documents" -dir ~/Vault
   ```
3. Sync now with `raccvault-sync once -dir ~/Vault`, or leave `raccvault-sync watch -dir ~/Vault -every 1m` running.

### Both

How it behaves:
- Edits on either side travel to the other. Edits on the server become new versions, so older copies stay restorable.
- Deleting a file on one side deletes it on the other; on the server it goes to the trash first.
- If the same file changed on both sides, both are kept: yours is renamed `name (conflict PC-NAME 2026-12-10 1430).ext`.
- Moved or copied files aren't uploaded again when the server already has the content.
- `.syncignore` in the folder lists what to skip (Thumbs.db, .DS_Store, Office lock files, node_modules and .git by default).
- If more than half the synced files suddenly vanish (say a USB drive isn't plugged in), it refuses to delete them on the server unless you confirm it in the app or pass `-allow-mass-delete`.

To start the terminal version automatically on Linux, use a systemd user service:

```ini
# ~/.config/systemd/user/raccvault-sync.service
[Unit]
Description=RaccVault sync
[Service]
ExecStart=%h/bin/raccvault-sync watch -dir %h/Vault -quiet
Restart=on-failure
[Install]
WantedBy=default.target
```

Build the terminal version with `go build ./cmd/raccvault-sync`, and the Windows app with `GOOS=windows go build -ldflags "-H windowsgui" -o RaccVault-Sync.exe ./cmd/raccvault-sync-app`.

## API for scripts

Create an API token under Account (click your name) and send it as a bearer token; no cookie or extra header needed:

```sh
curl -H "Authorization: Bearer rv_..." -F file=@movie.mkv "https://files.example.com/api/files?folder=<id>"
# turn text into a link (returns {"path": "/s/…"})
curl -H "Authorization: Bearer rv_..." -H 'Content-Type: application/json' \
  -d "$(jq -Rs '{text: ., expires_in_hours: 24}' < error.log)" https://files.example.com/api/pastes
```

Tokens can be read-only and can expire. Or sign in with a session cookie:

```sh
# sign in once
curl -c cookies.txt -H 'X-Requested-With: raccvault' -d '{"username":"admin","password":"..."}' https://files.example.com/api/login
# simple upload (multipart)
curl -b cookies.txt -H 'X-Requested-With: raccvault' -F file=@movie.mkv "https://files.example.com/api/files?folder=<id>"
```

Search with `GET /api/search?q=invoice` and sort listings with `&sort=name|size|added&order=asc|desc` (also on `/api/browse`). `GET /api/shares` lists your share links.

The web UI uses the resumable protocol: `POST /api/uploads` with `{"name","size","folder_id"}`, then `PATCH /api/uploads/{id}` with an `Upload-Offset` header and the next bytes, and `HEAD` to ask the server where to resume.

## Configuration

These seed the in-app settings on first start only, except where noted.

| Variable | Default | Notes |
|---|---|---|
| `ADMIN_USER` | `admin` | Created on first start. You can rename it later in Admin, Users; a later `ADMIN_PASSWORD` then resets the renamed admin instead of making a new one |
| `ADMIN_PASSWORD` | random, printed in the log | Setting it to a new value on a later start resets the password. A value that was already applied is ignored, so a password changed in the app survives restarts |
| `DATA_DIR` | `/data` | SQLite database plus `blobs/`, `thumbs/` and `tmp/` |
| `LISTEN_ADDR` | `:8080` | |
| `PUBLIC_URL` | empty (uses the browser's address) | Base URL for share links |
| `MAX_UPLOAD_MB` | `0` (unlimited) | |
| `SECURE_COOKIES` | `false` | Set `true` behind HTTPS |
| `CLEANUP_INTERVAL` | `10m` | Go duration |
| `SESSION_TTL` | `720h` | Login lifetime |
| `UPLOAD_CHUNK_MB` | `16` | Chunk size for resumable uploads. Keep it below your proxy's body limit (Cloudflare: 100 MB) |
| `TRASH_DAYS` | `30` | Days before trashed items are deleted for good. `0` keeps them until you empty the trash |
| `AUTH_PROXY_HEADER` | empty (off) | `Remote-User` for Tinyauth / Authelia |
| `TRUSTED_PROXIES` | empty | Your reverse proxy, as comma-separated IPs or CIDRs, so limits and the activity log see each visitor's own address. Required with `AUTH_PROXY_HEADER` |
| `AUTH_PROXY_ADMINS` | empty | Comma-separated SSO usernames that are admins |
| `AUTH_PROXY_ADMIN_GROUPS` | empty | Comma-separated groups (from `Remote-Groups`) that are admins |
| `AUTH_LOGOUT_URL` | empty | Where "Log out" sends SSO users |
| `DISABLE_PASSWORD_LOGIN` | `false` | Turn off the local username/password form |
| `FORCE_PASSWORD_LOGIN` | `false` | Every start: rescue switch that turns the password form back on |
| `LIBRARY_ROOT` | `/library` | Where existing folders (e.g. `/mnt/user`, read-only) are mounted; libraries must be inside it |

## Development

```sh
DATA_DIR=./data ADMIN_PASSWORD=dev go run .
```

### Tests

```sh
go test ./...          # about 15 s
go test -race ./...    # slower, catches data races
```

Each test starts its own server on a throwaway data folder and drives the real HTTP API, so tests cover uploads (chunked, resumed, multipart), deduplication, versions, folders and trash, share links (passwords, limits, expiry, folder zips), request links, admin and settings, forward-auth SSO, cleanup, email alerts (against a fake SMTP server), search, sorting, My shares, and upgrading an MVP database. CI runs them on every push (`.github/workflows/test.yml`; Gitea and Forgejo Actions read that folder too).

## Roadmap

See [PLAN.md](PLAN.md).
