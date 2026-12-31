#!/bin/bash
        
set -e

HUB_URL="%s"

# Derive a short slug from the hub URL for namespacing
# e.g. https://hub.asdl.online -> hub-asdl-website
HUB_SLUG=$(echo "$HUB_URL" | sed 's|^[a-zA-Z]*://||' | sed 's|/.*||' | sed 's|[^a-zA-Z0-9]|-|g' | tr '[:upper:]' '[:lower:]' | sed 's|-*$||' | cut -c1-15)

AGENT_BIN="/usr/local/bin/asdl-agent-${HUB_SLUG}"
AGENT_SERVICE="asdl-agent-${HUB_SLUG}"
TUNNEL_SERVICE="asdl-tunnel-${HUB_SLUG}"
WG_IFACE="asdl-$(echo "$HUB_URL" | sed 's|^[a-zA-Z]*://||' | sed 's|/.*||' | sed 's|[^a-zA-Z0-9]|-|g' | tr '[:upper:]' '[:lower:]' | sed 's|-*$||' | cut -c1-10)"

echo "╔══════════════════════════════════════╗"
echo "║        ASDL Hub Node Enrollment      ║"
echo "╚══════════════════════════════════════╝"
echo ""
echo "   Hub:  $HUB_URL"
echo "   Slug: $HUB_SLUG"
echo ""
# ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
# Rollback on failure
# ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
ROLLBACK_DONE=0
rollback() {
    [ "$ROLLBACK_DONE" -eq 1 ] && return
    ROLLBACK_DONE=1

    echo ""
    echo "Installation failed — rolling back..."

    # Tell the hub to clean up if we got far enough to enroll
    if [ -n "${NODE_ID:-}" ] && [ "$NODE_ID" != "null" ]; then
        echo "   Notifying hub to remove node record..."
        curl -fsSL -X DELETE "${HUB_URL}/api/v1/enrollment/rollback/${NODE_ID}" \
            -H "X-Enrollment-Token: ${ENROLLMENT_TOKEN:-}" \
            2>/dev/null || true
    fi

    case "$OS" in
        linux)
            systemctl stop "$AGENT_SERVICE" 2>/dev/null || true
            systemctl disable "$AGENT_SERVICE" 2>/dev/null || true
            rm -f "/etc/systemd/system/${AGENT_SERVICE}.service"
            systemctl disable --now "$TUNNEL_SERVICE" 2>/dev/null || true
            rm -f "/etc/systemd/system/${TUNNEL_SERVICE}.service"
            systemctl daemon-reload 2>/dev/null || true
            rm -f "/etc/wireguard/${WG_IFACE}.conf"

            rm -f "$AGENT_BIN"
            rm -rf "/etc/asdl/${HUB_SLUG}"
            ;;
        darwin)
            PLIST_LABEL="website.asdl.agent.${HUB_SLUG}"
            PLIST_PATH="/Library/LaunchDaemons/${PLIST_LABEL}.plist"
            sudo launchctl bootout "system/${PLIST_LABEL}" 2>/dev/null || true
            sudo rm -f "$PLIST_PATH"
            sudo launchctl bootout "system/website.asdl.tunnel.${HUB_SLUG}" 2>/dev/null || true
            sudo rm -f "/Library/LaunchDaemons/website.asdl.tunnel.${HUB_SLUG}.plist"
            sudo rm -f "/usr/local/etc/wireguard/${WG_IFACE}.conf"

            sudo rm -f "$AGENT_BIN"
            sudo rm -rf "/usr/local/etc/asdl/${HUB_SLUG}"
            ;;
    esac

    echo "Rollback completed."
    echo ""
}

# ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
# STEP 1: Detect OS
# ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
detect_os() {
    OS=$(uname -s | tr '[:upper:]' '[:lower:]')
    ARCH=$(uname -m)

    if [ "$ARCH" = "x86_64" ]; then ARCH="amd64"; fi
    if [ "$ARCH" = "aarch64" ]; then ARCH="arm64"; fi

    if [ "$OS" = "darwin" ]; then
        # An Intel shell on Apple Silicon says x86_64
        if [ "$(sysctl -n hw.optional.arm64 2>/dev/null)" = "1" ]; then ARCH="arm64"; fi
        export PATH="$PATH:/opt/homebrew/bin:/usr/local/bin" # where docker may be
    fi

    HOSTNAME=$(hostname)

    case "$OS" in
        linux)
            SSH_USER=$(logname 2>/dev/null \
                || echo "$SUDO_USER" \
                || echo "$USER" \
                || whoami)
            ;;
        darwin)
            if [ "$(id -u)" -ne 0 ]; then
                SSH_USER=$(id -un)
            elif SSH_USER=$(logname 2>/dev/null) && [ -n "$SSH_USER" ]; then
                :
            elif SSH_USER=$(stat -f '%Su' /dev/console 2>/dev/null) && [ -n "$SSH_USER" ]; then
                :
            elif [ -n "$SUDO_USER" ]; then
                SSH_USER="$SUDO_USER"
            elif [ -n "$USER" ]; then
                SSH_USER="$USER"
            else
                SSH_USER=$(whoami)
            fi
            ;;
        *)
            echo "Unsupported OS: $OS"
            echo "   Supported: linux, darwin (macOS)"
            exit 1
            ;;
    esac

    if [ -z "$SSH_USER" ] || [ "$SSH_USER" = "root" ]; then
        echo "Could not determine the actual user. Do not run as root."
        exit 1
    fi

    echo "Detected:"
    echo "   OS:       $OS"
    echo "   Arch:     $ARCH"
    echo "   Hostname: $HOSTNAME"
    echo "   User:     $SSH_USER"
}

# ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
# STEP 2: Check privileges
# ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
check_privileges() {
    case "$OS" in
        linux)
            if [ "$EUID" -ne 0 ]; then
                echo "Please run as root (sudo bash)"
                exit 1
            fi
            ;;
        darwin)
            if [ "$EUID" -eq 0 ]; then
                echo "Do not run as root on macOS. Run without sudo:"
                echo "   curl -fsSL ${HUB_URL}/install | bash"
                exit 1
            fi
            if ! sudo -v 2>/dev/null; then
                echo "This script requires sudo access on macOS."
                exit 1
            fi
            ;;
    esac
}

# ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
# STEP 3: Check for existing agent for this hub
# ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
check_existing_agent() {
    if [ -f "$AGENT_BIN" ] || systemctl is-active --quiet "$AGENT_SERVICE" 2>/dev/null; then
        echo ""
        echo " This node is already enrolled with $HUB_URL"
        echo ""
        read -r -p "   Re-enroll? This will replace the existing agent. [y/N]: " confirm </dev/tty
        if [ "$confirm" != "y" ] && [ "$confirm" != "Y" ]; then
            echo "Aborted."
            exit 0
        fi
        # Stop existing before re-enrolling
        case "$OS" in
            linux)
                systemctl stop "$AGENT_SERVICE" 2>/dev/null || true
                ;;
            darwin)
                sudo launchctl bootout "system/website.asdl.agent.${HUB_SLUG}" 2>/dev/null || true
                ;;
        esac
    fi
}

# ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
# STEP 4: Collect enrollment info
# ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
collect_info() {
    read -r -p "Enter enrollment token: " ENROLLMENT_TOKEN </dev/tty
    # Strip whitespace and stray carriage returns picked up when pasting
    ENROLLMENT_TOKEN=$(printf '%s' "$ENROLLMENT_TOKEN" | tr -d '[:space:]')
    if [ -z "$ENROLLMENT_TOKEN" ]; then
        echo "No enrollment token entered."
        exit 1
    fi

    echo ""
    echo "Enrollment info:"
    echo "   Token: [hidden]"
    echo "   Hub URL: $HUB_URL"
}

# ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
# STEP 5: Install dependencies
# ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
install_dependencies() {
    echo ""
    echo "Installing dependencies..."

    case "$OS" in
        linux)
            # WireGuard is in the kernel or the agent. Only the Hub's terminal needs something: an SSH server.
            if ! command -v sshd &>/dev/null && ! [ -x /usr/sbin/sshd ]; then
                if command -v apt-get &>/dev/null; then
                    apt-get update -qq && apt-get install -y -qq openssh-server || true
                elif command -v dnf &>/dev/null; then
                    dnf install -y -q openssh-server || true
                elif command -v yum &>/dev/null; then
                    yum install -y -q openssh-server || true
                else
                    echo "   Install an SSH server to use the Hub's terminal on this node"
                fi
            fi
            if ! command -v ip &>/dev/null; then
                echo "The ip command is missing. Install iproute2 (or iproute) and try again."
                exit 1
            fi
            ;;
        darwin)
            if ! docker info &>/dev/null && ! [ -d /Applications/Docker.app ] && ! command -v docker &>/dev/null; then
                echo "   Docker isn't installed. This Mac can join, but runs no apps until it is: https://docs.docker.com/desktop/"
            fi
            ;;
    esac

    enable_ssh_server
    echo "Dependencies installed"
}

