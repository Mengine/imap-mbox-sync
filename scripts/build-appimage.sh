#!/usr/bin/env bash
# Builds a self-contained AppImage into dist/.
# Needs: go (>= 1.22), ImageMagick (magick or convert), curl.
set -euo pipefail
cd "$(dirname "$0")/.."

VERSION="${VERSION:-$(git describe --tags --always --dirty 2>/dev/null || echo dev)}"
ARCH="${ARCH:-x86_64}"
case "$ARCH" in x86_64) GOARCH=amd64 ;; aarch64) GOARCH=arm64 ;; *) echo "unsupported ARCH $ARCH" >&2; exit 1 ;; esac

BUILD=build/AppDir
rm -rf "$BUILD"
mkdir -p "$BUILD/usr/bin" "$BUILD/usr/share/applications" "$BUILD/usr/share/icons/hicolor/256x256/apps" \
  "$BUILD/usr/share/icons/hicolor/scalable/apps" dist

# Static binary: no libc dependency, runs on any distribution.
CGO_ENABLED=0 GOOS=linux GOARCH=$GOARCH go build -trimpath \
  -ldflags "-s -w -X main.version=$VERSION" -o "$BUILD/usr/bin/imap-mbox-sync" ./cmd/imap-mbox-sync

IM=$(command -v magick || command -v convert)
"$IM" -background none -density 384 internal/server/web/icon.svg -resize 256x256 "$BUILD/imap-mbox-sync.png"
cp "$BUILD/imap-mbox-sync.png" "$BUILD/usr/share/icons/hicolor/256x256/apps/"
cp "$BUILD/imap-mbox-sync.png" "$BUILD/.DirIcon"
cp internal/server/web/icon.svg "$BUILD/usr/share/icons/hicolor/scalable/apps/imap-mbox-sync.svg"
cp packaging/imap-mbox-sync.desktop "$BUILD/"
cp packaging/imap-mbox-sync.desktop "$BUILD/usr/share/applications/"
install -m 755 packaging/AppRun "$BUILD/AppRun"

TOOL="${APPIMAGETOOL:-build/appimagetool}"
if [ ! -x "$TOOL" ]; then
  curl -fsSL -o build/appimagetool \
    "https://github.com/AppImage/appimagetool/releases/download/continuous/appimagetool-$(uname -m).AppImage"
  chmod +x build/appimagetool
  TOOL=build/appimagetool
fi
OUT="dist/IMAP-Mbox-Sync-$VERSION-$ARCH.AppImage"
ARCH=$ARCH VERSION=$VERSION "$TOOL" --appimage-extract-and-run --no-appstream "$BUILD" "$OUT"
chmod +x "$OUT"
echo "Built $OUT"
