<div align="center">

<img src=".github/assets/logo.svg" alt="ASDL Hub" width="96" height="96">

# ASDL Hub

**Run your apps across your own machines — with deploys, secrets, HTTPS and failover handled for you.**

[![Latest release](https://img.shields.io/github/v/release/asadullahbro/ASDL-Hub?color=f29a00&label=release)](https://github.com/asadullahbro/ASDL-Hub/releases/latest)
[![Build](https://img.shields.io/github/actions/workflow/status/asadullahbro/ASDL-Hub/release.yml?label=build)](https://github.com/asadullahbro/ASDL-Hub/actions)
[![License](https://img.shields.io/badge/license-Apache--2.0-blue)](LICENSE)
[![Docs](https://img.shields.io/badge/docs-docs.asdl.online-f29a00)](https://docs.asdl.online/hub/overview/)

[Documentation](https://docs.asdl.online/hub/overview/) ·
[Install](#install) ·
[Deploy from GitHub](https://docs.asdl.online/hub/deploy-from-github/) ·
[Releases](https://github.com/asadullahbro/ASDL-Hub/releases)

</div>

<br>

<p align="center">
  <img src=".github/assets/dashboard.png" alt="The ASDL Hub dashboard" width="900">
</p>

ASDL Hub turns the machines you already have — a VPS, a desktop, a laptop —
into one place to run your apps. Push to GitHub and your app is deployed to a
healthy machine, served on your domain over HTTPS, and moved to another
machine automatically if its own goes down.

## Features

| Feature | What it does |
|---|---|
| **Deploy from GitHub Actions** | Push to your repo and the app updates. The Hub verifies the workflow with GitHub OIDC — no deploy keys to manage, and a repo can only deploy its own image. |
| **Encrypted secrets** | Paste your `.env` into the dashboard. Values are encrypted at rest, masked in the UI and API, and only reach the container when it starts. |
| **Automatic ports** | The Hub reads the port your image exposes and picks a free one on the machine, so apps never clash. |
| **Domains and HTTPS** | Set a domain on an app; the Hub routes it and gets and renews a Let's Encrypt certificate. |
| **Failover in ~30 seconds** | Apps are health-checked every 10 seconds. If a machine or app stops answering, the app is redeployed on the healthiest other machine and traffic follows it. |
| **Private mesh network** | Machines join over WireGuard. Only the Hub is exposed to the internet — a home PC behind a router works as a node. |
| **Hub plugins** | The Hub ships small. Extras like the Discord bot are downloaded only when an admin installs them from the Plugins page, checked against their checksum, and limited to the access shown at install. |
| **Plugins** | Attach companion services like Redis, SearXNG or a Supabase REST API to an app; they run next to it and move with it between machines, and public ones get their own domain. |
| **Hub backup** | A plugin of the Hub: every day it puts an encrypted copy of the whole Hub (database, settings, keys, private network) on nodes you choose. Only your recovery key opens it, and `sudo asdl-hub restore <file>` brings the Hub back on a new server. |
| **Plugin snapshots** | A plugin of the Hub: install it on the Plugins page, then turn it on for an app plugin like Redis and the Hub keeps a copy of its data every few minutes (taken on the node, stored on the Hub). After a node failure the next node starts with that data; a planned move takes one last snapshot first, so it loses nothing. Manage them under Snapshots in the dashboard or with `asdl-hub snapshots`. |
| **Notifications** | Hear about failed deploys, apps going down and moving, nodes going offline and new releases on Discord, Slack, Telegram, ntfy, email or a signed webhook. |
| **Maintenance mode** | Before working on a machine, one click moves its apps to other nodes with no downtime and keeps new ones off it. |
| **One dashboard** | Nodes with their containers, logs and connection status, apps, jobs with full logs, health, and a web terminal to each machine. |
| **Command line** | `asdl-hub status`, `apps`, `logs`, `deploy`, `move`, `maintenance`… on the Hub's server or any machine you log in from, and `asdl-agent` on each node. |
| **AI access (MCP)** | `https://<hub>/mcp` lets AI look at the Hub and, only if its token allows, restart, deploy or move apps. Tokens carry the scopes you choose (`asdl-hub mcp token create claude --scopes read,logs --apps ai-chat`), can be limited to some apps or expire, and are shown once. Env values are never exposed. |
| **One-click updates** | The dashboard tells you when a new release is out and installs it for you, verified against the release checksums. |

## How it works

```text
                     Internet
                        │  https://your-app.example.com
                        ▼
          ┌───────────────────────────┐
          │          ASDL Hub         │   dashboard + API · its own PostgreSQL
          │   (your server, public)   │   nginx: domains + certificates
          └─────────────┬─────────────┘
                        │  WireGuard mesh
         ┌──────────────┼──────────────┐
         ▼              ▼              ▼
     ┌────────┐     ┌────────┐     ┌────────┐
     │  Node  │     │  Node  │     │  Node  │   ASDL Agent + Docker
     └────────┘     └────────┘     └────────┘
```

The Hub runs on one server with a public IP. Each machine that runs apps runs
the [ASDL Agent](https://github.com/asadullahbro/asdl-agent), which joins the
private network, reports its health and runs the containers the Hub assigns
it.

## Install

On an Ubuntu or Debian server (amd64 or arm64):

```bash
curl -fsSL https://get.asdl.online/asdl-hub | sudo bash
```

The installer asks whether to install the Hub or only the `asdl-hub` command
line. Choose the Hub: it sets up WireGuard, nginx, the firewall,
HTTPS for the dashboard and the Hub itself, then prints your dashboard URL and
admin login. The Hub runs its own PostgreSQL inside its one service (nothing to
install or start separately); a Hub installed earlier keeps using the system's
PostgreSQL until you move it with `scripts/migrate-to-embedded.sh`. A domain is optional — without one the Hub uses the server's IP.

To manage a Hub from another machine, install just the command line there. It
works on Linux, macOS and Windows (the Hub itself needs Linux):

```bash
curl -fsSL https://get.asdl.online/asdl-hub | bash        # Linux, macOS: choose "Command line"
```

```powershell
irm https://get.asdl.online/asdl-hub | iex                 # Windows PowerShell
```

To upgrade, click **Update now** in the dashboard when it says a new release
is out, or run the same command again; your data and settings are kept. To install
a specific version, put it before the project name:

```bash
curl -fsSL https://get.asdl.online/v0.10.0/asdl-hub | sudo bash
```

## Get started

1. **[Add a node](https://docs.asdl.online/hub/add-a-node/)** — run one command on each machine.
2. **[Deploy from GitHub](https://docs.asdl.online/hub/deploy-from-github/)** — add a workflow to your repo.
3. **[Give it a domain](https://docs.asdl.online/hub/domains-and-https/)** — point DNS at the Hub and set the domain on the app.

From a terminal on the Hub's server:

```bash
sudo asdl-hub status        # nodes, apps, today's jobs
sudo asdl-hub logs <app>
sudo asdl-hub move <app> <node>
```

See the **[command line docs](https://docs.asdl.online/hub/cli/)**. Everything else is in the
**[documentation](https://docs.asdl.online/hub/overview/)**.

## Building from source

Requires Go 1.25+ and Node.js 22+.

```bash
git clone https://github.com/asadullahbro/ASDL-Hub.git
cd ASDL-Hub
(cd dashboard && npm ci && npm run build)
go test ./...
go build -o bin/asdl-hub ./cmd/hub
```

## Status

ASDL Hub is under active development and approaching its first stable
release; expect occasional breaking changes until then. Releases and their
changes are listed on the [releases page](https://github.com/asadullahbro/ASDL-Hub/releases).

## License

[Apache License 2.0](LICENSE)
