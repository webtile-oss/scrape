#!/bin/sh
# Container test for scripts/install.ps1 under a pinned PowerShell image.
#
# Builds a Windows release layout of webtile-scrape like .goreleaser.yaml does (a zip with webtile-scrape.exe and the licence files,
# and checksums.txt), serves it over 127.0.0.1 with python3, and runs install.ps1 inside the PowerShell container with
# --network host. Each case runs in its own container named audit-install-ps-*, which is removed afterwards.
#
# This runs Linux PowerShell, so the Windows-only paths are not exercised here: the user PATH registry (Add-WebtileScrapeUserPath
# does nothing off Windows), the lock on a running webtile-scrape.exe, and the elevation check. The report of the change lists them
# as untested here.
set -eu

PWSH_IMAGE=${PWSH_IMAGE:-mcr.microsoft.com/powershell@sha256:810c4f1e0c9d23022c3ec18c50a6205ee4b60766f1739d329b2948df1fd7d5b0}
VER="0.0.1-test"
ASSET="webtile-scrape_${VER}_windows_amd64.zip"

cd -- "$(dirname -- "$0")/.." || { echo "install_ps_test.sh: cannot enter repo root" >&2; exit 1; }
REPO=$(pwd)

command -v docker >/dev/null 2>&1 || { echo "install_ps_test.sh: docker is required" >&2; exit 1; }
command -v python3 >/dev/null 2>&1 || { echo "install_ps_test.sh: python3 is required" >&2; exit 1; }
command -v go >/dev/null 2>&1 || { echo "install_ps_test.sh: go is required" >&2; exit 1; }
if [ -z "${TMPDIR:-}" ]; then
  echo "install_ps_test.sh: TMPDIR must be set (never writes to /tmp)" >&2
  exit 1
fi

WORK=$(mktemp -d -p "$TMPDIR" installps.XXXXXX)
SERVER_PID=""
CONTAINERS=""

cleanup() {
  for name in $CONTAINERS; do
    docker rm -f "$name" >/dev/null 2>&1 || true
  done
  if [ -n "$SERVER_PID" ]; then
    kill "$SERVER_PID" 2>/dev/null || true
    wait "$SERVER_PID" 2>/dev/null || true
  fi
  for f in \
    "$WORK/server.log" \
    "$WORK/stage/webtile-scrape.exe" \
    "$WORK/stage/LICENSE" \
    "$WORK/stage/README.md" \
    "$WORK/stage/THIRD_PARTY_NOTICES.md" \
    "$WORK/release/$ASSET" \
    "$WORK/release/checksums.txt" \
    "$WORK/release_bad/$ASSET" \
    "$WORK/release_bad/checksums.txt" \
    "$WORK/checks/leak.ps1" \
    "$WORK/case.log"
  do
    if [ -e "$f" ]; then
      rm -f -- "$f"
    fi
  done
  for d in "$WORK/stage" "$WORK/release" "$WORK/release_bad" "$WORK/checks"; do
    if [ -d "$d" ]; then
      rmdir "$d" 2>/dev/null || true
    fi
  done
  rmdir "$WORK" 2>/dev/null || true
}
trap cleanup EXIT
trap 'exit 1' HUP INT TERM

fail() {
  printf 'install_ps_test.sh: FAIL: %s\n' "$*" >&2
  exit 1
}

mkdir -p "$WORK/stage" "$WORK/release" "$WORK/release_bad" "$WORK/checks"

# The Windows build is the real webtile-scrape binary, built with CGO_ENABLED=0 as the release is.
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -o "$WORK/stage/webtile-scrape.exe" ./cmd/webtile-scrape
cp LICENSE README.md THIRD_PARTY_NOTICES.md "$WORK/stage/"

python3 - "$WORK/stage" "$WORK/release/$ASSET" <<'PY'
import hashlib
import os
import sys
import zipfile

stage, archive = sys.argv[1], sys.argv[2]
names = ["webtile-scrape.exe", "LICENSE", "README.md", "THIRD_PARTY_NOTICES.md"]
with zipfile.ZipFile(archive, "w", zipfile.ZIP_DEFLATED) as zf:
    for name in names:
        zf.write(os.path.join(stage, name), name)
with open(archive, "rb") as f:
    digest = hashlib.sha256(f.read()).hexdigest()
with open(os.path.join(os.path.dirname(archive), "checksums.txt"), "w") as f:
    f.write(f"{digest}  {os.path.basename(archive)}\n")
PY

# The bad release has one flipped byte in the archive and the checksums of the good one.
python3 - "$WORK/release/$ASSET" "$WORK/release_bad/$ASSET" <<'PY'
import sys
with open(sys.argv[1], "rb") as f:
    data = bytearray(f.read())
