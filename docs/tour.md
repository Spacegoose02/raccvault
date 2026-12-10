# A tour of RaccVault

A walk through what RaccVault looks like and what each part does, using a demo server with a handful of users and files. All screenshots are from version 1.1.0.

New here? Start with [Setting up RaccVault on Unraid](unraid.md).

- [Files](#files)
- [Previews](#previews)
- [Share links](#share-links)
- [Paste text to get a link](#paste-text-to-get-a-link)
- [File request links](#file-request-links)
- [My shares](#my-shares)
- [Sharing with people on your server](#sharing-with-people-on-your-server)
- [Library](#library)
- [Versions and trash](#versions-and-trash)
- [Your account](#your-account)
- [Admin](#admin)
- [Light theme](#light-theme)

## Files

Your own files and folders. Upload by dragging files onto the page, clicking **Upload**, or pasting a copied photo or screenshot with Ctrl+V (⌘V on a Mac). Uploads are resumable: a dropped connection or even a page reload picks up where it left off, so multi-GB files are fine.

Images, videos and PDFs get thumbnails. Each row shows any share links it has, with a quick **copy** and **revoke**. A **Delete after** setting can make new uploads remove themselves after a while.

![Files in the Photos folder](screenshots/files-photos.png)

**Search all files** looks across every folder, and the column headers sort by name, size or date.

![Search results](screenshots/search.png)

## Previews

Click a file name to preview it without downloading: images, video, audio, PDF, and text or code.

![Image preview](screenshots/preview.png)

## Share links

**Share** on any file or folder makes a link for anyone, with an expiry (1 hour to never), an optional password, and an optional download limit (1 means burn after reading). The same dialog shares with people who have an account on your server.

![Share dialog](screenshots/share-dialog.png)

What the person you send it to sees: a preview, a download button and the file's SHA-256.

![Share page for a photo](screenshots/share-page-image.png)

A folder link lists every file, with a **Download all (.zip)** button that builds the zip on the fly.

![Share page for a folder](screenshots/share-page-folder.png)

Password-protected links ask for the password first.

![Password-protected share page](screenshots/share-page-password.png)

## Paste text to get a link

**Paste text** (or Ctrl+V with text on the Files page) turns notes, a config file or a log into a link. Expiry, password and view limits work as for any link, and link-preview bots in chat apps can't use up a one-time view.

![Paste text dialog](screenshots/paste-dialog.png)

The link shows the text with a **Copy** button.

![Share page for pasted text](screenshots/share-page-paste.png)

## File request links

A request link lets someone without an account upload into one of your folders. Give it a title and a message, choose the folder, and optionally limit how many files and for how long. Tick **Encrypt in the uploader's browser** for end-to-end encrypted uploads that only you can open (set up encryption under Account first).

![New file request dialog](screenshots/request-dialog.png)

What the uploader sees:

![Request page](screenshots/request-page.png)

Your open request links, with how many files came in:

![Requests tab](screenshots/requests.png)

## My shares

Every link you've made in one list, with downloads, expiry and status. **Revoke** stops a link at once.

![My shares](screenshots/my-shares.png)

## Sharing with people on your server

Share a file or folder with another RaccVault user and it shows up under their **Shared with me** tab. Folders can be view-only or allow uploads (which count against the owner's storage). Rows in your own Files list show who you've shared them with.

![Shared with me](screenshots/shared-with-me.png)

## Library

Folders that already live on the server, such as Unraid shares, offered without copying them in. They're read-only in RaccVault: browse, preview, download, zip, and (if the admin allows it) make share links. Admins choose which folders appear and who can see each one.

![Library](screenshots/library.png)

![Inside a library folder](screenshots/library-folder.png)

## Versions and trash

Uploading a file with the same name into the same folder keeps the old one as a version (the `v3` badge), which you can download or restore. Share links always serve the newest version.

Deleting moves things to the **Trash**, where you can restore them or delete them for good. The trash empties itself after 30 days by default.

![Trash](screenshots/trash.png)

## Your account

Click your name at the top right. Here you set your display name and which email alerts you get, pick a theme, turn on two-factor sign-in, set up encryption for request links, and manage API tokens.

The **Network drive (WebDAV)** section gives the address for mounting your files in Windows Explorer, macOS Finder, a Linux file manager, a phone file app or rclone.

![Network drive (WebDAV)](screenshots/account-webdav.png)

**API tokens** are for scripts and the `raccvault-sync` desktop app. They can be read-only and can expire.

![API tokens](screenshots/account-tokens.png)

## Admin

Only admins see this tab.

**Dashboard**: files, storage (and how much deduplication saves), users, active links, open requests, malware status, disk space and recent uploads.

![Admin dashboard](screenshots/admin-dashboard.png)

**Users**: add, edit, disable or delete accounts, set quotas, make admins, and reset two-factor sign-in for someone who lost their phone.

![Users](screenshots/admin-users.png)

**Activity**: sign-ins, uploads, downloads, shares, deletes, backups and settings changes, filterable by type and user.

![Activity log](screenshots/admin-activity.png)

**Backup**: back up now or on a schedule, to a folder and optionally to S3-compatible storage; download a backup as one file; and run the integrity check.

![Backups](screenshots/admin-backup-status.png)

**Settings**: sign-in methods and SSO providers, public URL, quotas, trash and version limits, malware scanning, libraries and email.

![Sign-in settings](screenshots/admin-settings-signin.png)

## Light theme

RaccVault follows your device's light or dark setting, or you can pick one under Account.

![Light theme](screenshots/light-files-photos.png)