# The Hub's web terminal reaches the node over SSH on its VPN address, with
# the key added below. Desktop installs (Ubuntu desktop, macOS) don't run
# an SSH server by default.
enable_ssh_server() {
    case "$OS" in
        linux)
            # Ubuntu/Debian call it ssh (socket-activated on newer Ubuntu), Fedora/RHEL sshd
            systemctl enable --now ssh.socket 2>/dev/null \
                || systemctl enable --now ssh 2>/dev/null \
                || systemctl enable --now sshd 2>/dev/null \
                || echo "   Could not start the SSH server; the Hub's terminal won't open until it runs"
            ;;
        darwin)
            if ! sudo systemsetup -getremotelogin 2>/dev/null | grep -q ": On"; then
                sudo systemsetup -f -setremotelogin on >/dev/null 2>&1 \
                    || echo "   Turn on Remote Login (System Settings → General → Sharing) for the Hub's terminal"
            fi
            ;;
    esac
}

# ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
# STEP 6: Download the agent
# ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
# It isn't put in its place until the Hub has accepted this node: a mistyped
# token must not touch an agent that is already here.
NEW_AGENT=""
download_agent() {
    echo ""
    echo "Downloading ASDL agent..."

    case "$OS" in
        linux)
            BINARY="asdl-agent-linux"
            if [ "$ARCH" = "arm64" ]; then BINARY="asdl-agent-arm64-linux"; fi
            mkdir -p /usr/local/bin
            NEW_AGENT=$(mktemp /usr/local/bin/.asdl-agent.XXXXXX) # programs may not be allowed to run from /tmp
            ;;
        darwin)
            BINARY="asdl-agent-mac"
            if [ "$ARCH" = "arm64" ]; then BINARY="asdl-agent-arm64-mac"; fi
            NEW_AGENT=$(mktemp "${TMPDIR:-/tmp}/asdl-agent.XXXXXX")
            ;;
    esac
    curl -fsSL "https://github.com/asadullahbro/asdl-agent/releases/latest/download/${BINARY}" -o "$NEW_AGENT"
    chmod 755 "$NEW_AGENT"
    echo "Downloaded $("$NEW_AGENT" version)"
}

install_agent() {
    case "$OS" in
        linux)
            mv -f "$NEW_AGENT" "$AGENT_BIN"
            ;;
        darwin)
            # It runs as root, so nobody else may be able to change it. A new file each time: macOS
            # stops a program whose file is written over.
            sudo mkdir -p /usr/local/bin
            sudo install -o root -g wheel -m 755 "$NEW_AGENT" "${AGENT_BIN}.new"
            sudo mv -f "${AGENT_BIN}.new" "$AGENT_BIN"
            rm -f "$NEW_AGENT"
            ;;
    esac
    NEW_AGENT=""
    echo "Agent installed in $AGENT_BIN"
}

# Runs when the script ends early, whatever the reason
clean_up() {
    if [ -n "$NEW_AGENT" ]; then rm -f "$NEW_AGENT"; fi
    if [ -n "${NODE_ID:-}" ]; then rollback; fi
}

# ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
# STEP 7: Enroll with the Hub
# ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
# The agent makes the WireGuard key, tells the Hub about this machine and prints
# the Hub's answer as NODE_ID='...' and so on
enroll_with_hub() {
    echo ""
    echo "Enrolling with hub..."
    ENROLLED=$(printf '%s' "$ENROLLMENT_TOKEN" | "$NEW_AGENT" enroll --hub-url "$HUB_URL" --hostname "$HOSTNAME" --ssh-user "$SSH_USER")
    eval "$ENROLLED"
    unset ENROLLED

    echo "Enrolled!"
    echo "   Assigned IP: $ASSIGNED_IP"
}

# ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
# STEP 8: Add SSH key
# ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
add_ssh_key() {
    if [ -n "$SSH_PUBLIC_KEY" ] && [ "$SSH_PUBLIC_KEY" != "null" ]; then
        echo ""
        echo "Adding SSH key for terminal access..."
        SSH_HOME=$(eval echo "~${SSH_USER}")
        mkdir -p "${SSH_HOME}/.ssh"
        echo "$SSH_PUBLIC_KEY" >> "${SSH_HOME}/.ssh/authorized_keys"
        chmod 700 "${SSH_HOME}/.ssh"
        chmod 600 "${SSH_HOME}/.ssh/authorized_keys"
        chown -R "${SSH_USER}:${SSH_USER}" "${SSH_HOME}/.ssh" 2>/dev/null || true
        echo "SSH key added for user: $SSH_USER"
    fi
}

# ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
# STEP 9: Find a free port for the dashboard
# ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
find_dashboard_port() {
    echo ""
    echo "Finding a free port for the agent dashboard..."

    DASHBOARD_PORT=""
    for port in 8081 8082 8083 8084 8085 8086 8087 8088 8089 8090; do
        if [ "$OS" = "darwin" ]; then
            USED=$(sudo lsof -nP -iTCP:"${port}" -sTCP:LISTEN 2>/dev/null || true)
        else
            USED=$(ss -tlnp 2>/dev/null | grep ":${port} " || true)
        fi
        if [ -z "$USED" ]; then
            DASHBOARD_PORT=$port
            break
        fi
    done

    if [ -z "$DASHBOARD_PORT" ]; then
        echo "   Could not find a free port in range 8081-8090, defaulting to 8099"
        DASHBOARD_PORT=8099
    fi

    echo "   Dashboard port: $DASHBOARD_PORT"
}
# ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
# STEP 10: Save agent config
# ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
save_agent_config() {
    echo ""
    echo "Saving agent configuration..."

    case "$OS" in
        linux)
            mkdir -p "/etc/asdl/${HUB_SLUG}"
            cat > "/etc/asdl/${HUB_SLUG}/agent.conf" << EOF
hub_url: http://${HUB_VPN_IP}:${HUB_PORT}
vpn_ip: ${ASSIGNED_IP}
enrolled: true
interval: 30s
work_dir: /tmp/asdl-${HUB_SLUG}
max_jobs: 5
dashboard:
  port: ${DASHBOARD_PORT}
EOF
            chmod 600 "/etc/asdl/${HUB_SLUG}/agent.conf"
            ;;
        darwin)
            sudo mkdir -p "/usr/local/etc/asdl/${HUB_SLUG}"
            sudo tee "/usr/local/etc/asdl/${HUB_SLUG}/agent.conf" > /dev/null << EOF
hub_url: http://${HUB_VPN_IP}:${HUB_PORT}
vpn_ip: ${ASSIGNED_IP}
enrolled: true
interval: 30s
work_dir: /tmp/asdl-${HUB_SLUG}
max_jobs: 5
dashboard:
  port: ${DASHBOARD_PORT}
EOF
            sudo chmod 600 "/usr/local/etc/asdl/${HUB_SLUG}/agent.conf"
            ;;
    esac

    echo "Agent config saved"
}

# ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
# STEP 11: Install service (systemd / launchd)
# ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
install_service() {
    echo ""
    echo "Installing service..."

    case "$OS" in
        linux)
            cat > "/etc/systemd/system/${AGENT_SERVICE}.service" << EOF
[Unit]
Description=ASDL Agent (${HUB_SLUG})
After=network.target ${TUNNEL_SERVICE}.service
Wants=${TUNNEL_SERVICE}.service

[Service]
Type=simple
ExecStart=${AGENT_BIN} -config /etc/asdl/${HUB_SLUG}/agent.conf
Restart=always
RestartSec=10
User=root

