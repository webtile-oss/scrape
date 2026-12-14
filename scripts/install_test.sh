#!/bin/sh
# Offline test suite for scripts/install.sh.
#
# Builds a local webtile-scrape binary, packs a release tarball matching .goreleaser.yaml, serves it over
# 127.0.0.1 on an OS-assigned ephemeral port via python3 -m http.server, and verifies all install
# and failure cases inside a temporary directory under TMPDIR.
set -eu

# The suite runs in a new session without a controlling terminal. install.sh asks on /dev/tty when it can, and a test must
# never wait for an answer or reach the real agents of the machine that runs it.
if ! command -v python3 >/dev/null 2>&1; then
  echo "install_test.sh: python3 is required" >&2
  exit 1
fi
if [ -z "${INSTALL_TEST_DETACHED:-}" ]; then
  INSTALL_TEST_DETACHED=1
  export INSTALL_TEST_DETACHED
  exec python3 -c 'import os, sys; os.setsid(); os.execvp(sys.argv[1], sys.argv[1:])' sh "$0" "$@" < /dev/null
fi

# The install-only cases below must not run "webtile-scrape setup". The setup cases set NO_SETUP=0 themselves.
NO_SETUP=1
export NO_SETUP

cd -- "$(dirname -- "$0")/.." || { echo "install_test.sh: cannot enter repo root" >&2; exit 1; }

INSTALL_SCRIPT=${INSTALL_SCRIPT:-./scripts/install.sh}
[ -f "$INSTALL_SCRIPT" ] || { echo "install_test.sh: missing $INSTALL_SCRIPT" >&2; exit 1; }
command -v curl >/dev/null 2>&1 || { echo "install_test.sh: curl is required" >&2; exit 1; }

if [ -z "${TMPDIR:-}" ]; then
  echo "install_test.sh: TMPDIR must be set (never writes to /tmp)" >&2
  exit 1
fi

WORK=$(mktemp -d -p "$TMPDIR" installtest.XXXXXX)
SERVER_PID=""

# Every webtile-scrape binary that this suite runs gets a runtime directory under TMPDIR, so that no daemon can start on the
# user's socket under /run/user.
mkdir -m 700 "$WORK/xdg-runtime"
XDG_RUNTIME_DIR="$WORK/xdg-runtime"
export XDG_RUNTIME_DIR

rm_file() {
  if [ -e "$1" ] || [ -L "$1" ]; then
    rm -f -- "$1"
  fi
}

UPGRADE_PIDS=""

