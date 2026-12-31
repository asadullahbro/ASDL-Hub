package nodes

// AgentUpdateCommand is the job "Deploy agents" sends to every node. It replaces the program each agent
// service runs (/usr/local/bin/asdl-agent-<hub>; plain asdl-agent is a link to one of them) and leaves the
// restart to the agent, which does that itself once the job has succeeded.
const AgentUpdateCommand = `set -e
DIR="${ASDL_BIN_DIR:-/usr/local/bin}"
URL=https://github.com/asadullahbro/asdl-agent/releases/latest/download
SUDO=""; [ "$(id -u)" = 0 ] || SUDO=sudo

ARCH=$(uname -m)
if [ "$(uname -s)" = Darwin ]; then
    SUM="shasum -a 256"
    # uname says x86_64 to an Intel program on Apple Silicon
    [ "$(sysctl -n hw.optional.arm64 2>/dev/null)" = 1 ] && ARCH=arm64
    BINARY=asdl-agent-mac
    [ "$ARCH" = arm64 ] && BINARY=asdl-agent-arm64-mac
else
    SUM=sha256sum
    BINARY=asdl-agent-linux
    case "$ARCH" in aarch64|arm64) BINARY=asdl-agent-arm64-linux ;; esac
fi

NEW=$(mktemp)
trap 'rm -f "$NEW"' EXIT
echo "Downloading $BINARY..."
curl -fsSL "$URL/$BINARY" -o "$NEW"
EXPECTED=$(curl -fsSL "$URL/checksums.txt" | awk -v b="$BINARY" '$2 == b {print $1}')
ACTUAL=$($SUM "$NEW" | awk '{print $1}')
if [ -z "$EXPECTED" ] || [ "$EXPECTED" != "$ACTUAL" ]; then
    echo "Checksum mismatch: expected '$EXPECTED', got '$ACTUAL'"
    exit 1
fi
echo "Checksum verified"

replace() {
    $SUDO cp "$NEW" "$1.new"
    $SUDO chmod 755 "$1.new"
    $SUDO mv -f "$1.new" "$1"
    echo "Updated $1"
}
FOUND=no
for f in "$DIR"/asdl-agent-*; do
    case "$f" in *.new) continue ;; esac
    if [ -f "$f" ] && [ ! -L "$f" ]; then replace "$f"; FOUND=yes; fi
done
[ "$FOUND" = yes ] || replace "$DIR/asdl-agent"
echo "The agent restarts by itself now"
`