[Install]
WantedBy=multi-user.target
EOF
            systemctl daemon-reload
            ;;
        darwin)
            PLIST_LABEL="website.asdl.agent.${HUB_SLUG}"
            PLIST_PATH="/Library/LaunchDaemons/${PLIST_LABEL}.plist"
            sudo tee "$PLIST_PATH" > /dev/null << EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN"
  "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>Label</key>
    <string>${PLIST_LABEL}</string>

    <key>ProgramArguments</key>
    <array>
        <string>${AGENT_BIN}</string>
        <string>-config</string>
        <string>/usr/local/etc/asdl/${HUB_SLUG}/agent.conf</string>
    </array>

    <key>RunAtLoad</key>
    <true/>
    <key>KeepAlive</key>
    <true/>
    <key>StandardOutPath</key>
    <string>/var/log/asdl-agent-${HUB_SLUG}.log</string>
    <key>StandardErrorPath</key>
    <string>/var/log/asdl-agent-${HUB_SLUG}.err</string>
</dict>
</plist>
EOF
            sudo chown root:wheel "$PLIST_PATH"
            sudo chmod 644 "$PLIST_PATH"
            ;;
    esac

    echo "Service installed: $AGENT_SERVICE"
}

# ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
# STEP 12: Write WireGuard config
# ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
write_wireguard_config() {
    echo ""
    echo "Writing WireGuard configuration..."

    case "$OS" in
        linux)
            mkdir -p /etc/wireguard
            cat > "/etc/wireguard/${WG_IFACE}.conf" << EOF
[Interface]
PrivateKey = ${WG_PRIVATE_KEY}
Address = ${ASSIGNED_IP}/24

[Peer]
PublicKey = ${HUB_WG_PUBKEY}
Endpoint = ${HUB_WG_ENDPOINT}
AllowedIPs = ${WG_NETWORK}
PersistentKeepalive = 25
EOF
            chmod 600 "/etc/wireguard/${WG_IFACE}.conf"
            ;;
        darwin)
            sudo mkdir -p /usr/local/etc/wireguard
            sudo tee "/usr/local/etc/wireguard/${WG_IFACE}.conf" > /dev/null << EOF
[Interface]
PrivateKey = ${WG_PRIVATE_KEY}
Address = ${ASSIGNED_IP}/24

[Peer]
PublicKey = ${HUB_WG_PUBKEY}
Endpoint = ${HUB_WG_ENDPOINT}
AllowedIPs = ${WG_NETWORK}
PersistentKeepalive = 25
EOF
            sudo chmod 600 "/usr/local/etc/wireguard/${WG_IFACE}.conf"
            ;;
    esac

    echo "WireGuard config saved: ${WG_IFACE}"
}

# ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
# STEP 13: Bring up WireGuard
# ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
# The tunnel is a service of its own, so that updating or restarting the agent
# doesn't cut off the apps here.
start_wireguard() {
    echo ""
    echo "Starting WireGuard..."

    case "$OS" in
        linux)
            # Earlier installs ran it with wg-quick
            systemctl disable --now "wg-quick@${WG_IFACE}" 2>/dev/null || true
            cat > "/etc/systemd/system/${TUNNEL_SERVICE}.service" << EOF
[Unit]
Description=ASDL tunnel to the Hub (${HUB_SLUG})
After=network-online.target
Wants=network-online.target
StartLimitIntervalSec=0

[Service]
Type=simple
ExecStart=${AGENT_BIN} tunnel run /etc/wireguard/${WG_IFACE}.conf
Restart=always
RestartSec=2
User=root

[Install]
WantedBy=multi-user.target
EOF
            systemctl daemon-reload
            systemctl enable "$TUNNEL_SERVICE"
            systemctl restart "$TUNNEL_SERVICE"
            ;;
        darwin)
            # Earlier installs ran it with wg-quick; it ends when its socket goes
            OLD_TUNNEL=$(sudo cat "/var/run/wireguard/${WG_IFACE}.name" 2>/dev/null || true)
            if [ -n "$OLD_TUNNEL" ]; then
                sudo rm -f "/var/run/wireguard/${OLD_TUNNEL}.sock" "/var/run/wireguard/${WG_IFACE}.name"
            fi
            TUNNEL_LABEL="website.asdl.tunnel.${HUB_SLUG}"
            TUNNEL_PLIST="/Library/LaunchDaemons/${TUNNEL_LABEL}.plist"
            sudo tee "$TUNNEL_PLIST" > /dev/null << EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN"
  "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>Label</key>
    <string>${TUNNEL_LABEL}</string>
    <key>ProgramArguments</key>
    <array>
        <string>${AGENT_BIN}</string>
        <string>tunnel</string>
        <string>run</string>
        <string>/usr/local/etc/wireguard/${WG_IFACE}.conf</string>
    </array>
    <key>RunAtLoad</key>
    <true/>
    <key>KeepAlive</key>
    <true/>
    <key>ThrottleInterval</key>
    <integer>2</integer>
    <key>StandardErrorPath</key>
    <string>/var/log/${TUNNEL_SERVICE}.err</string>
