// A stand-in Hub for scripts/node-test/run.sh: enrolls one node, takes its heartbeats and hands out queued
// jobs. Its end of the WireGuard tunnel (10.77.0.1) has a network of its own inside this program: a machine
// doesn't send traffic between two of its own addresses through a tunnel.
package main

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"golang.org/x/crypto/curve25519"
	"golang.zx2c4.com/wireguard/conn"
	"golang.zx2c4.com/wireguard/device"
	"golang.zx2c4.com/wireguard/tun/netstack"
)

const port = 18080

var mu sync.Mutex
var enrolls atomic.Int32 // each enrollment gets an SSH key of its own

func main() {
	work := os.Args[1]
	private := make([]byte, 32)
	private[0], private[31] = 8, 64 // any valid key will do
	public, err := curve25519.X25519(private, curve25519.Basepoint)
	check(err)
	tun, stack, err := netstack.CreateNetTUN([]netip.Addr{netip.MustParseAddr("10.77.0.1")}, nil, 1420)
	check(err)
	dev := device.NewDevice(tun, conn.NewDefaultBind(), device.NewLogger(device.LogLevelError, ""))
	check(dev.IpcSet("private_key=" + hex.EncodeToString(private) + "\nlisten_port=51999\n"))
	check(dev.Up())

	note := func(name string, body []byte) {
		mu.Lock()
		defer mu.Unlock()
		f, err := os.OpenFile(filepath.Join(work, name), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
		check(err)
		defer f.Close()
		fmt.Fprintf(f, "%s\n", body)
	}
	hub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		p := r.URL.Path
		switch {
		case r.Method == "DELETE":
			note("rollbacks", []byte(p))
		case strings.HasPrefix(p, "/release/"):
			http.ServeFile(w, r, filepath.Join(work, "release", filepath.Base(p)))
			return
		case strings.HasSuffix(p, "/enrollment/enroll"):
			var in struct {
				Key   string `json:"wireguard_public_key"`
				Token string `json:"token"`
			}
			json.Unmarshal(body, &in)
			note("enrolled", body)
			if in.Token != "token" {
				w.WriteHeader(http.StatusUnauthorized)
				io.WriteString(w, `{"error":"invalid or expired enrollment token"}`)
				return
			}
			key, err := base64.StdEncoding.DecodeString(in.Key)
			if err != nil || len(key) != 32 {
				http.Error(w, "bad WireGuard key", http.StatusBadRequest)
				return
			}
			check(dev.IpcSet("replace_peers=true\npublic_key=" + hex.EncodeToString(key) + "\nallowed_ip=10.77.0.2/32\n"))
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]any{
				"node_id": "node-1", "assigned_ip": "10.77.0.2", "hub_wireguard_public_key": base64.StdEncoding.EncodeToString(public),
				"hub_wireguard_endpoint": "127.0.0.1:51999", "ssh_public_key": fmt.Sprintf("ssh-rsa AAAAtest%d\n", enrolls.Add(1)), "hub_vpn_ip": "10.77.0.1",
				"hub_port": port, "wireguard_network": "10.77.0.0/24"})
			return
		case strings.HasSuffix(p, "/heartbeat"):
			note("heartbeats", body)
			if e, err := os.ReadFile(filepath.Join(work, "endpoint")); err == nil {
				json.NewEncoder(w).Encode(map[string]string{"wireguard_endpoint": strings.TrimSpace(string(e))})
				return
			}
		case strings.HasSuffix(p, "/going-away"):
			note("goodbyes", []byte(r.RemoteAddr))
		case strings.HasSuffix(p, "/complete"):
			note("results", body)
		case strings.HasSuffix(p, "/jobs/claim"):
			mu.Lock()
			defer mu.Unlock()
			jobs, _ := filepath.Glob(filepath.Join(work, "jobs", "*"))
			if len(jobs) == 0 {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			job, _ := os.ReadFile(jobs[0])
			os.Remove(jobs[0])
			w.Write(job)
			return
		}
		io.WriteString(w, "{}")
	})
	mesh, err := stack.ListenTCPAddrPort(netip.AddrPortFrom(netip.MustParseAddr("10.77.0.1"), port))
	check(err)
	go func() { log.Fatal(http.Serve(mesh, hub)) }()
	log.Fatal(http.ListenAndServe(fmt.Sprintf("127.0.0.1:%d", port), hub))
}

func check(err error) {
	if err != nil {
		log.Fatal(err)
	}
}