cleanup() {
  for pid in $UPGRADE_PIDS; do
    kill "$pid" 2>/dev/null || true
    wait "$pid" 2>/dev/null || true
  done
  if [ -n "$SERVER_PID" ]; then
    kill "$SERVER_PID" 2>/dev/null || true
    wait "$SERVER_PID" 2>/dev/null || true
  fi
  for f in \
    "$WORK/server.log" \
    "$WORK/build/webtile-scrape" \
    "$WORK/stage/webtile-scrape" \
    "$WORK/stage/LICENSE" \
    "$WORK/stage/README.md" \
    "$WORK/stage/THIRD_PARTY_NOTICES.md" \
    "$WORK/release/checksums.txt" \
    "$WORK/release/${ASSET:-none}" \
    "$WORK/release_bad/checksums.txt" \
    "$WORK/release_bad/${ASSET:-none}" \
    "$WORK/release_missing/checksums.txt" \
    "$WORK/release_missing/${ASSET:-none}" \
    "$WORK/bin_ok/webtile-scrape" \
    "$WORK/bin_bad/webtile-scrape" \
    "$WORK/bin_missing/webtile-scrape" \
    "$WORK/bin_arch/webtile-scrape" \
    "$WORK/bin_root/webtile-scrape" \
    "$WORK/bin_owned/webtile-scrape" \
    "$WORK/fake_uname_os/uname" \
    "$WORK/fake_uname_arch/uname" \
    "$WORK/fake_id_root/id" \
    "$WORK/bin_nosetup/webtile-scrape" \
    "$WORK/bin_nosetup_env/webtile-scrape" \
    "$WORK/bin_setup/webtile-scrape" \
    "$WORK/bin_path/webtile-scrape" \
    "$WORK/bin_nomod/webtile-scrape" \
    "$WORK/bin_fish/webtile-scrape" \
    "$WORK/bin_fail/webtile-scrape" \
    "$WORK/bin_plain/webtile-scrape" \
    "$WORK/bin_onpath/webtile-scrape" \
    "$WORK/setup/tools/claude" \
    "$WORK/setup/calls.log" \
    "$WORK/setup/home/.bashrc" \
    "$WORK/out.log" \
    "$WORK/bin_upgrade/webtile-scrape" \
    "$WORK/upgrade_stub/main.go" \
    "$WORK/upgrade_stub/webtile-scrape"
  do
    rm_file "$f"
  done
  for d in \
    "$WORK/build" \
    "$WORK/stage" \
    "$WORK/release" \
    "$WORK/release_bad" \
    "$WORK/release_missing" \
    "$WORK/bin_ok" \
    "$WORK/bin_bad" \
    "$WORK/bin_missing" \
    "$WORK/bin_arch" \
    "$WORK/bin_root" \
    "$WORK/bin_owned" \
    "$WORK/fake_uname_os" \
    "$WORK/fake_uname_arch" \
    "$WORK/fake_id_root" \
    "$WORK/bin_nosetup" \
    "$WORK/bin_nosetup_env" \
    "$WORK/bin_setup" \
    "$WORK/bin_path" \
    "$WORK/bin_nomod" \
    "$WORK/bin_fish" \
    "$WORK/bin_fail" \
    "$WORK/bin_plain" \
    "$WORK/bin_onpath" \
    "$WORK/bin_upgrade" \
    "$WORK/upgrade_stub" \
    "$WORK/xdg-runtime" \
    "$WORK/setup/tools" \
    "$WORK/setup/home" \
    "$WORK/setup/home_nomod" \
    "$WORK/setup/home_fish" \
    "$WORK/setup/home_plain" \
    "$WORK/setup" \
    "$WORK" \
    ;
  do
    if [ -d "$d" ]; then
      rmdir "$d" 2>/dev/null || true
    fi
  done
}
trap cleanup EXIT
trap 'exit 1' HUP INT TERM

fail() {
  printf 'install_test.sh: FAIL: %s\n' "$*" >&2
  exit 1
}

sha256_file() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | awk '{ print $1 }'
  else
    shasum -a 256 "$1" | awk '{ print $1 }'
  fi
}

case "$(uname -s)" in
  Linux) OS=linux ;;
  Darwin) OS=darwin ;;
  *) fail "unsupported test host OS: $(uname -s)" ;;
esac

case "$(uname -m)" in
  x86_64 | amd64) ARCH=amd64 ;;
  aarch64 | arm64) ARCH=arm64 ;;
  *) fail "unsupported test host arch: $(uname -m)" ;;
esac

VER="0.0.1-test"
ASSET="webtile-scrape_${VER}_${OS}_${ARCH}.tar.gz"

mkdir -p \
  "$WORK/build" \
  "$WORK/stage" \
  "$WORK/release" \
  "$WORK/release_bad" \
  "$WORK/release_missing" \
  "$WORK/bin_ok" \
  "$WORK/bin_bad" \
  "$WORK/bin_missing" \
  "$WORK/bin_arch" \
  "$WORK/bin_root" \
  "$WORK/bin_owned" \
  "$WORK/fake_uname_os" \
  "$WORK/fake_uname_arch" \
  "$WORK/fake_id_root"

# Build the real webtile-scrape binary with CGO_ENABLED=0 and pack a release archive matching .goreleaser.yaml.
CGO_ENABLED=0 go build -trimpath -o "$WORK/build/webtile-scrape" ./cmd/webtile-scrape
cp "$WORK/build/webtile-scrape" "$WORK/stage/webtile-scrape"
cp LICENSE README.md THIRD_PARTY_NOTICES.md "$WORK/stage/"
tar -czf "$WORK/release/$ASSET" -C "$WORK/stage" webtile-scrape LICENSE README.md THIRD_PARTY_NOTICES.md
GOOD_SUM=$(sha256_file "$WORK/release/$ASSET")
printf '%s  %s\n' "$GOOD_SUM" "$ASSET" > "$WORK/release/checksums.txt"

# Variant 1: flipped byte in archive while checksums.txt still expects GOOD_SUM.
python3 - "$WORK/release/$ASSET" "$WORK/release_bad/$ASSET" <<'PY'
import sys
with open(sys.argv[1], "rb") as f:
    data = bytearray(f.read())
