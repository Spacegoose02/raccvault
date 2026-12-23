# Setting up RaccVault on Unraid

This guide takes you from nothing to a working RaccVault on an Unraid server, then through the first things worth setting up: users, libraries, backups and (optionally) a domain with HTTPS. It is written for RaccVault 1.1.2 and Unraid 6.12 or 7.

RaccVault isn't on Community Applications or Docker Hub, so the image is built on your server from the source code. That takes a couple of minutes the first time and needs nothing installed besides Docker, which Unraid already has.

- [1. Get the source onto the server](#1-get-the-source-onto-the-server)
- [2. Make the folders](#2-make-the-folders)
- [3. Build the image](#3-build-the-image)
- [4. Start the container](#4-start-the-container) (template or Compose)
- [5. First sign-in](#5-first-sign-in)
- [6. Things to set up next](#6-things-to-set-up-next)
- [7. A domain and HTTPS](#7-a-domain-and-https)
- [Updating](#updating) · [Troubleshooting](#troubleshooting)

## 1. Get the source onto the server

Open a terminal on Unraid (the **>_** icon at the top right of the web UI, or SSH) and download the release:

```sh
mkdir -p /mnt/user/appdata/raccvault-src
cd /mnt/user/appdata/raccvault-src
wget -qO- https://github.com/Spacegoose02/raccvault/archive/refs/tags/v1.1.2.tar.gz | tar xz --strip-components=1
```

If you prefer git: `git clone --branch v1.1.2 https://github.com/Spacegoose02/raccvault.git /mnt/user/appdata/raccvault-src`.

## 2. Make the folders

RaccVault runs as Unraid's usual `nobody:users` (99:100), so its folders must belong to that user. If Docker creates them for you they end up owned by root and RaccVault can't write to them.

```sh
mkdir -p /mnt/user/appdata/raccvault /mnt/user/backups/raccvault
chown -R 99:100 /mnt/user/appdata/raccvault /mnt/user/backups/raccvault
```

| Folder on Unraid | Inside the container | What it holds |
|---|---|---|
| `/mnt/user/appdata/raccvault` | `/data` | The database and every uploaded file. Put it on a share that lives on your cache pool or array, whichever you use for appdata. |
| `/mnt/user/backups/raccvault` | `/backups` | Scheduled backups. Ideally on a different disk from appdata (another array disk, an Unassigned Device or a NAS mount). Optional. |
| `/mnt/user` | `/library` (read-only) | Your existing shares, so you can offer folders like Movies or Photos without copying them in. Optional. |

## 3. Build the image

**You can skip this step.** A prebuilt image for amd64 and arm64 is published at `ghcr.io/spacegoose02/raccvault` (tags: `latest`, and each release such as `1.1.2`), and both the Unraid template and `docker-compose.yml` already point at it. Build it yourself only if you want to run your own changes.

```sh
cd /mnt/user/appdata/raccvault-src
docker build --build-arg VERSION=1.1.2 -t raccvault:1.1.2 .
```

This builds the full image, which includes ffmpeg and pdftoppm for video and PDF thumbnails. Add `--target slim` for a smaller image without video and PDF thumbnails.

## 4. Start the container

Pick one of the two ways below. The template is the most "Unraid" way and shows up in the Docker tab like any other app.

### Option A: Unraid Docker template

1. Copy the template into Unraid's user templates:
   ```sh
   cp /mnt/user/appdata/raccvault-src/unraid/raccvault.xml /boot/config/plugins/dockerMan/templates-user/my-raccvault.xml
   ```
2. In the Unraid web UI, go to **Docker**, click **Add Container**, and pick **raccvault** from the **Template** list.
3. Fill in **Admin password**. Check the three paths (Data, Library, Backups) match the folders from step 2. If you'll use a domain, fill in **Public URL** now too (you can also do it later in the app).
4. Click **Apply**. Unraid starts the container; the **WebUI** entry in its menu opens RaccVault.

### Option B: Docker Compose

With the **Docker Compose Manager** plugin (Community Applications) or from the terminal:

```sh
cd /mnt/user/appdata/raccvault-src
echo "ADMIN_PASSWORD=pick-a-strong-one" > .env
docker compose up -d
```

`docker-compose.yml` already maps `/data`, `/library` and `/backups` to the folders above. Running `docker compose up -d --build` builds the image too, so you can skip step 3 with this option.

## 5. First sign-in

Open `http://<your-unraid-ip>:8080` and sign in as `admin` with the password you set.

![Sign-in page](screenshots/login.png)

You land on **Files**, ready for uploads. Drag files onto the page or click **Upload**.

![The Files page](screenshots/files.png)

## 6. Things to set up next

Everything below lives in the app under **Admin**. Settings are stored in the database, so they survive container updates; the environment variables in the template only seed them the first time RaccVault starts.

### Add people

**Admin, Users, Add user.** Give each person a storage quota, or set a default for everyone under **Admin, Settings, General**. Anyone can be made an admin.

![Admin, Users](screenshots/admin-users.png)

### Offer your existing shares (Library)

If you mapped `/mnt/user` to `/library`, go to **Admin, Settings, Library (Unraid shares)** and click **Add library**. Pick a folder such as `/library/Movies`, choose who can see it, and whether people may make public share links into it. The library is read-only: RaccVault never changes, moves or deletes anything in it.

![Library settings](screenshots/admin-settings-library.png)

People then get a **Library** tab where they can browse, preview, download and share those folders.

![Browsing a library](screenshots/library.png)

### Turn on backups

Go to **Admin, Backup**. Set the backup folder to `/backups`, pick how often (every 24 hours by default) and how many to keep, and click **Save schedule**. Click **Back up now** for the first one. After that, each backup only copies files that changed.

![Backup schedule](screenshots/admin-backup-schedule.png)

You can also tick **Also back up to S3-compatible storage** for an offsite copy on Backblaze B2, Wasabi, AWS, Cloudflare R2 or MinIO. The weekly **integrity check** re-reads every stored file against its SHA-256 and emails admins if anything is damaged.

![Backup status](screenshots/admin-backup-status.png)

How to restore is in the [README](../README.md#restoring).

### Sign in with Tinyauth, Authentik, Pocket ID or Google (optional)

**Admin, Settings, Sign-in, Add provider.** The redirect URI to give your identity provider is shown right there. The [README](../README.md#sso-with-tinyauth-openid-connect) walks through Tinyauth step by step.

![Sign-in settings](screenshots/admin-settings-signin.png)

### Email alerts and malware scanning (optional)

Under **Admin, Settings**: fill in an SMTP server to get alerts for uploads, downloads, low storage and blocked malware, and point **Malware scanning** at a ClamAV container (for example the `clamav/clamav:stable` image, address `clamav:3310` or `<unraid-ip>:3310`).

## 7. A domain and HTTPS

To send share links to people outside your network, put RaccVault behind the reverse proxy you already use (Nginx Proxy Manager, SWAG, Caddy, Traefik or a Cloudflare Tunnel) and point it at `http://<unraid-ip>:8080`.

Then, in RaccVault:

1. **Admin, Settings, General, Public URL**: `https://files.example.com`. Share links, request links and emails use it.
2. In the Docker template, set **Secure cookies** to `true` (under *Show more settings*) and apply.

Proxy notes:

- Enter the proxy's address under **Admin, Settings, Reverse proxy IPs or ranges**. Otherwise everyone who comes through it shares one sign-in limit. If it's missing, that page shows the address to add.
- Uploads are sent in 16 MB pieces, so the proxy's upload limit only needs to be above that. In Nginx Proxy Manager, add `client_max_body_size 0;` under the proxy host's **Advanced** tab. Behind Cloudflare (100 MB limit) the default is fine.
- For WebDAV (mounting RaccVault as a network drive), the proxy must pass the `PROPFIND`, `MKCOL`, `MOVE`, `COPY` and `LOCK` methods. Nginx-based proxies do by default.
- If your proxy signs people in before they reach RaccVault (forward auth), let `/s/`, `/r/` and `/static/` through without a login, or the people you send links to can't open them.

## Updating

Download the new release over the old source, rebuild with the new version number, and point the container at it:

```sh
cd /mnt/user/appdata/raccvault-src
wget -qO- https://github.com/Spacegoose02/raccvault/archive/refs/tags/vX.Y.Z.tar.gz | tar xz --strip-components=1
docker build --build-arg VERSION=X.Y.Z -t raccvault:X.Y.Z .
```

- **Template**: Docker tab, RaccVault, **Edit**, change **Repository** to `raccvault:X.Y.Z`, **Apply**.
- **Compose**: change `VERSION` and `image` in `docker-compose.yml` to the new version and run `docker compose up -d --build`.

With the prebuilt image (`ghcr.io/spacegoose02/raccvault:latest`) there is nothing to download or build: in the Docker tab click **Check for Updates**, then **Apply update** on RaccVault. With compose, run `docker compose pull && docker compose up -d`.

RaccVault upgrades its database on start. Back up first (**Admin, Backup, Back up now**) if you like. Your settings, files and links stay as they were. You can remove old images afterwards with `docker image prune`.

## Troubleshooting

**The container stops right after starting, with a permission error in its log.** The appdata folder probably belongs to root (check with `ls -ld /mnt/user/appdata/raccvault`). Run the `chown` from [step 2](#2-make-the-folders) and start it again.

**I forgot the admin password.** Set a new **Admin password** in the template (or `ADMIN_PASSWORD` in `.env`) and restart. It has to differ from the value that was there before: each one is applied only once, so that restarts don't undo a password you changed under **Account**.

**I turned off password sign-in and my SSO is broken.** Add the variable `FORCE_PASSWORD_LOGIN=true`, restart, sign in with the password form, fix the provider under **Admin, Settings**, then remove the variable.

**Share links point to the wrong address.** Set **Public URL** under **Admin, Settings, General**.

**Library tab is missing.** It only shows once an admin has added a library, and only to the people that library allows.

**Video or PDF files have no thumbnails.** You built the `slim` image. Rebuild without `--target slim`.
