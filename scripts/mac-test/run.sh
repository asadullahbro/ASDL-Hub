#!/bin/bash
# Installs the agent on this Mac with the real installer, against a stand-in Hub, and checks it survives
# what a Mac does to it. Meant for a throwaway machine (.github/workflows/mac.yml): it changes the system.
#   run.sh <agent binary>     REAL_DOCKER=1 uses the Docker that is running here instead of a stub
set -eu
cd "$(dirname "$0")/../.."
AGENT=$1 PORT=18080 W=$(mktemp -d /tmp/mactest.XXXX)
export PATH="/opt/homebrew/bin:/usr/local/bin:$PATH"
SLUG=127-0-0-1-18080
SLUG=$(echo "$SLUG" | cut -c1-15); LABEL=website.asdl.agent.$SLUG
PLIST=/Library/LaunchDaemons/$LABEL.plist BIN=/usr/local/bin/asdl-agent-$SLUG
pass() { echo "PASS  $*"; }
fail() {
    echo "FAIL  $*"
    for f in "$W"/*.log /var/log/asdl-agent-*.err; do echo "--- $f"; sudo tail -40 "$f" || true; done
    sudo wg show || true; ifconfig | grep -B4 10.77 || true
    exit 1
}
until_ok() { local s=$1; shift; for _ in $(seq "$s"); do if "$@" &>/dev/null; then return 0; fi; sleep 1; done; return 1; }
beats() { cat "$W/heartbeats" 2>/dev/null | wc -l; }
more_beats() { [ "$(beats)" -gt "$1" ]; }
has_ip() { ifconfig | grep -q "inet 10.77.0.2 "; }

ls /opt/homebrew/bin/wg-quick /usr/local/bin/wg-quick 2>/dev/null || brew install wireguard-tools
command -v jq >/dev/null || brew install jq
mkdir -p "$W/release" "$W/jobs"

# The Hub's end of the tunnel
KEY=$(wg genkey)
sudo mkdir -p /etc/wireguard
printf '[Interface]\nPrivateKey = %s\nAddress = 10.77.0.1/32\nListenPort = 51999\nTable = off\n' "$KEY" | sudo tee /etc/wireguard/hubsim.conf >/dev/null
sudo env PATH="$PATH" wg-quick up /etc/wireguard/hubsim.conf >"$W/hubsim.log" 2>&1 || fail "the test's own tunnel did not start"
sudo env PATH="$PATH" python3 scripts/mac-test/fakehub.py "$W" $PORT "$(echo "$KEY" | wg pubkey)" "$(sudo cat /var/run/wireguard/hubsim.name)" >"$W/fakehub.log" 2>&1 &
until_ok 15 curl -sf http://127.0.0.1:$PORT/health || fail "the stand-in Hub did not start"

echo token >"$W/token"
sed -e "s|HUB_URL=\"%s\"|HUB_URL=\"http://127.0.0.1:$PORT\"|" -e "s|</dev/tty|<$W/token|" \
    -e "s|https://github.com/asadullahbro/asdl-agent/releases/latest/download|http://127.0.0.1:$PORT/release|" \
    static/agent_install_script.sh >"$W/install.sh"

# 1. An install that fails halfway cleans up after itself
if bash "$W/install.sh" >"$W/install-fails.log" 2>&1; then fail "an install without a download succeeded"; fi
grep -q node-1 "$W/rollbacks" 2>/dev/null || fail "the Hub was not told about the failed install"
for f in "$PLIST" "$BIN" /usr/local/etc/asdl/$SLUG; do if sudo test -e "$f"; then fail "the failed install left $f"; fi; done
pass "a failed install is undone, here and on the Hub"

# 2. The install, with a stub docker only where Homebrew would put it
if [ "$(uname -m)" = arm64 ]; then NAME=asdl-agent-arm64-mac ARCH=arm64; else NAME=asdl-agent-mac ARCH=amd64; fi
cp "$AGENT" "$W/release/$NAME"
if [ -z "${REAL_DOCKER:-}" ]; then
    DOCKER=$(brew --prefix)/bin/docker
    echo $ARCH >"$W/imagearch"; chmod 755 "$W"
    printf '#!/bin/sh\necho "docker $*" >> %s/docker-calls\n[ "$1 $2" = "image inspect" ] && cat %s/imagearch\nexit 0\n' "$W" "$W" | sudo tee "$DOCKER" >/dev/null
    sudo chmod 755 "$DOCKER"
fi
bash "$W/install.sh" >"$W/install.log" 2>&1 || { cat "$W/install.log"; fail "the install failed"; }
until_ok 90 more_beats 0 || fail "no heartbeat after the install"
[ "$(stat -f '%Su %Lp' "$BIN")" = "root 755" ] || fail "the agent's program is not root's alone: $(stat -f '%Su %Lp' "$BIN")"
pass "installed; heartbeats arrive"

BEAT=$(tail -1 "$W/heartbeats")
[ "$(echo "$BEAT" | jq -r .architecture)" = $ARCH ] || fail "wrong architecture in $BEAT"
echo "$BEAT" | jq -e '.ping_latency < 900' >/dev/null || fail "ping to the Hub fails: $(echo "$BEAT" | jq .ping_latency)"
echo "$BEAT" | jq -e '.memory_total > 0 and .disk_total > 0 and .uptime > 0' >/dev/null || fail "missing numbers in $BEAT"
pass "it reports $ARCH, a working ping and the machine's numbers"

# 3. A deploy finds docker and gives it a folder it can see
result() { [ -f "$W/results" ] && jq -e --arg id "$1" 'select(.job_id == $id)' "$W/results" >/dev/null; }
job() { jq -n --arg id "$1" --arg c "$2" '{id: $id, type: "deploy", status: "running", command: $c}' >"$W/new-job"; mv "$W/new-job" "$W/jobs/$1"; until_ok 180 result "$1" || fail "job $1 never finished"; jq -c --arg id "$1" 'select(.job_id == $id)' "$W/results"; }
R=$(job deploy-1 'set -e
mkdir -p /var/lib/asdl/plugins/t; echo hello-mac > /var/lib/asdl/plugins/t/f
docker pull alpine:3
docker run --rm -v /var/lib/asdl/plugins/t:/d:ro alpine:3 cat /d/f')
[ "$(echo "$R" | jq -r .status)" = completed ] || fail "the deploy failed: $R"
if [ -n "${REAL_DOCKER:-}" ]; then
    echo "$R" | grep -q hello-mac || fail "the container did not see the file: $R"
else
    grep -q -- "-v /Users/Shared/asdl/plugins/t:/d:ro" "$W/docker-calls" || fail "docker got the wrong folder: $(cat "$W/docker-calls")"
    echo s390x >"$W/imagearch"
    R=$(job deploy-2 'set -e
docker pull alpine:3')
    echo "$R" | grep -q arch_mismatch || fail "an image for another processor was accepted: $R"
fi
pass "a deploy works, and sees its files"

# 4. The tunnel comes back by itself: while the agent runs, and after a reboot
CONF=$(ls /usr/local/etc/wireguard/asdl-*.conf)
sudo env PATH="$PATH" wg-quick down "$CONF" >/dev/null 2>&1; if has_ip; then fail "the tunnel is still up"; fi
until_ok 90 has_ip || fail "a tunnel that went down stayed down"
pass "a tunnel that goes down comes back"
sudo launchctl bootout "system/$LABEL"; sleep 3
has_ip || fail "stopping the agent took the tunnel with it"
sudo env PATH="$PATH" wg-quick down "$CONF" >/dev/null 2>&1; if has_ip; then fail "the tunnel is still up"; fi
N=$(beats); until_ok 10 sudo launchctl bootstrap system "$PLIST" || fail "launchd did not start the agent"
until_ok 90 more_beats "$N" || fail "no heartbeat after a restart of everything"
until_ok 60 sh -c "sudo wg show all latest-handshakes | awk '\$3 > 0' | grep -q ." || fail "no WireGuard handshake"
pass "after a reboot the agent brings the tunnel back"

# 5. The command line
/usr/local/bin/asdl-agent status >"$W/status.log" 2>&1 || fail "asdl-agent status"
sudo /usr/local/bin/asdl-agent service logs -n 5 | grep -q . || fail "asdl-agent service logs is empty"
sudo /usr/local/bin/asdl-agent doctor || true
pass "asdl-agent works on the command line"
echo "All Mac checks passed on $(sw_vers -productVersion) ($(uname -m))"