data[-1] ^= 0x01
with open(sys.argv[2], "wb") as f:
    f.write(data)
PY
cp "$WORK/release/checksums.txt" "$WORK/release_bad/checksums.txt"

# Variant 2: valid archive, missing checksum line.
cp "$WORK/release/$ASSET" "$WORK/release_missing/$ASSET"
printf '%s  webtile-scrape_%s_other_arch.tar.gz\n' "$GOOD_SUM" "$VER" > "$WORK/release_missing/checksums.txt"

# Start local HTTP server on 127.0.0.1 with an OS-chosen ephemeral port.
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

# Case (a): good archive installs and webtile-scrape version runs.
VERSION="$VER" BASE_URL="$BASE/release" INSTALL_DIR="$WORK/bin_ok" \
  sh "$INSTALL_SCRIPT" > "$WORK/out.log" 2>&1 || fail "case (a) install failed: $(cat "$WORK/out.log")"
[ -x "$WORK/bin_ok/webtile-scrape" ] || fail "case (a) binary missing"
VER_OUT=$("$WORK/bin_ok/webtile-scrape" version) || fail "case (a) webtile-scrape version failed"
case "$VER_OUT" in
  webtile-scrape\ *) ;;
  *) fail "case (a) unexpected version output: $VER_OUT" ;;
esac

# Case (b): flipped byte in archive aborts with checksum error and installs nothing.
if VERSION="$VER" BASE_URL="$BASE/release_bad" INSTALL_DIR="$WORK/bin_bad" \
  sh "$INSTALL_SCRIPT" > "$WORK/out.log" 2>&1; then
  fail "case (b) tampered archive unexpectedly succeeded"
fi
grep -qi 'checksum\|SHA-256\|mismatch' "$WORK/out.log" || fail "case (b) missing checksum error: $(cat "$WORK/out.log")"
[ ! -e "$WORK/bin_bad/webtile-scrape" ] || fail "case (b) installed binary despite bad checksum"

# Case (c): missing checksum line aborts and installs nothing.
if VERSION="$VER" BASE_URL="$BASE/release_missing" INSTALL_DIR="$WORK/bin_missing" \
  sh "$INSTALL_SCRIPT" > "$WORK/out.log" 2>&1; then
  fail "case (c) missing checksum line unexpectedly succeeded"
fi
grep -qi 'checksums\.txt' "$WORK/out.log" || fail "case (c) missing checksums.txt error: $(cat "$WORK/out.log")"
[ ! -e "$WORK/bin_missing/webtile-scrape" ] || fail "case (c) installed binary despite missing checksum"

# Case (d): unsupported OS and unsupported arch abort with a clear message.
cat > "$WORK/fake_uname_os/uname" <<'SH'
#!/bin/sh
if [ "${1:-}" = "-s" ]; then echo "Plan9"; else echo "x86_64"; fi
SH
chmod +x "$WORK/fake_uname_os/uname"
if PATH="$WORK/fake_uname_os:$PATH" VERSION="$VER" BASE_URL="$BASE/release" INSTALL_DIR="$WORK/bin_arch" \
  sh "$INSTALL_SCRIPT" > "$WORK/out.log" 2>&1; then
  fail "case (d1) unsupported OS unexpectedly succeeded"
fi
grep -qi 'unsupported OS' "$WORK/out.log" || fail "case (d1) missing unsupported OS error: $(cat "$WORK/out.log")"

cat > "$WORK/fake_uname_arch/uname" <<'SH'
#!/bin/sh
if [ "${1:-}" = "-s" ]; then echo "Linux"; else echo "riscv64"; fi
SH
chmod +x "$WORK/fake_uname_arch/uname"
if PATH="$WORK/fake_uname_arch:$PATH" VERSION="$VER" BASE_URL="$BASE/release" INSTALL_DIR="$WORK/bin_arch" \
  sh "$INSTALL_SCRIPT" > "$WORK/out.log" 2>&1; then
  fail "case (d2) unsupported arch unexpectedly succeeded"
fi
grep -qi 'unsupported architecture' "$WORK/out.log" || fail "case (d2) missing unsupported architecture error: $(cat "$WORK/out.log")"

