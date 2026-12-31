package cli

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"golang.org/x/term"

	"github.com/asdl/hub/internal/hubbackup"
	"github.com/asdl/hub/internal/update"
)

// restore <file> [--check]
//
// It puts a backup of the Hub back on this server, or with --check only proves that the file opens and is complete.
func (e *env) restore(args []string) error {
	check, file := false, ""
	for _, a := range args {
		switch {
		case a == "--check":
			check = true
		case file == "":
			file = a
		default:
			return usageError{"expected asdl-hub restore <backup file> [--check]"}
		}
	}
	if file == "" {
		return usageError{"expected asdl-hub restore <backup file> [--check]"}
	}
	info, err := os.Stat(file)
	if err != nil {
		return err
	}
	if !check {
		if runtime.GOOS != "linux" {
			return errors.New("a Hub runs on Linux only; here you can check a backup: asdl-hub restore " + file + " --check")
		}
		if os.Geteuid() != 0 {
			return errors.New("run it with sudo")
		}
	}
	key, err := e.askRecoveryKey()
	if err != nil {
		return err
	}
	open := func() (*hubbackup.Archive, func() error, error) {
		f, err := os.Open(file)
		if err != nil {
			return nil, nil, err
		}
		a, err := hubbackup.Open(f, key)
		if err != nil {
			f.Close()
			return nil, nil, err
		}
		return a, f.Close, nil
	}

	// Read all of it first: a damaged backup must not get as far as stopping the Hub.
	a, done, err := open()
	if err != nil {
		return err
	}
	rows, err := a.Verify()
	done()
	if err != nil {
		return err
	}
	ok := e.paint(green, "✓")
	fmt.Fprintf(e.out, "%s The key opens this backup, and it is complete.\n", ok)
	fmt.Fprintf(e.out, "  Made         %s, by Hub %s\n", a.CreatedAt.UTC().Format("2 January 2006, 15:04 UTC"), a.HubVersion)
	fmt.Fprintf(e.out, "  Address      %s\n", hubbackup.EnvValue(a.Env, "PUBLIC_URL"))
	fmt.Fprintf(e.out, "  Has          %d apps, %d nodes, %d users, %d tables in all\n", rows["projects"], rows["nodes"], rows["users"], len(rows))
	network := "yes: nodes will find the Hub again"
	if a.WireGuard == "" {
		network = "no: nodes have to be added again"
	}
	fmt.Fprintf(e.out, "  Network key  %s\n", network)
	if check {
		return nil
	}
	if update.Newer(a.HubVersion, e.version) {
		return fmt.Errorf("this backup was made by Hub %s and this is %s; update this Hub first: sudo asdl-hub update install", a.HubVersion, e.version)
	}

	dir := installDir()
	envFile := filepath.Join(dir, ".env")
	current, err := os.ReadFile(envFile)
	if err != nil {
		return fmt.Errorf("there is no Hub in %s yet; install it first, then run this again", dir)
	}
	// Nodes and nginx use this port, so both sides have to agree on it.
	if was, is := portOf(a.Env), portOf(string(current)); was != is {
		return fmt.Errorf("the old Hub used port %s and this one uses %s; reinstall this one with ASDL_HUB_PORT=%s", was, is, was)
	}
	if was, is := domainOf(a.Env), domainOf(string(current)); was != is {
		fmt.Fprintf(e.out, "\n%s The backup is of %s, but this Hub was installed as %s. The web server here won't answer for %s:\n  reinstall this Hub with that domain first, unless you know it does.\n",
			e.paint(yellow, "!"), was, is, was)
	}
	fmt.Fprintf(e.out, "\nThis replaces everything on this Hub (%s).\nThe old Hub must be off for good: two Hubs with the same key would fight over your nodes.\n", dir)
	if e.yes {
		fmt.Fprintln(e.out, "Going ahead (--yes).")
	} else if answer, err := e.ask(`Type "restore" to go on: `); err != nil || strings.ToLower(answer) != "restore" {
		return errors.New("nothing was changed")
	}

	a, done, err = open()
	if err != nil {
		return err
	}
	defer done()
	if err := e.putBack(a, info.Size(), dir, string(current)); err != nil {
		return err
	}
	fmt.Fprintf(e.out, `
%s The Hub is restored to %s.

  Sign in as before: %s

  Now make the domain point here and open UDP port %s. Nodes added since Hub v0.30.1 find it within minutes.
  Restart older ones, or only their tunnel:
    sudo systemctl restart 'wg-quick@asdl-*'
  Until then a node keeps looking for the old server. Its apps go on running, and are not started elsewhere meanwhile.
`, ok, a.CreatedAt.UTC().Format("2 January 2006, 15:04 UTC"), hubbackup.EnvValue(a.Env, "PUBLIC_URL"), hubbackup.EnvValue(a.Env, "WG_PORT"))
	return nil
}

