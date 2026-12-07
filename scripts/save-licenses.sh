#!/bin/sh
# Save the licenses of every dependency of webtile-scrape into licenses/ so that each release archive can carry them.
#
# The modules are collected for the host platform and for windows/amd64, because some dependencies exist only
# on one platform (golang.zx2c4.com/wintun is Windows-only). Files that the host pass already saved are kept.
#
# Usage (from anywhere; the script changes to the repository root):
#   sh scripts/save-licenses.sh
#
# The script refuses to run when licenses/ already exists. Move that directory away and run it again. It never
# deletes anything. The go-licenses tool is built once, at the pinned version v1.6.0, from its published module,
# into a directory created with mktemp -d. That directory and the windows pass directory are left in place; they
# are temporary files of this run.
set -eu

cd -- "$(dirname -- "$0")/.." || { echo "save-licenses.sh: cannot enter the repository root" >&2; exit 1; }
if ! grep -qxF 'module github.com/webtile-oss/scrape' go.mod; then
  echo "save-licenses.sh: go.mod does not declare module github.com/webtile-oss/scrape; run it from the webtile-oss/scrape repository" >&2
  exit 1
fi
if [ -e licenses ]; then
  echo "licenses/ already exists; move it away and run again" >&2
  exit 1
fi

GO_LICENSES_VERSION=v1.6.0
IGNORE_FLAGS="--ignore github.com/bogdanfinn/tls-client --ignore github.com/bogdanfinn/fhttp"

BIN_DIR=$(mktemp -d) || { echo "save-licenses.sh: mktemp -d failed" >&2; exit 1; }
WIN_DIR=$(mktemp -d) || { echo "save-licenses.sh: mktemp -d failed" >&2; exit 1; }

GOBIN="$BIN_DIR" go install "github.com/google/go-licenses@$GO_LICENSES_VERSION"
GO_LICENSES="$BIN_DIR/go-licenses"

# shellcheck disable=SC2086 # IGNORE_FLAGS is a fixed list of flags without spaces inside a value.
"$GO_LICENSES" save ./cmd/webtile-scrape --save_path=licenses $IGNORE_FLAGS

# GOOS applies only to this invocation: go-licenses then analyses the windows build, and the binary stays a host binary.
# shellcheck disable=SC2086
env GOOS=windows GOARCH=amd64 CGO_ENABLED=0 "$GO_LICENSES" save ./cmd/webtile-scrape --save_path="$WIN_DIR/licenses" $IGNORE_FLAGS

FILE_LIST="$WIN_DIR/files.txt"
find "$WIN_DIR/licenses" -type f > "$FILE_LIST"
while IFS= read -r src; do
  rel=${src#"$WIN_DIR/licenses"/}
  dst="licenses/$rel"
  if [ ! -e "$dst" ]; then
    mkdir -p "$(dirname "$dst")"
    cp "$src" "$dst"
  fi
done < "$FILE_LIST"

echo "save-licenses.sh: licenses saved to licenses/"