# Case (e): root guard refuses unless ALLOW_ROOT=1; refuses unowned/foreign binary unless FORCE=1.
cat > "$WORK/fake_id_root/id" <<'SH'
#!/bin/sh
echo 0
SH
chmod +x "$WORK/fake_id_root/id"

if PATH="$WORK/fake_id_root:$PATH" VERSION="$VER" BASE_URL="$BASE/release" INSTALL_DIR="$WORK/bin_root" \
  sh "$INSTALL_SCRIPT" > "$WORK/out.log" 2>&1; then
  fail "case (e1) root guard did not refuse uid 0"
fi
grep -qi 'root' "$WORK/out.log" || fail "case (e1) missing root refusal message: $(cat "$WORK/out.log")"
[ ! -e "$WORK/bin_root/webtile-scrape" ] || fail "case (e1) installed binary as root without ALLOW_ROOT=1"

# Foreign non-webtile-scrape file at destination must not be overwritten without FORCE=1.
printf '#!/bin/sh\necho foreign\n' > "$WORK/bin_owned/webtile-scrape"
chmod +x "$WORK/bin_owned/webtile-scrape"
if VERSION="$VER" BASE_URL="$BASE/release" INSTALL_DIR="$WORK/bin_owned" \
  sh "$INSTALL_SCRIPT" > "$WORK/out.log" 2>&1; then
  fail "case (e2) overwrote foreign binary without warning/FORCE=1"
fi
grep -q 'foreign' "$WORK/bin_owned/webtile-scrape" || fail "case (e2) modified foreign binary"

# Different-UID binary (simulated via stub id=0 + ALLOW_ROOT=1 against file owned by real uid) must refuse without FORCE=1.
cp "$WORK/build/webtile-scrape" "$WORK/bin_owned/webtile-scrape"
if PATH="$WORK/fake_id_root:$PATH" ALLOW_ROOT=1 VERSION="$VER" BASE_URL="$BASE/release" INSTALL_DIR="$WORK/bin_owned" \
  sh "$INSTALL_SCRIPT" > "$WORK/out.log" 2>&1; then
  fail "case (e3) overwrote binary owned by another uid without FORCE=1"
fi
grep -qi 'owned by uid' "$WORK/out.log" || fail "case (e3) missing ownership error: $(cat "$WORK/out.log")"

# With FORCE=1 on a foreign file it warns and replaces.
printf '#!/bin/sh\necho foreign\n' > "$WORK/bin_owned/webtile-scrape"
chmod +x "$WORK/bin_owned/webtile-scrape"
VERSION="$VER" BASE_URL="$BASE/release" INSTALL_DIR="$WORK/bin_owned" FORCE=1 \
  sh "$INSTALL_SCRIPT" > "$WORK/out.log" 2>&1 || fail "case (e4) FORCE=1 failed: $(cat "$WORK/out.log")"
grep -qi 'warning:' "$WORK/out.log" || fail "case (e4) FORCE=1 did not warn: $(cat "$WORK/out.log")"
"$WORK/bin_owned/webtile-scrape" version >/dev/null || fail "case (e4) replaced binary failed version check"

# Setup cases. A fake claude is the only agent tool on PATH, so setup can run its real command sequence without touching
# the machine's agents. SETUP_CALLS records each call of the fake, one per line.
SETUP_DIR="$WORK/setup"
mkdir -p "$SETUP_DIR/tools" "$SETUP_DIR/home" "$SETUP_DIR/home_nomod" "$SETUP_DIR/home_fish" "$SETUP_DIR/home_plain"
cat > "$SETUP_DIR/tools/claude" <<'SH'
#!/bin/sh
printf 'claude' >> "$SETUP_CALLS"
for a in "$@"; do printf ' [%s]' "$a" >> "$SETUP_CALLS"; done
printf '\n' >> "$SETUP_CALLS"
case "$1 $2" in
  "mcp get")
    echo 'No MCP server named "webtile-scrape".' >&2
    exit 1 ;;
  "mcp add")
    if [ -n "${SETUP_FAIL_ADD:-}" ]; then
      echo "claude: mcp add refused on purpose" >&2
      exit 3
    fi
    echo "Added stdio MCP server webtile-scrape to user config"
    exit 0 ;;
esac
echo "claude: unexpected arguments: $*" >&2
exit 2
SH
chmod 755 "$SETUP_DIR/tools/claude"
SETUP_CALLS="$SETUP_DIR/calls.log"
export SETUP_CALLS
SETUP_PATH="$SETUP_DIR/tools:/usr/bin:/bin"