</dict>
</plist>
EOF
            sudo chown root:wheel "$TUNNEL_PLIST"
            sudo chmod 644 "$TUNNEL_PLIST"
            load_daemon "$TUNNEL_LABEL" "$TUNNEL_PLIST"
            ;;
    esac

    for _ in $(seq 20); do
        if has_address; then
            echo "WireGuard started — IP: $ASSIGNED_IP"
            return
        fi
        sleep 1
    done
    echo "WireGuard did not start:"
    case "$OS" in
        linux) journalctl -u "$TUNNEL_SERVICE" -n 10 --no-pager || true ;;
        darwin) sudo tail -n 10 "/var/log/${TUNNEL_SERVICE}.err" || true ;;
    esac
    exit 1
}

has_address() {
    case "$OS" in
        linux) ip -4 addr show | grep -F "inet ${ASSIGNED_IP}/" >/dev/null ;;
        darwin) ifconfig | grep -F "inet ${ASSIGNED_IP} " >/dev/null ;;
    esac
}

# load_daemon <label> <plist> (macOS)
load_daemon() {
    sudo launchctl bootout "system/$1" 2>/dev/null || true
    # launchd may still be stopping the old one
    for _ in 1 2 3 4 5 6 7 8; do
        if sudo launchctl bootstrap system "$2" 2>/dev/null; then return; fi
        sleep 2
    done
    echo "macOS did not start $1"
    exit 1
}

# ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
# STEP 14: Start service
# ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
start_service() {
    echo ""
    echo "Starting service..."

    case "$OS" in
        linux)
            systemctl enable "$AGENT_SERVICE"
            systemctl start "$AGENT_SERVICE"
            ;;
        darwin)
            PLIST_LABEL="website.asdl.agent.${HUB_SLUG}"
            PLIST_PATH="/Library/LaunchDaemons/${PLIST_LABEL}.plist"
            load_daemon "$PLIST_LABEL" "$PLIST_PATH"
            ;;
    esac

    echo "Service started: $AGENT_SERVICE"
}

# ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━
# Main execution
# ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━

detect_os
check_privileges
check_existing_agent
collect_info
install_dependencies
# From here on, undo everything if a later step fails
trap clean_up EXIT
download_agent
enroll_with_hub
add_ssh_key
install_agent
find_dashboard_port
save_agent_config
install_service
write_wireguard_config
start_wireguard
start_service

ROLLBACK_DONE=1
trap - EXIT

# Get the node's public IP for the dashboard URL
NODE_PUBLIC_IP=$(curl -fsSL --max-time 5 https://api.ipify.org 2>/dev/null || echo "localhost")

echo ""
echo "╔══════════════════════════════════════╗"
echo "║         Enrollment Complete!         ║"
echo "╚══════════════════════════════════════╝"
echo ""
echo "   VPN IP:     ${ASSIGNED_IP}"
echo "   Hub:        http://${HUB_VPN_IP}:${HUB_PORT}"
echo "   Interface:  ${WG_IFACE}"
echo "   Service:    ${AGENT_SERVICE}"
echo "   OS:         ${OS}"
echo ""
echo "   ┌─────────────────────────────────────┐"
echo "   │  Agent Dashboard                    │"
echo "   │  http://${NODE_PUBLIC_IP}:${DASHBOARD_PORT}          │"
echo "   │  (also accessible at               │"
echo "   │   http://${ASSIGNED_IP}:${DASHBOARD_PORT})           │"
echo "   └─────────────────────────────────────┘"
echo ""
echo "Node will appear in your hub dashboard shortly."
if [ "$OS" = "darwin" ]; then
    echo ""
    echo "Keep this Mac a reliable node:"
    echo "   - It is offline while it sleeps. To stop that: sudo pmset -a sleep 0"
    echo "   - Let Docker Desktop start when you sign in, and turn on automatic login"
fi