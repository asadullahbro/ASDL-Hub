#!/bin/bash
# Installs the agent on this machine with the real installer, against a stand-in Hub, and checks it survives what
# a node goes through. For throwaway machines (.github/workflows/node.yml): it changes the system.
#   run.sh <agent binary>     REAL_DOCKER=1 uses the Docker that is running here instead of a stub
set -eu
cd "$(dirname "$0")/../.."
AGENT=$1 PORT=18080 W=$(mktemp -d /tmp/nodetest.XXXX)
SLUG=127-0-0-1-18080 IFACE=asdl-127-0-0-1- BIN=/usr/local/bin/asdl-agent-127-0-0-1-18080
chmod 755 "$W"
if [ "$(uname -s)" = Darwin ]; then
    MAC=1 INSTALL=bash CONF=/usr/local/etc/wireguard/$IFACE.conf ETC=/usr/local/etc/asdl/$SLUG
    UNIT=/Library/LaunchDaemons/website.asdl.agent.$SLUG.plist TUNIT=/Library/LaunchDaemons/website.asdl.tunnel.$SLUG.plist
    if [ "$(uname -m)" = arm64 ]; then NAME=asdl-agent-arm64-mac ARCH=arm64; else NAME=asdl-agent-mac ARCH=amd64; fi
    addresses() { ifconfig; }
    stop() { sudo launchctl bootout "system/website.asdl.$1.$SLUG"; sleep 3; }
    start() { until_ok 15 sudo launchctl bootstrap system "/Library/LaunchDaemons/website.asdl.$1.$SLUG.plist"; }
    logs() { sudo tail -40 "/var/log/asdl-$1-$SLUG.err"; }
else
    MAC="" INSTALL="sudo -E bash" CONF=/etc/wireguard/$IFACE.conf ETC=/etc/asdl/$SLUG
    UNIT=/etc/systemd/system/asdl-agent-$SLUG.service TUNIT=/etc/systemd/system/asdl-tunnel-$SLUG.service
    if [ "$(uname -m)" = aarch64 ]; then NAME=asdl-agent-arm64-linux ARCH=arm64; else NAME=asdl-agent-linux ARCH=amd64; fi
    addresses() { ip -4 addr show; }
    stop() { sudo systemctl stop "asdl-$1-$SLUG"; }
    start() { sudo systemctl start "asdl-$1-$SLUG"; }
    logs() { sudo journalctl -u "asdl-$1-$SLUG" -n 40 --no-pager; }