# Case (f): --no-setup and NO_SETUP=1 install without running setup. The fake claude must see no call.
: > "$SETUP_CALLS"
env NO_SETUP=0 PATH="$SETUP_PATH" VERSION="$VER" BASE_URL="$BASE/release" INSTALL_DIR="$WORK/bin_nosetup" \
  sh "$INSTALL_SCRIPT" --no-setup > "$WORK/out.log" 2>&1 || fail "case (f1) --no-setup install failed: $(cat "$WORK/out.log")"
[ -x "$WORK/bin_nosetup/webtile-scrape" ] || fail "case (f1) binary missing"
[ ! -s "$SETUP_CALLS" ] || fail "case (f1) --no-setup ran a tool command: $(cat "$SETUP_CALLS")"
grep -qF 'setup skipped' "$WORK/out.log" || fail "case (f1) missing skip note: $(cat "$WORK/out.log")"

env NO_SETUP=1 PATH="$SETUP_PATH" VERSION="$VER" BASE_URL="$BASE/release" INSTALL_DIR="$WORK/bin_nosetup_env" \
  sh "$INSTALL_SCRIPT" --yes --harness claude > "$WORK/out.log" 2>&1 || fail "case (f2) NO_SETUP=1 install failed: $(cat "$WORK/out.log")"
[ ! -s "$SETUP_CALLS" ] || fail "case (f2) NO_SETUP=1 ran a tool command: $(cat "$SETUP_CALLS")"

# Case (g): setup runs with the install arguments. INSTALL_DIR is not on PATH and no profile change is allowed here, so
# setup registers the absolute path of the installed binary.
: > "$SETUP_CALLS"
env NO_SETUP=0 PATH="$SETUP_PATH" HOME="$SETUP_DIR/home" SHELL=/bin/sh VERSION="$VER" BASE_URL="$BASE/release" \
  INSTALL_DIR="$WORK/bin_setup" sh "$INSTALL_SCRIPT" --yes --harness claude > "$WORK/out.log" 2>&1 \
  || fail "case (g) install with setup failed: $(cat "$WORK/out.log")"
grep -qF "claude [mcp] [add] [--scope] [user] [webtile-scrape] [--] [$WORK/bin_setup/webtile-scrape] [mcp]" "$SETUP_CALLS" \
  || fail "case (g) setup did not register the absolute binary path: $(cat "$SETUP_CALLS")"
grep -qF 'Claude Code (claude): added' "$WORK/out.log" || fail "case (g) setup did not report the addition: $(cat "$WORK/out.log")"
[ ! -e "$SETUP_DIR/home/.profile" ] || fail "case (g) changed a profile without --add-to-path"
# setup also installs the agent skill for Claude Code, naming the absolute path because it is not on PATH.
SKILL_FILE="$SETUP_DIR/home/.claude/skills/webtile-scrape/SKILL.md"
grep -qF 'Agent skill for Claude Code: added' "$WORK/out.log" || fail "case (g) setup did not report the skill: $(cat "$WORK/out.log")"
grep -qF "run it as \`$WORK/bin_setup/webtile-scrape\`" "$SKILL_FILE" \
  || fail "case (g) the skill does not name the installed binary: $(head -12 "$SKILL_FILE" 2>&1)"

# Case (h): --add-to-path writes one marked PATH line to the bash profile, once. INSTALL_DIR was not on PATH when the script
# started, so setup registers the absolute path: a terminal that is already open does not see the new profile line.
: > "$SETUP_CALLS"
PATH_LINE="export PATH=\"$WORK/bin_path:\$PATH\" # added by webtile-scrape install.sh"
for run in 1 2; do
  env NO_SETUP=0 PATH="$SETUP_PATH" HOME="$SETUP_DIR/home" SHELL=/bin/bash VERSION="$VER" BASE_URL="$BASE/release" \
    INSTALL_DIR="$WORK/bin_path" sh "$INSTALL_SCRIPT" --add-to-path --yes --harness claude > "$WORK/out.log" 2>&1 \
    || fail "case (h) run $run failed: $(cat "$WORK/out.log")"
done
[ "$(grep -cFx -- "$PATH_LINE" "$SETUP_DIR/home/.bashrc")" = 1 ] \
  || fail "case (h) profile does not hold exactly one PATH line: $(cat "$SETUP_DIR/home/.bashrc")"