data[-1] ^= 0x01
with open(sys.argv[2], "wb") as f:
    f.write(data)
PY
cp "$WORK/release/checksums.txt" "$WORK/release_bad/checksums.txt"

# leak.ps1 runs install.ps1 the way "irm ... | iex" does, then reports what the install left in the caller's session.
cat > "$WORK/checks/leak.ps1" <<'PS'
$ErrorActionPreference = 'SilentlyContinue'
$ProgressPreference = 'Continue'
Get-Content -Raw /work/scripts/install.ps1 | Invoke-Expression
Write-Output ('prefs=' + $ErrorActionPreference + ',' + $ProgressPreference)
Write-Output ('functions=' + @(Get-Command -CommandType Function -Name '*WebtileScrape*' -ErrorAction SilentlyContinue).Count)
Write-Output ('variables=' + @(Get-Variable -Name ReleaseBaseUrl, LatestReleaseApi, WebtileScrapeRepository -ErrorAction SilentlyContinue).Count)
PS

PYTHONUNBUFFERED=1 python3 -u -m http.server 0 --bind 127.0.0.1 --directory "$WORK" > "$WORK/server.log" 2>&1 &
SERVER_PID=$!
PORT=""
i=0
while [ "$i" -lt 50 ]; do
  if [ -s "$WORK/server.log" ]; then
    PORT=$(sed -n 's/.*port \([0-9][0-9]*\).*/\1/p' "$WORK/server.log" | head -n 1)
    if [ -n "$PORT" ]; then
      break
    fi
  fi
  sleep 0.1
  i=$((i + 1))
done
[ -n "$PORT" ] || fail "local http.server did not report a bound port"
BASE="http://127.0.0.1:$PORT"

# run_case NAME SCRIPT_COMMAND... runs one container with a fresh tmpfs and the given shell command, and keeps its output.
# The runtime directory is under the tmpfs, so no webtile-scrape daemon can start on the user's socket under /run/user.
run_case() {
  name=$1
  shift
  CONTAINERS="$CONTAINERS $name"
  docker run --name "$name" --network host --entrypoint sh \
    --tmpfs /scratch -e TMPDIR=/scratch -e XDG_RUNTIME_DIR=/scratch/xdg-runtime \
    -e VERSION="$VER" \
    -v "$REPO/scripts:/work/scripts:ro" \
    -v "$WORK/checks:/checks:ro" \
    "$PWSH_IMAGE" -c "mkdir -p /scratch/xdg-runtime && $*" > "$WORK/case.log" 2>&1 || true
  docker rm -f "$name" >/dev/null 2>&1 || true
}

# Case (a): a good release installs the binary; NO_SETUP=1 skips setup.
run_case audit-install-ps-good \
  "BASE_URL=$BASE/release INSTALL_DIR=/scratch/good NO_SETUP=1 pwsh -NoProfile -NonInteractive -File /work/scripts/install.ps1; echo exit=\$?; test -f /scratch/good/webtile-scrape.exe && echo binary-present"
grep -qF 'installed webtile-scrape 0.0.1-test to /scratch/good/webtile-scrape.exe' "$WORK/case.log" \
  || fail "case (a) did not report the install: $(cat "$WORK/case.log")"
grep -qF 'exit=0' "$WORK/case.log" || fail "case (a) install.ps1 did not exit 0: $(cat "$WORK/case.log")"
grep -qF 'binary-present' "$WORK/case.log" || fail "case (a) binary not installed: $(cat "$WORK/case.log")"
grep -qF 'setup skipped' "$WORK/case.log" || fail "case (a) NO_SETUP=1 did not skip setup: $(cat "$WORK/case.log")"

# Case (b): a checksum mismatch stops the install and installs nothing.
run_case audit-install-ps-badsum \
  "BASE_URL=$BASE/release_bad INSTALL_DIR=/scratch/bad NO_SETUP=1 pwsh -NoProfile -NonInteractive -File /work/scripts/install.ps1; echo exit=\$?; test -e /scratch/bad/webtile-scrape.exe && echo binary-present || echo binary-absent"
grep -qF 'SHA-256 mismatch' "$WORK/case.log" || fail "case (b) did not report the mismatch: $(cat "$WORK/case.log")"
grep -qF 'exit=1' "$WORK/case.log" || fail "case (b) mismatch did not exit 1: $(cat "$WORK/case.log")"
grep -qF 'binary-absent' "$WORK/case.log" || fail "case (b) installed a binary despite the mismatch: $(cat "$WORK/case.log")"

# Case (c): the one-line form "irm ... | iex" runs the same script text, so Invoke-Expression installs too.
run_case audit-install-ps-iex \
  "BASE_URL=$BASE/release INSTALL_DIR=/scratch/iex NO_SETUP=1 pwsh -NoProfile -NonInteractive -Command 'Get-Content -Raw /work/scripts/install.ps1 | Invoke-Expression'; echo exit=\$?; test -f /scratch/iex/webtile-scrape.exe && echo binary-present"