fi
pass() { echo "PASS  $*"; }
fail() {
    echo "FAIL  $*"
    for f in "$W"/*.log; do echo "--- $f"; tail -60 "$f" || true; done
    for s in tunnel agent; do echo "--- $s"; logs $s || true; done
    addresses | grep -B4 10.77 || true
    exit 1
}
until_ok() { local s=$1; shift; for _ in $(seq "$s"); do if "$@" &>/dev/null; then return 0; fi; sleep 1; done; return 1; }
beats() { cat "$W/heartbeats" 2>/dev/null | wc -l; }
more_beats() { [ "$(beats)" -gt "$1" ]; }
wait_beat() { local n; n=$(beats); until_ok 100 more_beats "$n"; }
has_ip() { addresses | grep "inet 10.77.0.2[ /]" >/dev/null; }
no_ip() { ! has_ip; }
tunnel_pid() { pgrep -f "asdl-agent-$SLUG tunnel run"; }
other_pid() { local p; p=$(tunnel_pid) && [ "$p" != "$1" ]; }
handshake() { sudo "$BIN" tunnel | grep "Last handshake:.*ago" >/dev/null; }

command -v jq >/dev/null || brew install jq # for this script only
mkdir -p "$W/release" "$W/jobs" "$W/forbidden"
(cd scripts/node-test/fakehub && go build -o "$W/fakehub" .)
"$W/fakehub" "$W" >"$W/fakehub.log" 2>&1 &
until_ok 15 curl -sf http://127.0.0.1:$PORT/ || fail "the stand-in Hub did not start"

# Tools a node must not need: using one ends the installer
for t in brew jq wg wg-quick wireguard-go; do
    printf '#!/bin/sh\necho "%s $*" >> %s/forbidden-calls\nexit 99\n' $t "$W" >"$W/forbidden/$t"
    chmod 755 "$W/forbidden/$t"
done
touch "$W/forbidden-calls"; chmod 666 "$W/forbidden-calls"
echo token >"$W/token"; echo y >"$W/yes"
sed -e "s|HUB_URL=\"%s\"|HUB_URL=\"http://127.0.0.1:$PORT\"\nPATH=$W/forbidden:\$PATH|" -e "/Re-enroll/s|</dev/tty|<$W/yes|" -e "s|</dev/tty|<$W/token|" \
    -e "s|https://github.com/asadullahbro/asdl-agent/releases/latest/download|http://127.0.0.1:$PORT/release|" \
    static/agent_install_script.sh >"$W/install.sh"
nothing_left() {
    local f
    for f in "$UNIT" "$TUNIT" "$BIN" "$ETC" "$CONF"; do if sudo test -e "$f"; then fail "$1 left $f"; fi; done
    if has_ip; then fail "$1 left the tunnel up"; fi
    if sudo sh -c 'ls /usr/local/bin/.asdl-agent.* "${TMPDIR:-/tmp}"/asdl-agent.*' 2>/dev/null; then fail "$1 left its download"; fi
}

# 1. Installs that fail
if $INSTALL "$W/install.sh" >"$W/install-1.log" 2>&1; then fail "an install without a download succeeded"; fi
nothing_left "an install without a download"
cp "$AGENT" "$W/release/$NAME"; chmod 755 "$W/release/$NAME"
echo wrong >"$W/token"
if $INSTALL "$W/install.sh" >"$W/install-2.log" 2>&1; then fail "a wrong token was accepted"; fi
grep "expired enrollment token" "$W/install-2.log" >/dev/null || fail "the installer doesn't say the token is wrong"
nothing_left "an install with a wrong token"
[ ! -e "$W/rollbacks" ] || fail "the Hub was asked to remove a node it never had"
echo token >"$W/token"
sed 's|^start_service$|false|' "$W/install.sh" >"$W/install-broken.sh"
if $INSTALL "$W/install-broken.sh" >"$W/install-3.log" 2>&1; then fail "the broken installer succeeded"; fi
grep node-1 "$W/rollbacks" >/dev/null || fail "the Hub was not told about the failed install"
nothing_left "an install that failed at the last step"
pass "installs that fail are undone, here and on the Hub"

# 2. The install, with a stub docker
if [ -z "${REAL_DOCKER:-}" ]; then
    DOCKER=/usr/local/bin/docker
    echo $ARCH >"$W/imagearch"
    printf '#!/bin/sh\necho "docker $*" >> %s/docker-calls\n[ "$1 $2" = "image inspect" ] && cat %s/imagearch\nexit 0\n' "$W" "$W" | sudo tee $DOCKER >/dev/null
    sudo chmod 755 $DOCKER
fi
$INSTALL "$W/install.sh" >"$W/install.log" 2>&1 || fail "the install failed"
until_ok 90 more_beats 0 || fail "no heartbeat after the install"
[ "$(ls -ln "$BIN" | awk '{print $1, $3}' | tr -d @+.)" = "-rwxr-xr-x 0" ] || fail "the agent's program is not root's alone: $(ls -ln "$BIN")"
[ ! -s "$W/forbidden-calls" ] || fail "the installer used $(cat "$W/forbidden-calls")"
pass "installed without Homebrew, jq or WireGuard's tools; heartbeats arrive"

BEAT=$(tail -1 "$W/heartbeats")
[ "$(echo "$BEAT" | jq -r .architecture)" = $ARCH ] || fail "wrong architecture in $BEAT"
echo "$BEAT" | jq -e '.ping_latency < 900' >/dev/null || fail "ping to the Hub fails: $(echo "$BEAT" | jq .ping_latency)"
echo "$BEAT" | jq -e '.memory_total > 0 and .disk_total > 0 and .uptime > 0' >/dev/null || fail "missing numbers in $BEAT"
jq -e --arg a $ARCH '.arch == $a and .cpu > 0 and .memory_total > 0 and .disk_total > 0 and .hostname != ""' <(tail -1 "$W/enrolled") >/dev/null || fail "enrolled with $(tail -1 "$W/enrolled")"
handshake || fail "asdl-agent tunnel shows no handshake"
sudo "$BIN" tunnel
if [ -n "${EXPECT_TUNNEL:-}" ]; then logs tunnel | grep "$EXPECT_TUNNEL" >/dev/null || fail "the tunnel doesn't run on $EXPECT_TUNNEL"; fi
pass "it reports $ARCH, a working ping and the machine's numbers"

# 3. A deploy finds docker and gives it a folder it can see
result() { [ -f "$W/results" ] && jq -e --arg id "$1" 'select(.job_id == $id)' "$W/results" >/dev/null; }
job() { jq -n --arg id "$1" --arg c "$2" '{id: $id, type: "deploy", status: "running", command: $c}' >"$W/new-job"; mv "$W/new-job" "$W/jobs/$1"; until_ok 240 result "$1" || fail "job $1 never finished"; jq -c --arg id "$1" 'select(.job_id == $id)' "$W/results"; }
R=$(job deploy-1 'set -e
mkdir -p /var/lib/asdl/plugins/t; echo hello-node > /var/lib/asdl/plugins/t/f
docker pull alpine:3
docker run --rm -v /var/lib/asdl/plugins/t:/d:ro alpine:3 cat /d/f')
[ "$(echo "$R" | jq -r .status)" = completed ] || fail "the deploy failed: $R"
if [ -n "${REAL_DOCKER:-}" ]; then
    echo "$R" | jq -r .logs | grep -x hello-node >/dev/null || fail "the container did not see the file: $R"
    # A plugin's data folder: the job makes it as root, Redis writes to it as a user of its own
    R=$(job redis-1 'set -e
D=/var/lib/asdl/plugins/t/redis/data; mkdir -p $D
docker run -d --name redis1 -v $D:/data redis:7-alpine redis-server --appendonly yes
sleep 4; docker exec redis1 redis-cli set k kept-here; docker exec redis1 redis-cli save
docker rm -f redis1
docker run -d --name redis2 -v $D:/data redis:7-alpine redis-server --appendonly yes
sleep 4; docker exec redis2 redis-cli get k; docker rm -f redis2')
    [ "$(echo "$R" | jq -r .status)" = completed ] && echo "$R" | jq -r .logs | grep -x kept-here >/dev/null || fail "Redis could not keep its data: $R"
else
    SEEN=/var/lib/asdl; if [ -n "$MAC" ]; then SEEN=/Users/Shared/asdl; fi
    grep -- "-v $SEEN/plugins/t:/d:ro" "$W/docker-calls" >/dev/null || fail "docker got the wrong folder: $(cat "$W/docker-calls")"
    echo s390x >"$W/imagearch"
    R=$(job deploy-2 'set -e
docker pull alpine:3')
    echo "$R" | grep arch_mismatch >/dev/null || fail "an image for another processor was accepted: $R"
fi
pass "a deploy works, and sees its files"

# 4. The tunnel
P=$(tunnel_pid); sudo kill -9 "$P"
until_ok 30 other_pid "$P" && until_ok 30 has_ip && wait_beat || fail "a tunnel that crashed stayed down"
pass "a tunnel that crashes comes back"
if [ -n "$MAC" ]; then I=$(sudo "$BIN" tunnel | awk '/Interface/{print $2}'); sudo ifconfig "$I" inet 10.77.0.2 -alias; else sudo ip addr del 10.77.0.2/24 dev $IFACE; fi
until_ok 5 no_ip || true; until_ok 30 has_ip && wait_beat || fail "an address that went missing stayed away"
pass "an address that goes missing comes back"
P=$(tunnel_pid); stop agent
has_ip && [ "$(tunnel_pid)" = "$P" ] || fail "stopping the agent touched the tunnel"
stop tunnel; no_ip || fail "stopping the tunnel left its address"
start tunnel; start agent; wait_beat || fail "no heartbeat after a restart of everything"
pass "the agent and the tunnel stop and start on their own"
echo localhost:51999 >"$W/endpoint"
until_ok 100 sudo grep "Endpoint = localhost:51999" "$CONF" || fail "the Hub's new address was not saved"
rm "$W/endpoint"; wait_beat && handshake || fail "the tunnel broke when the Hub's address changed"
pass "it follows the Hub to a new address"
P=$(tunnel_pid); sudo sed -i.bak 's/"version":"[^"]*"/"version":"old"/' /var/run/asdl-tunnel/$IFACE.json; stop agent; start agent
until_ok 60 other_pid "$P" && wait_beat || fail "a tunnel with an old WireGuard was not restarted"
P=$(tunnel_pid); stop agent; start agent; wait_beat; [ "$(tunnel_pid)" = "$P" ] || fail "an up-to-date tunnel was restarted"
pass "an agent update restarts the tunnel only when its WireGuard is new"

# 5. Nodes from before: their tunnel runs under wg-quick
if [ -z "$MAC" ] && [ -n "${WG_QUICK:-}" ]; then
    sudo apt-get install -y -qq wireguard-tools >"$W/apt.log" 2>&1
    stop agent; stop tunnel; sudo systemctl disable "asdl-tunnel-$SLUG" 2>/dev/null; sudo mv "$TUNIT" "$W/"
    sudo systemctl daemon-reload; sudo systemctl enable --now "wg-quick@$IFACE" || fail "wg-quick did not start"
    start agent; wait_beat && handshake || fail "the agent doesn't work with a wg-quick tunnel"
    echo 127.0.0.1:51999 >"$W/endpoint"
    until_ok 100 sudo grep "Endpoint = 127.0.0.1:51999" "$CONF" || fail "wg-quick: the Hub's new address was not saved"
    rm "$W/endpoint"; wait_beat || fail "wg-quick: the tunnel broke when the Hub's address changed"
    pass "a node with a wg-quick tunnel works as before"
fi
KEY=$(jq -r .wireguard_public_key <(tail -1 "$W/enrolled"))
$INSTALL "$W/install.sh" >"$W/reinstall.log" 2>&1 || fail "installing again failed"
[ "$(jq -r .wireguard_public_key <(tail -1 "$W/enrolled"))" != "$KEY" ] && wait_beat && handshake || fail "no heartbeat after installing again"
if [ -z "$MAC" ] && systemctl is-enabled "wg-quick@$IFACE" >/dev/null 2>&1; then fail "wg-quick is still enabled"; fi
pass "installing again replaces the node's tunnel"

# 6. The command line
asdl-agent status >"$W/status.log" 2>&1 || fail "asdl-agent status"
sudo "$BIN" service logs -n 5 | grep . >/dev/null || fail "asdl-agent service logs is empty"
sudo "$BIN" doctor | tee "$W/doctor.log" || true
grep "WireGuard tunnel is up" "$W/doctor.log" >/dev/null || fail "doctor doesn't see the tunnel"
pass "asdl-agent works on the command line"
echo "All node checks passed on $(uname -sm)"
