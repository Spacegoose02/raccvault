<p align="center"><img src="docs/logo.png" alt="RaccVault logo" width="200"></p>

# RaccVault

Self-hosted file sharing for Docker / Unraid. Upload files, then hand out share links that can expire, need a password, or stop working after N downloads.

Single Go binary, SQLite database, files stored on disk. The Docker image is about 25 MB and runs as `99:100` (Unraid's `nobody:users`).

## MVP features

- Upload (drag and drop, multiple files, streamed to disk, no size limit unless you set one)
- Download with resume support (HTTP range requests)
- Share links with expiry (1h / 1d / 7d / 30d / never), optional password, optional download limit (1 = burn after reading)
- Optional auto-delete of a file after a set time
- Background cleanup worker: expired files, old sessions, abandoned temp uploads
- Username/password sign-in (admin account seeded from env), login and share-password rate limiting
- SHA-256 computed on upload, shown on the share page and sent as `X-Checksum-SHA256`

## Run on Unraid

### Option A: docker compose (Compose Manager plugin or CLI)

```sh
git clone <your forgejo url>/raccvault.git /mnt/user/appdata/raccvault-src
cd /mnt/user/appdata/raccvault-src
echo "ADMIN_PASSWORD=change-me" > .env
docker compose up -d --build
```

Open `http://<unraid-ip>:8080` and sign in as `admin`.

### Option B: Unraid Docker template

1. Build the image on the server: `docker build -t raccvault:latest /mnt/user/appdata/raccvault-src`
2. Copy `unraid/raccvault.xml` to `/boot/config/plugins/dockerMan/templates-user/my-raccvault.xml`
3. Docker tab, Add Container, pick **raccvault** from the template list, set the admin password, Apply.

### Behind a reverse proxy

Set `PUBLIC_URL=https://files.example.com` so share links use your domain, and `SECURE_COOKIES=true` once it is served over HTTPS. Raise the proxy's body size limit (for example `client_max_body_size 0;` in nginx / SWAG / NPM) or large uploads will fail.

## Configuration

| Variable | Default | Notes |
|---|---|---|
| `ADMIN_USER` | `admin` | Created on first start |
| `ADMIN_PASSWORD` | random, printed in the log | Setting it on a later start resets the password |
| `DATA_DIR` | `/data` | SQLite database plus `files/` and `tmp/` |
| `LISTEN_ADDR` | `:8080` | |
| `PUBLIC_URL` | empty (uses the browser's address) | Base URL for share links |
| `MAX_UPLOAD_MB` | `0` (unlimited) | |
| `SECURE_COOKIES` | `false` | Set `true` behind HTTPS |
| `CLEANUP_INTERVAL` | `10m` | Go duration |
| `SESSION_TTL` | `720h` | Login lifetime |

## Development

```sh
DATA_DIR=./data ADMIN_PASSWORD=dev go run .
```

## Roadmap

See [PLAN.md](PLAN.md).
