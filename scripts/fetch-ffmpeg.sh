#!/usr/bin/env sh
# Download a static ffmpeg build (with libopus) into third_party/ffmpeg/.
# The bot auto-detects third_party/ffmpeg/ffmpeg and .../ffprobe when
# FFMPEG_PATH/FFPROBE_PATH are not set. Binaries are git-ignored.
set -eu

case "$(uname -m)" in
  x86_64|amd64) ARCH=amd64 ;;
  aarch64|arm64) ARCH=arm64 ;;
  *) echo "unsupported architecture: $(uname -m)" >&2; exit 1 ;;
esac

URL="https://johnvansickle.com/ffmpeg/releases/ffmpeg-release-${ARCH}-static.tar.xz"
DEST="third_party/ffmpeg"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

mkdir -p "$DEST"
echo "Downloading $URL"
if command -v curl >/dev/null 2>&1; then
  curl -fL --progress-bar -o "$TMP/ffmpeg.tar.xz" "$URL"
elif command -v wget >/dev/null 2>&1; then
  wget -O "$TMP/ffmpeg.tar.xz" "$URL"
else
  echo "curl or wget is required" >&2; exit 1
fi

tar -xJf "$TMP/ffmpeg.tar.xz" -C "$TMP"
SRC_FFMPEG="$(find "$TMP" -maxdepth 3 -type f -name ffmpeg | head -n 1)"
if [ -z "$SRC_FFMPEG" ]; then
  echo "ffmpeg binary not found in archive" >&2; exit 1
fi
SRC_DIR="$(dirname "$SRC_FFMPEG")"

cp "$SRC_DIR/ffmpeg" "$DEST/ffmpeg"
cp "$SRC_DIR/ffprobe" "$DEST/ffprobe"
chmod +x "$DEST/ffmpeg" "$DEST/ffprobe"

"$DEST/ffmpeg" -hide_banner -version | head -n 1
if ! "$DEST/ffmpeg" -hide_banner -encoders 2>/dev/null | grep -q libopus; then
  echo "downloaded ffmpeg does not include libopus encoder" >&2; exit 1
fi
echo "Bundled ffmpeg OK: $DEST/ffmpeg (with libopus)"
