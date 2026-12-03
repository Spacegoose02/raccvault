<p align="center"><img src="docs/logo.png" alt="RaccVault logo" width="200"></p>

# RaccVault

Self-hosted file sharing for Docker / Unraid. Upload files, then hand out share links that can expire, need a password, or stop working after N downloads.

Single Go binary, SQLite database, files stored on disk. The Docker image is about 25 MB and runs as `99:100` (Unraid's `nobody:users`).

## Features

- **Uploads** that are chunked and resumable: drag and drop, multi-GB files, survives dropped connections and even page reloads (it picks up where it left off)
- **Folders** with breadcrumbs, rename and move
- **Share links** for files *or whole folders*: expiry (1h / 1d / 7d / 30d / never), optional password, optional download limit (1 = burn after reading). Folder links list every file and offer a one-click **.zip** built on the fly
- **In-browser previews** for images, video, audio, PDF and text/code, in the app and on share pages
- **File request links**: send someone a link and they can upload into one of your folders without an account (optional file limit and expiry)
- **Trash**: deletes go to the trash first; restore or delete forever. Auto-emptied after 30 days (configurable)
- **SSO** via Tinyauth (or any forward-auth proxy: Authelia, Authentik, oauth2-proxy), plus local username/password
- Optional auto-delete of a file after a set time, and a background cleanup worker
- Login, share-password and request-upload rate limiting
- SHA-256 for every file, shown on share pages and sent as `X-Checksum-SHA256`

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

Set `PUBLIC_URL=https://files.example.com` so share links use your domain, and `SECURE_COOKIES=true` once it is served over HTTPS. Uploads are sent in 16 MB chunks, so the proxy's body size limit only needs to be above that (nginx / SWAG / NPM: `client_max_body_size 32m;` or `0`). Upgrading from an older version migrates the database automatically on start; back up `/data` first if you like.

## SSO with Tinyauth

RaccVault trusts the `Remote-User` header that Tinyauth adds after a successful login. Users are created automatically on first visit.

1. Put RaccVault behind your reverse proxy with the Tinyauth forward-auth middleware, and make the proxy pass `Remote-User`, `Remote-Email`, `Remote-Name` and `Remote-Groups` through (see the [Tinyauth headers docs](https://tinyauth.app/docs/reference/headers/)).
2. Let share links, request links and static assets through **without** login, or outside people can't open them. With Tinyauth labels:
   ```
   tinyauth.apps.raccvault.path.allow: ^/(s|r|static)/
   ```
3. Set these on the RaccVault container:
   ```
   AUTH_PROXY_HEADER=Remote-User
   TRUSTED_PROXIES=172.18.0.0/16        # your proxy's IP or Docker network, nothing wider
   AUTH_PROXY_ADMIN_GROUPS=admins       # optional
   AUTH_LOGOUT_URL=https://auth.example.com/logout   # optional
   ```

`TRUSTED_PROXIES` matters: RaccVault only believes the header when the request comes from those addresses, so anyone who can reach port 8080 directly can't pretend to be someone else. Don't publish the container port to your LAN when using SSO, or keep `TRUSTED_PROXIES` to the proxy's exact IP. `DISABLE_PASSWORD_LOGIN=true` turns off the local login form entirely.

## API for scripts

```sh
# sign in once
curl -c cookies.txt -H 'X-Requested-With: raccvault' -d '{"username":"admin","password":"..."}' https://files.example.com/api/login
# simple upload (multipart)
curl -b cookies.txt -H 'X-Requested-With: raccvault' -F file=@movie.mkv "https://files.example.com/api/files?folder=<id>"
```

The web UI uses the resumable protocol: `POST /api/uploads` with `{"name","size","folder_id"}`, then `PATCH /api/uploads/{id}` with an `Upload-Offset` header and the next bytes, and `HEAD` to ask the server where to resume.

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
| `UPLOAD_CHUNK_MB` | `16` | Chunk size for resumable uploads. Keep it below your proxy's body limit (Cloudflare: 100 MB) |
| `TRASH_DAYS` | `30` | Days before trashed items are deleted for good. `0` keeps them until you empty the trash |
| `AUTH_PROXY_HEADER` | empty (off) | `Remote-User` for Tinyauth / Authelia |
| `TRUSTED_PROXIES` | empty | Required with `AUTH_PROXY_HEADER`. Comma-separated IPs or CIDRs |
| `AUTH_PROXY_ADMINS` | empty | Comma-separated SSO usernames that are admins |
| `AUTH_PROXY_ADMIN_GROUPS` | empty | Comma-separated groups (from `Remote-Groups`) that are admins |
| `AUTH_LOGOUT_URL` | empty | Where "Log out" sends SSO users |
| `DISABLE_PASSWORD_LOGIN` | `false` | Turn off the local username/password form |

## Development

```sh
DATA_DIR=./data ADMIN_PASSWORD=dev go run .
```

## Roadmap

See [PLAN.md](PLAN.md).