grep -qF "claude [mcp] [add] [--scope] [user] [webtile-scrape] [--] [$WORK/bin_path/webtile-scrape] [mcp]" "$SETUP_CALLS" \
  || fail "case (h) setup did not register the absolute path: $(cat "$SETUP_CALLS")"

# Case (n): when INSTALL_DIR is on PATH before the script starts, setup registers the bare name, because PATH resolves it
# to the installed binary.
: > "$SETUP_CALLS"
env NO_SETUP=0 PATH="$WORK/bin_onpath:$SETUP_PATH" HOME="$SETUP_DIR/home" SHELL=/bin/bash VERSION="$VER" \
  BASE_URL="$BASE/release" INSTALL_DIR="$WORK/bin_onpath" sh "$INSTALL_SCRIPT" --yes --harness claude > "$WORK/out.log" 2>&1 \
  || fail "case (n) install failed: $(cat "$WORK/out.log")"
grep -qF 'claude [mcp] [add] [--scope] [user] [webtile-scrape] [--] [webtile-scrape] [mcp]' "$SETUP_CALLS" \
  || fail "case (n) setup did not register the bare name: $(cat "$SETUP_CALLS")"

# Case (i): --no-modify-path never touches the profile; the line is printed and setup registers the absolute path.
: > "$SETUP_CALLS"
env NO_SETUP=0 PATH="$SETUP_PATH" HOME="$SETUP_DIR/home_nomod" SHELL=/bin/bash VERSION="$VER" BASE_URL="$BASE/release" \
  INSTALL_DIR="$WORK/bin_nomod" sh "$INSTALL_SCRIPT" --no-modify-path --yes --harness claude > "$WORK/out.log" 2>&1 \
  || fail "case (i) install failed: $(cat "$WORK/out.log")"
[ ! -e "$SETUP_DIR/home_nomod/.bashrc" ] || fail "case (i) --no-modify-path wrote the profile"
grep -qF "export PATH=\"$WORK/bin_nomod:\$PATH\" # added by webtile-scrape install.sh" "$WORK/out.log" \
  || fail "case (i) did not print the PATH line: $(cat "$WORK/out.log")"
grep -qF "claude [mcp] [add] [--scope] [user] [webtile-scrape] [--] [$WORK/bin_nomod/webtile-scrape] [mcp]" "$SETUP_CALLS" \
  || fail "case (i) did not register the absolute path: $(cat "$SETUP_CALLS")"

# Case (j): without a terminal and without a flag, install.sh cannot ask, so it prints the line and leaves the profile.
# setup prints its plan, runs no add, and says how to finish.
: > "$SETUP_CALLS"
env NO_SETUP=0 PATH="$SETUP_PATH" HOME="$SETUP_DIR/home_plain" SHELL=/bin/bash VERSION="$VER" BASE_URL="$BASE/release" \
  INSTALL_DIR="$WORK/bin_plain" sh "$INSTALL_SCRIPT" > "$WORK/out.log" 2>&1 || fail "case (j) install failed: $(cat "$WORK/out.log")"
grep -qF 'no terminal to ask on' "$WORK/out.log" || fail "case (j) did not say it cannot ask: $(cat "$WORK/out.log")"
[ ! -e "$SETUP_DIR/home_plain/.bashrc" ] || fail "case (j) changed the profile without a terminal"
grep -qF 'No terminal to answer on, so nothing was changed' "$WORK/out.log" \
  || fail "case (j) setup did not stop at the plan: $(cat "$WORK/out.log")"
if grep -qF '[add]' "$SETUP_CALLS"; then fail "case (j) setup ran an add without a terminal"; fi

# Case (k): the fish line uses fish_add_path, and --no-modify-path leaves config.fish alone.
env NO_SETUP=1 PATH="$SETUP_PATH" HOME="$SETUP_DIR/home_fish" SHELL=/usr/bin/fish VERSION="$VER" BASE_URL="$BASE/release" \
  INSTALL_DIR="$WORK/bin_fish" sh "$INSTALL_SCRIPT" --no-modify-path > "$WORK/out.log" 2>&1 \
  || fail "case (k) install failed: $(cat "$WORK/out.log")"
