#!/bin/sh
# Baixa a biblioteca nativa NTgCalls (bindings C oficiais) de versão
# FIXADA para third_party/ntgcalls/{ntgcalls.h,libntgcalls.so}.
# Idempotente: se já estiver na versão certa, não baixa de novo.
# A lib é LGPL-3.0; usamos o build shared (link dinâmico).
# Nunca commitar third_party/ (já está no .gitignore).
set -eu

NTGCALLS_VERSION="v4.0.0-rc02"
# sha256 dos zips shared oficiais do release (conferidos na API do GitHub).
SHA256_X86_64="0f9e2173b631edc1208a4cdc05120b7b0b5870844fb27327770e7fc1214819f4"
SHA256_ARM64="8c8f2aac583935595b35372995fafcd9b31c7e8a12af5f73f6406519a94edb92"

cd "$(dirname "$0")/.."
DEST="third_party/ntgcalls"
STAMP="$DEST/.version"

case "$(uname -m)" in
  x86_64|amd64) ARCH="x86_64"; SHA256="$SHA256_X86_64" ;;
  aarch64|arm64) ARCH="arm64"; SHA256="$SHA256_ARM64" ;;
  *) echo "arquitetura não suportada: $(uname -m)" >&2; exit 1 ;;
esac

if [ -f "$STAMP" ] && [ "$(cat "$STAMP")" = "$NTGCALLS_VERSION-$ARCH" ] \
   && [ -f "$DEST/ntgcalls.h" ] && [ -f "$DEST/libntgcalls.so" ]; then
  echo "NTgCalls $NTGCALLS_VERSION ($ARCH) já está em $DEST"
  exit 0
fi

ZIP="ntgcalls.linux-$ARCH-shared_libs.zip"
URL="https://github.com/pytgcalls/ntgcalls/releases/download/$NTGCALLS_VERSION/$ZIP"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

echo "Baixando $URL"
curl -fsSL -o "$TMP/$ZIP" "$URL"
echo "$SHA256  $TMP/$ZIP" | sha256sum -c -

mkdir -p "$TMP/unzip" "$DEST"
unzip -o -q "$TMP/$ZIP" -d "$TMP/unzip"
# O zip pode ter os arquivos na raiz ou numa subpasta; procura os dois.
HEADER="$(find "$TMP/unzip" -name ntgcalls.h | head -n 1)"
LIB="$(find "$TMP/unzip" -name 'libntgcalls.so*' | head -n 1)"
[ -n "$HEADER" ] || { echo "ntgcalls.h não encontrado no zip" >&2; exit 1; }
[ -n "$LIB" ] || { echo "libntgcalls.so não encontrada no zip" >&2; exit 1; }
cp "$HEADER" "$DEST/ntgcalls.h"
cp "$LIB" "$DEST/libntgcalls.so"
echo "$NTGCALLS_VERSION-$ARCH" > "$STAMP"
echo "NTgCalls $NTGCALLS_VERSION ($ARCH) pronto em $DEST"
echo "Rode com: VOICE_ENGINE=ntgcalls CGO_ENABLED=1 go run -tags ntgcalls ./cmd/bot"