grep -qF 'installed webtile-scrape 0.0.1-test to /scratch/iex/webtile-scrape.exe' "$WORK/case.log" \
  || fail "case (c) iex form did not install: $(cat "$WORK/case.log")"
grep -qF 'binary-present' "$WORK/case.log" || fail "case (c) iex form left no binary: $(cat "$WORK/case.log")"

# Case (c2): after the script runs, the caller's preferences are unchanged, and no WebtileScrape function or base URL variable is
# left in the caller's session. The caller starts with SilentlyContinue and Continue, which the script would change.
run_case audit-install-ps-leak \
  "BASE_URL=$BASE/release INSTALL_DIR=/scratch/leak NO_SETUP=1 pwsh -NoProfile -NonInteractive -File /checks/leak.ps1; echo exit=\$?"
grep -qF 'exit=0' "$WORK/case.log" || fail "case (c2) the leak check did not run the install: $(cat "$WORK/case.log")"
grep -qF 'prefs=SilentlyContinue,Continue' "$WORK/case.log" \
  || fail "case (c2) the install changed the caller's preferences: $(cat "$WORK/case.log")"
grep -qF 'functions=0' "$WORK/case.log" || fail "case (c2) a WebtileScrape function leaked into the session: $(cat "$WORK/case.log")"
grep -qF 'variables=0' "$WORK/case.log" || fail "case (c2) a base URL or repository variable leaked into the session: $(cat "$WORK/case.log")"

# Case (d): without NO_SETUP the script reaches "webtile-scrape setup". The Windows binary cannot run on Linux, so the run must
# fail there, and the failure must come from the setup step, not be silent.
run_case audit-install-ps-setup \
  "BASE_URL=$BASE/release INSTALL_DIR=/scratch/setup pwsh -NoProfile -NonInteractive -File /work/scripts/install.ps1; echo exit=\$?"
grep -qF 'installed webtile-scrape 0.0.1-test' "$WORK/case.log" || fail "case (d) did not install before setup: $(cat "$WORK/case.log")"
if grep -qF 'exit=0' "$WORK/case.log"; then
  fail "case (d) reported success although the Windows binary cannot run on Linux: $(cat "$WORK/case.log")"
fi

# Case (e): Windows ARM64 installs the amd64 archive and says so in one line. The release has no arm64 archive, so a
# successful install proves that the amd64 asset was fetched.
run_case audit-install-ps-arm64 \
  "PROCESSOR_ARCHITECTURE=ARM64 BASE_URL=$BASE/release INSTALL_DIR=/scratch/arm NO_SETUP=1 pwsh -NoProfile -NonInteractive -File /work/scripts/install.ps1; echo exit=\$?"
grep -qF 'Windows ARM64 has no arm64 archive; installing the amd64 build' "$WORK/case.log" \
  || fail "case (e) did not print the ARM64 note: $(cat "$WORK/case.log")"
grep -qF 'installed webtile-scrape 0.0.1-test to /scratch/arm/webtile-scrape.exe' "$WORK/case.log" \
  || fail "case (e) did not install the amd64 build on ARM64: $(cat "$WORK/case.log")"
grep -qF 'exit=0' "$WORK/case.log" || fail "case (e) ARM64 install did not exit 0: $(cat "$WORK/case.log")"

# Case (f): a re-install replaces an existing webtile-scrape.exe and an older webtile-scrape.exe.old, and removes the .old afterwards.
run_case audit-install-ps-reinstall \
  "mkdir -p /scratch/rel && printf 'OLDBINARY' > /scratch/rel/webtile-scrape.exe && printf stale > /scratch/rel/webtile-scrape.exe.old && BASE_URL=$BASE/release INSTALL_DIR=/scratch/rel NO_SETUP=1 pwsh -NoProfile -NonInteractive -File /work/scripts/install.ps1; echo exit=\$?; test -e /scratch/rel/webtile-scrape.exe.old && echo old-left || echo old-removed; head -c 2 /scratch/rel/webtile-scrape.exe; echo"
grep -qF 'exit=0' "$WORK/case.log" || fail "case (f) re-install did not exit 0: $(cat "$WORK/case.log")"
grep -qF 'old-removed' "$WORK/case.log" || fail "case (f) left webtile-scrape.exe.old behind: $(cat "$WORK/case.log")"
grep -qF 'MZ' "$WORK/case.log" || fail "case (f) the existing webtile-scrape.exe was not replaced: $(cat "$WORK/case.log")"

echo "install_ps_test.sh: ALL CASES PASSED (Linux PowerShell; the Windows-only paths were not exercised)"
