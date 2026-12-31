"""A stand-in Hub for scripts/mac-test/run.sh: enrolls one node, takes its heartbeats, hands out queued jobs."""
import json, os, subprocess, sys
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

WORK, PORT, PUBKEY = sys.argv[1], int(sys.argv[2]), sys.argv[3]
WG = sys.argv[4]


def note(name, data):
    with open(f"{WORK}/{name}", "a") as f:
        f.write(json.dumps(data) + "\n")


class Hub(BaseHTTPRequestHandler):
    def reply(self, code, body=b"", kind="application/json"):
        self.send_response(code)
        self.send_header("Content-Type", kind)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):
        if self.path == "/health":
            return self.reply(200, b"{}")
        path = f"{WORK}/release/{os.path.basename(self.path)}"
        if self.path.startswith("/release/") and os.path.exists(path):
            return self.reply(200, open(path, "rb").read(), "application/octet-stream")
        self.reply(404)

    def do_DELETE(self):
        note("rollbacks", self.path)
        self.reply(200, b"{}")

    def do_POST(self):
        raw = self.rfile.read(int(self.headers.get("Content-Length") or 0))
        body = json.loads(raw or b"{}")
        if self.path.endswith("/enrollment/enroll"):
            note("enrolled", body)
            subprocess.run(["wg", "set", WG, "peer", body["wireguard_public_key"], "allowed-ips", "10.77.0.2/32"], check=True)
            return self.reply(201, json.dumps({
                "node_id": "node-1", "assigned_ip": "10.77.0.2", "hub_wireguard_public_key": PUBKEY,
                "hub_wireguard_endpoint": "127.0.0.1:51999", "ssh_public_key": "", "hub_vpn_ip": "10.77.0.1",
                "hub_port": PORT, "wireguard_network": "10.77.0.0/24"}).encode())
        if self.path.endswith("/heartbeat"):
            note("heartbeats", body)
        elif self.path.endswith("/complete"):
            note("results", body)
        elif self.path.endswith("/jobs/claim"):
            jobs = sorted(os.listdir(f"{WORK}/jobs"))
            if not jobs:
                return self.reply(204)
            job = open(f"{WORK}/jobs/{jobs[0]}", "rb").read()
            os.remove(f"{WORK}/jobs/{jobs[0]}")
            return self.reply(200, job)
        self.reply(200, b"{}")

    def log_message(self, *a):
        pass


ThreadingHTTPServer(("0.0.0.0", PORT), Hub).serve_forever()
