# IMAP Mbox Sync

Import mbox files (Google Takeout or any other mbox) into an IMAP account.
Works with any IMAP server, including Proton Mail Bridge.

- Streams the file message by message: memory use stays around 40 MB regardless of file size.
- Live log of every message, overall and per-connection progress bars, speed, time remaining and finish time.
- Gmail labels become folders (or Proton folders/labels); read/starred state and original dates are kept.
- Parallel upload connections, pause, stop and exact resume, also after a crash or power loss.
- Skips messages that are already on the server, reconnects automatically, and saves messages the server refuses to a separate mbox.

## Run

    chmod +x IMAP-Mbox-Sync-*-x86_64.AppImage
    ./IMAP-Mbox-Sync-*-x86_64.AppImage

The interface opens in an app window (Chromium-family browser) or in your default browser.
It is served on 127.0.0.1 only and needs a one-time link to sign in. The password is kept in memory only.

Without FUSE (containers, minimal systems) add `--appimage-extract-and-run`.
Other options: `--no-browser`, `--no-app-window`, `--port N`, `--version`.

### Proton Mail Bridge

Start Bridge, choose the "Proton Mail Bridge" preset and enter the username and bridge password
shown in Bridge under "Mailbox details". Adjust the port if Bridge shows a different one.

### Google Takeout

Extract the archive and select the `.mbox` file inside `Takeout/Mail`.

## Files

- Settings: `~/.config/imap-mbox-sync/`
- Logs, resume state, failed messages: `~/.local/state/imap-mbox-sync/`

## Build

Needs Go 1.22+, ImageMagick and curl.

    go test ./...
    VERSION=v0.1.0 ./scripts/build-appimage.sh    # writes dist/*.AppImage
