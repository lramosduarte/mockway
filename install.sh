#!/usr/bin/env sh
set -eu

REPO="lramosduarte/mockway"
INSTALL_DIR="${MOCKWAY_INSTALL_DIR:-/usr/local/bin}"
VERSION="${MOCKWAY_VERSION:-latest}"

OS="$(uname -s | tr '[:upper:]' '[:lower:]')"
ARCH="$(uname -m)"

case "$OS" in
  linux|darwin) ;;
  *)
    echo "error: unsupported OS: $OS" >&2
    exit 1
    ;;
esac

case "$ARCH" in
  x86_64|amd64) ARCH="amd64" ;;
  arm64|aarch64) ARCH="arm64" ;;
  *)
    echo "error: unsupported architecture: $ARCH" >&2
    exit 1
    ;;
esac

if [ "$VERSION" = "latest" ]; then
  TAG="$(curl -fsSL "https://api.github.com/repos/${REPO}/releases/latest" | sed -n 's/.*"tag_name": *"\([^"]*\)".*/\1/p' | head -n 1)"
  if [ -z "$TAG" ]; then
    echo "error: could not determine latest release tag from GitHub" >&2
    exit 1
  fi
else
  TAG="$VERSION"
fi

VER_NUM="${TAG#v}"
ASSET="mockway_${VER_NUM}_${OS}_${ARCH}.tar.gz"
URL="https://github.com/${REPO}/releases/download/${TAG}/${ASSET}"

TMP_DIR="$(mktemp -d)"
trap 'rm -rf "$TMP_DIR"' EXIT

echo "Downloading mockway ${TAG} (${OS}/${ARCH})..."
curl -fsSL "$URL" -o "${TMP_DIR}/${ASSET}"
tar -xzf "${TMP_DIR}/${ASSET}" -C "$TMP_DIR"

if [ ! -d "$INSTALL_DIR" ]; then
  mkdir -p "$INSTALL_DIR"
fi

if [ -w "$INSTALL_DIR" ]; then
  mv "${TMP_DIR}/mockway" "${INSTALL_DIR}/mockway"
  chmod +x "${INSTALL_DIR}/mockway"
else
  echo "Installing to ${INSTALL_DIR} (requires sudo)..."
  sudo mv "${TMP_DIR}/mockway" "${INSTALL_DIR}/mockway"
  sudo chmod +x "${INSTALL_DIR}/mockway"
fi

echo "Installed mockway to ${INSTALL_DIR}/mockway"
"${INSTALL_DIR}/mockway" version