func (e *env) askRecoveryKey() (string, error) {
	if !interactive() {
		return e.askValue("the recovery key", true)
	}
	fmt.Fprint(e.out, "Recovery key (hidden): ")
	b, err := term.ReadPassword(int(os.Stdin.Fd()))
	fmt.Fprintln(e.out)
	return string(b), err
}

func portOf(env string) string {
	if p := hubbackup.EnvValue(env, "SERVER_PORT"); p != "" {
		return p
	}
	return "8080"
}

func domainOf(env string) string {
	u, err := url.Parse(hubbackup.EnvValue(env, "PUBLIC_URL"))
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// mergeEnv is the old Hub's settings with this server's database.
func mergeEnv(old, current string) string {
	var out []string
	for _, l := range strings.Split(strings.TrimRight(old, "\n"), "\n") {
		if !strings.HasPrefix(l, "DB_") {
			out = append(out, l)
		}
	}
	for _, l := range strings.Split(current, "\n") {
		if strings.HasPrefix(l, "DB_") {
			out = append(out, l)
		}
	}
	return strings.TrimLeft(strings.Join(out, "\n"), "\n") + "\n"
}

// databaseURL is how to reach the database described by a .env file.
func databaseURL(env string) string {
	get := func(key, def string) string {
		if v := hubbackup.EnvValue(env, key); v != "" {
			return v
		}
		return def
	}
	host, port, ssl := get("DB_HOST", "127.0.0.1"), get("DB_PORT", "5432"), get("DB_SSLMODE", "disable")
	if get("DB_EMBEDDED", "") == "true" {
		host, port, ssl = "127.0.0.1", get("DB_PORT", "54329"), "disable"
	}
	u := url.URL{Scheme: "postgres", User: url.UserPassword(get("DB_USER", "asdl"), get("DB_PASSWORD", "")), Host: host + ":" + port,
		Path: "/" + get("DB_NAME", "asdl_hub"), RawQuery: "sslmode=" + ssl}
	return u.String()
}

func command(name string, args ...string) error {
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

// putBack does the restore. Until the database is in, a failure leaves this Hub as it was, and starts it again.
func (e *env) putBack(a *hubbackup.Archive, size int64, dir, current string) (err error) {
	const service = "asdl-hub"
	step := func(text string) { fmt.Fprintf(e.out, "➜ %s\n", text) }
	step("Stopping the Hub")
	if err := command("systemctl", "stop", service); err != nil {
		return err
	}
	changed := false
	defer func() {
		if err != nil && !changed {
			command("systemctl", "start", service)
			err = fmt.Errorf("%w\nNothing was changed, and this Hub is starting again as it was", err)
		}
	}()

	stop := func() error { return nil }
	if hubbackup.EnvValue(current, "DB_EMBEDDED") == "true" {
		step("Starting its database")
		if stop, err = startDatabase(dir); err != nil {
			return err
		}
	}
	dsn := databaseURL(current)
	ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
	defer cancel()
	if err = hubbackup.WaitFor(ctx, dsn, 6*time.Minute); err != nil {
		stop()
		return err
	}
	step("Restoring the database")
	err = a.Restore(ctx, dsn, size, time.Now())
	if stopErr := stop(); err == nil && stopErr != nil {
		fmt.Fprintf(e.out, "  the database didn't stop cleanly: %v\n", stopErr)
	}
	if err != nil {
		return err
	}
	changed = true

	step("Restoring settings and keys")
	if err := replaceFile(filepath.Join(dir, ".env"), mergeEnv(a.Env, current)); err != nil {
		return err
	}
	if a.WireGuard != "" {
		step("Restoring the private network")
		unit := "wg-quick@" + a.Interface
		command("systemctl", "stop", unit)
		if err := os.MkdirAll("/etc/wireguard", 0o700); err != nil {
			return err
		}
		if err := replaceFile("/etc/wireguard/"+a.Interface+".conf", a.WireGuard); err != nil {
			return err
		}
		if err := errors.Join(command("systemctl", "enable", unit), command("systemctl", "restart", unit)); err != nil {
			return err
		}
		if port := hubbackup.EnvValue(a.Env, "WG_PORT"); port != "" {
			if _, err := exec.LookPath("ufw"); err == nil {
				command("ufw", "allow", port+"/udp")
			}
		}
	}
	step("Starting the Hub")
	if err := command("systemctl", "start", service); err != nil {
		return err
	}
	return waitHealthy("http://127.0.0.1:"+portOf(a.Env)+"/health", 2*time.Minute)
}

func waitHealthy(address string, atMost time.Duration) error {
	client := http.Client{Timeout: 5 * time.Second}
	for end := time.Now().Add(atMost); time.Now().Before(end); time.Sleep(2 * time.Second) {
		if resp, err := client.Get(address); err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
		}
	}
	return errors.New("everything is restored, but the Hub doesn't answer yet; its log says why: journalctl -u asdl-hub -n 50")
}
