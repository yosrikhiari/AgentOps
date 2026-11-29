#!/bin/sh
# Tower installer: curl -fsSL https://raw.githubusercontent.com/AgentOps/tower/main/install.sh | sh
set -eu

REPO="AgentOps/tower"
BINARY="tower"
INSTALL_DIR="${INSTALL_DIR:-/usr/local/bin}"

# Detect OS and arch
OS=$(uname -s | tr '[:upper:]' '[:lower:]')
ARCH=$(uname -m)
case "$ARCH" in
  x86_64) ARCH="amd64" ;;
  aarch64|arm64) ARCH="arm64" ;;
  *) echo "Unsupported architecture: $ARCH"; exit 1 ;;
esac

case "$OS" in
  linux|darwin) ;;
  *) echo "Unsupported OS: $OS"; exit 1 ;;
esac

# Get latest release tag
LATEST=$(curl -fsSL "https://api.github.com/repos/$REPO/releases/latest" | grep '"tag_name"' | sed -E 's/.*"([^"]+)".*/\1/')
if [ -z "$LATEST" ]; then
  echo "Failed to fetch latest release"
  exit 1
fi

echo "Installing Tower $LATEST for $OS/$ARCH..."

# Download
URL="https://github.com/$REPO/releases/download/$LATEST/tower-${LATEST}-${OS}-${ARCH}"
if [ "$OS" = "windows" ]; then URL="${URL}.exe"; fi
TMP=$(mktemp)
curl -fsSL "$URL" -o "$TMP"
chmod +x "$TMP"

# Verify checksum
CHECKSUMS=$(curl -fsSL "https://github.com/$REPO/releases/download/$LATEST/SHA256SUMS")
EXPECTED=$(echo "$CHECKSUMS" | grep "tower-${LATEST}-${OS}-${ARCH}" | awk '{print $1}')
if [ -n "$EXPECTED" ]; then
  if command -v sha256sum >/dev/null 2>&1; then
    ACTUAL=$(sha256sum "$TMP" | awk '{print $1}')
  else
    ACTUAL=$(shasum -a 256 "$TMP" | awk '{print $1}')
  fi
  if [ "$EXPECTED" != "$ACTUAL" ]; then
    echo "Checksum mismatch! Expected $EXPECTED, got $ACTUAL"
    rm -f "$TMP"
    exit 1
  fi
  echo "Checksum verified."
fi

# Install
if [ -w "$INSTALL_DIR" ]; then
  mv "$TMP" "$INSTALL_DIR/$BINARY"
else
  sudo mv "$TMP" "$INSTALL_DIR/$BINARY"
fi

echo "Tower installed to $INSTALL_DIR/$BINARY"
echo "Run 'tower --version' to verify."
echo ""
echo "Quick start:"
echo "  tower --migrate          # apply DB migrations"
echo "  tower                    # start the gateway on 127.0.0.1:8080"
echo "  tower --help             # see all flags"