grep -qF "fish_add_path \"$WORK/bin_fish\" # added by webtile-scrape install.sh" "$WORK/out.log" \
  || fail "case (k) did not print the fish line: $(cat "$WORK/out.log")"
[ ! -e "$SETUP_DIR/home_fish/.config/fish/config.fish" ] || fail "case (k) wrote config.fish"

# Case (l): a failing setup command makes install.sh exit non-zero, after the binary is installed.
: > "$SETUP_CALLS"
if env NO_SETUP=0 PATH="$SETUP_PATH" HOME="$SETUP_DIR/home_plain" SHELL=/bin/sh SETUP_FAIL_ADD=1 VERSION="$VER" \
  BASE_URL="$BASE/release" INSTALL_DIR="$WORK/bin_fail" sh "$INSTALL_SCRIPT" --yes --harness claude > "$WORK/out.log" 2>&1; then
  fail "case (l) failing setup did not fail the install"
fi
[ -x "$WORK/bin_fail/webtile-scrape" ] || fail "case (l) binary missing after setup failure"
grep -qF 'refused on purpose' "$WORK/out.log" || fail "case (l) setup error output missing: $(cat "$WORK/out.log")"

# Case (m): the two PATH flags contradict each other and are refused before anything is installed.
if env NO_SETUP=1 VERSION="$VER" BASE_URL="$BASE/release" INSTALL_DIR="$WORK/bin_refused" \
  sh "$INSTALL_SCRIPT" --add-to-path --no-modify-path > "$WORK/out.log" 2>&1; then
  fail "case (m) contradicting PATH flags were accepted"
fi
grep -qF 'cannot be used together' "$WORK/out.log" || fail "case (m) missing contradiction error: $(cat "$WORK/out.log")"
[ ! -e "$WORK/bin_refused/webtile-scrape" ] || fail "case (m) installed before refusing the flags"

# Case (n): installing over a binary stops its auto-started daemon (the update takes effect on the next use) and
# leaves an explicitly started serve running with a note. A stub with the module marker stands in for the old binary.
mkdir -p "$WORK/upgrade_stub" "$WORK/bin_upgrade"
cat > "$WORK/upgrade_stub/main.go" <<'GOEOF'
package main

import (
	"os"
	"time"
)

var marker = "github.com/webtile-oss/scrape"

func main() {
	if len(os.Args) > 1 && os.Args[1] == "serve" {
		time.Sleep(30 * time.Second)
	}
	if len(os.Args) > 1 && os.Args[1] == "marker" {
		println(marker)
	}
}
GOEOF
CGO_ENABLED=0 go build -o "$WORK/bin_upgrade/webtile-scrape" "$WORK/upgrade_stub/main.go"
"$WORK/bin_upgrade/webtile-scrape" serve --auto-started --socket "$WORK/xdg-runtime/up.sock" --listen off >/dev/null 2>&1 &
AUTO_PID=$!
"$WORK/bin_upgrade/webtile-scrape" serve --listen 127.0.0.1:4298 >/dev/null 2>&1 &
EXPLICIT_PID=$!
UPGRADE_PIDS="$AUTO_PID $EXPLICIT_PID"
sleep 0.1
env NO_SETUP=1 VERSION="$VER" BASE_URL="$BASE/release" INSTALL_DIR="$WORK/bin_upgrade" sh "$INSTALL_SCRIPT" > "$WORK/out.log" 2>&1 \
  || fail "case (n) upgrade install failed: $(cat "$WORK/out.log")"
grep -qF 'stopped 1 running webtile-scrape daemon process(es) from the previous version' "$WORK/out.log" \
  || fail "case (n) missing stop notice: $(cat "$WORK/out.log")"
i=0
while [ "$i" -lt 20 ] && kill -0 "$AUTO_PID" 2>/dev/null; do
  sleep 0.05
  i=$((i + 1))
done
if kill -0 "$AUTO_PID" 2>/dev/null; then
  fail "case (n) install did not stop the auto-started daemon"
fi
kill -0 "$EXPLICIT_PID" 2>/dev/null || fail "case (n) install stopped an explicitly started serve"
grep -qF "note: an explicitly started \"webtile-scrape serve\" (pid $EXPLICIT_PID) still runs the previous version" "$WORK/out.log" \
  || fail "case (n) missing explicit-serve note: $(cat "$WORK/out.log")"

echo "install_test.sh: ALL CASES PASSED"
