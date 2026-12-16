package cli

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"unicode/utf8"

	"golang.org/x/term"
)

const usage = `ASDL Hub %s

Usage: asdl-hub <command> [arguments]

Overview
  status                      Hub version, nodes, apps and today's jobs
  doctor                      Check everything and say what to fix
  nodes                       Nodes with their state, agent and resources
  apps                        Apps (projects): where they run and their health
  app <app>                   One app in detail, with its plugins

Apps
  deploy <app>                Redeploy an app with its current image
  app set <app> key=value     Change domain, path, image, ports, node or description
  env <app>                   An app's environment variable names
  env set <app> [KEY]         Add or change variables; values are asked for
                              at a hidden prompt (the app redeploys)
  env unset <app> [KEY]       Remove variables
  move <app>... [node]        Move apps to another node (without one, the best
                              node is suggested and you are asked). Several apps
                              move at once, as many side by side as the node allows
  rollback <app>              Put an app's previous version back
  restart <app>               Restart an app's container
  snapshots <app> [--all] [-n count]
                              Copies of an app's plugin data (e.g. Redis) kept on the Hub
  snapshot on <app> [plugin]  Keep that data on the node and send copies to the Hub
                              [--minutes 5]; it then survives a node failing or a move
  snapshot off <app> [plugin] Stop sending copies [--delete removes the stored ones]
  snapshot now <app> [plugin] Take one right away
  snapshot restore|delete <app> <generation> [plugin]
  logs <app> [-n lines] [-f]  An app's recent logs; -f keeps following (up to 10 min)

Nodes
  outages <node> [--all] [-n count]
                              A node's latest 5 outages (--all: every one), their likely cause, and when they happen
  maintenance <node> on|off   Move apps off a node before working on it, or end that
  node set <node> parallel-jobs=N|auto
                              How many jobs (deploys, failovers) the node runs at once:
                              1 to 8, 1 for one at a time, auto for its hardware's share
  node remove <node>          Forget a node for good (move its apps off first)

Claude access (MCP)
  mcp scopes                  What each scope of an MCP token allows
  mcp token create <name> --scopes read,logs[,restart,deploy,maintenance,move]
                              [--apps a,b] [--expires 30d]   Make a token for Claude (shown once)
  mcp token list|revoke <name>

Jobs and alerts
  jobs [--all] [-n count]     The latest 5 jobs (-n: more, --all: every one)
  job <id>                    A job's status and output
  notify                      Notification channels
  notify test <channel>       Send a test notification

Hub server (run these on it, with sudo)
  config                      The Hub's settings (/opt/asdl-hub/.env)
  config set [KEY]            Change settings (asked for; secrets hidden),
                              then restart the Hub
  config unset [KEY]          Remove a setting
  server status|restart|logs  The Hub's service; logs -f follows it
  nginx reload                Rewrite app routes and reload nginx
  nginx test|routes           Check nginx's config, or show the app routes

Hub
  update                      Is a new release out?
  update install [--now]      Install the latest release, once running jobs finish (--now: don't wait)
  login <hub url>             Sign in to a Hub (saved in ~/.config/asdl-hub)
  logout                      Forget that login
  whoami                      Which Hub and user commands go to
  version                     This program's version
  serve                       Run the Hub server (what the service runs)

Apps and nodes are named by name or ID. Add --json to print the API's answer,
and --yes (-y) to answer "are you sure?" questions with yes (needed without a terminal).
On the Hub's server, run commands with sudo; elsewhere, log in first.
Docs: https://docs.asdl.online/hub/cli/
`

type env struct {
	out     io.Writer
	version string
	json    bool
	color   bool
	// yes answers every "are you sure?" with yes (--yes or -y), for scripts.
	yes bool
	// limit is how many of a long history to list (0: the latest defaultShown); all lists everything (--all).
	limit int
	all   bool
}

// IsCommand reports whether args ask for a CLI command rather than the server.
func IsCommand(args []string) bool {
	if len(args) == 0 {
		// Services start the Hub without arguments; people get help.
		// Services start with no terminal on stdin. (INVOCATION_ID can't
		// tell them apart: desktops start terminals under systemd too.)
		return term.IsTerminal(int(os.Stdin.Fd()))
	}
	return args[0] != "serve"
}

// Run runs one command and returns the exit code.
func Run(args []string, version string) int {
	e := &env{out: os.Stdout, version: version, color: term.IsTerminal(int(os.Stdout.Fd())) && os.Getenv("NO_COLOR") == ""}
	var rest []string
	for _, a := range args {
		if a == "--json" {
			e.json = true
			continue
		}
		if a == "--yes" || a == "-y" {
			e.yes = true
			continue
		}
		rest = append(rest, a)
	}
	if len(rest) == 0 || rest[0] == "help" || rest[0] == "-h" || rest[0] == "--help" {
		fmt.Fprintf(e.out, usage, version)
		return 0
	}
	cmd, cmdArgs := rest[0], rest[1:]
	if err := e.run(cmd, cmdArgs); err != nil {
		if err == errSilent {
			return 1
		}
		var ue usageError
		if errors.As(err, &ue) {
			fmt.Fprintf(os.Stderr, "asdl-hub %s: %s\nRun `asdl-hub help` for the commands.\n", cmd, ue.msg)
			return 2
		}
		fmt.Fprintf(os.Stderr, "asdl-hub %s: %v\n", cmd, err)
		return 1
	}
	return 0
}

type usageError struct{ msg string }

func (u usageError) Error() string { return u.msg }

func needArgs(args []string, n int, what string) error {
	if len(args) < n {
		return usageError{"expected " + what}
	}
	return nil
}

func (e *env) run(cmd string, args []string) error {
	switch cmd {
	case "version", "--version", "-v":
		fmt.Fprintln(e.out, "asdl-hub", e.version)
		return nil
	case "login":
		return e.login(args)
	case "logout":
		return e.logout()
	case "doctor":
		return e.doctor()
	case "config":
		return e.config(args)
	case "server", "service":
		return e.server(args)
	case "nginx":
		return e.nginx(args)
	}

	c, err := newClient()
	if err != nil {
		return err
	}
	switch cmd {
	case "status":
		return e.status(c)
	case "nodes":
		return e.nodes(c)
	case "apps", "projects":
		return e.apps(c)
	case "app", "project":
		if err := needArgs(args, 1, "an app name"); err != nil {
			return err
		}
		if args[0] == "set" {
			if err := needArgs(args, 2, "asdl-hub app set <app> key=value ..."); err != nil {
				return err
			}
			return e.appSet(c, args[1], args[2:])
		}
		return e.app(c, args[0])
	case "env":
		return e.envCmd(c, args)
	case "mcp":
		return e.mcpCmd(c, args)
	case "deploy", "redeploy":
		if err := needArgs(args, 1, "an app name"); err != nil {
			return err
		}
		return e.deploy(c, args[0])
	case "move":
		if err := needArgs(args, 1, "an app, and optionally a node: asdl-hub move <app>... [node]"); err != nil {
			return err
		}
		apps, to, err := splitMoveArgs(c, args)
		if err != nil {
			return err
		}
		if len(apps) == 1 {
			return e.move(c, apps[0], to)
		}
		return e.moveMany(c, apps, to)
	case "rollback":
		if err := needArgs(args, 1, "an app name"); err != nil {
			return err
		}
		return e.rollback(c, args[0])
	case "snapshots":
		pos, err := e.listFlags("snapshots", args, 1, "an app name")
		if err != nil {
			return err
		}
		return e.snapshots(c, pos[0])
	case "snapshot":
		return e.snapshotCommand(c, args)
	case "restart":
		if err := needArgs(args, 1, "an app name"); err != nil {
			return err
		}
		return e.restart(c, args[0])
	case "logs":
		fs := flag.NewFlagSet("logs", flag.ContinueOnError)
		n := fs.Int("n", 100, "lines")
		f := fs.Bool("f", false, "follow")
		app, err := parseWithPositional(fs, args, 1, "an app name")
		if err != nil {
			return err
		}
		return e.logs(c, app[0], *n, *f)
	case "node":
		if len(args) >= 2 && args[0] == "set" {
			return e.nodeSet(c, args[1], args[2:])
		}
		if len(args) < 2 || args[0] != "remove" {
			return usageError{"expected asdl-hub node set <node> parallel-jobs=N|auto, or node remove <node> [--yes]"}
		}
		yes := e.yes
		var name string
		for _, a := range args[1:] {
			if a == "--yes" || a == "-y" {
				yes = true
			} else {
				name = a
			}
		}
		return e.removeNode(c, name, yes)
	case "outages":
		pos, err := e.listFlags("outages", args, 1, "asdl-hub outages <node> [--all] [-n count]")
		if err != nil {
			return err
		}
		return e.outages(c, pos[0])
	case "maintenance":
		if len(args) < 2 || (args[1] != "on" && args[1] != "off") {
			return usageError{"expected asdl-hub maintenance <node> on|off"}
		}
		return e.maintenance(c, args[0], args[1] == "on")
	case "jobs":
		if _, err := e.listFlags("jobs", args, 0, ""); err != nil {
			return err
		}
		return e.jobs(c)
	case "job":
		if err := needArgs(args, 1, "a job ID"); err != nil {
			return err
		}
		return e.job(c, args[0])
	case "notify", "notifications":
		if len(args) >= 2 && args[0] == "test" {
			return e.notifyTest(c, strings.Join(args[1:], " "))
		}
		return e.notifyList(c)
	case "update":
		if len(args) > 0 && args[0] == "install" {
			return e.updateInstall(c, len(args) > 1 && args[1] == "--now")
		}
		return e.updateStatus(c)
	case "whoami":
		return e.whoami(c)
	}
	return usageError{fmt.Sprintf("unknown command %q", cmd)}
}

// parseWithPositional parses flags that may come before or after the
// positional arguments (asdl-hub logs api -n 50 or logs -n 50 api).
func parseWithPositional(fs *flag.FlagSet, args []string, want int, what string) ([]string, error) {
	fs.SetOutput(io.Discard)
	var pos []string
	for len(args) > 0 {
		if err := fs.Parse(args); err != nil {
			return nil, usageError{err.Error()}
		}
		args = fs.Args()
		if len(args) > 0 {
			pos = append(pos, args[0])
			args = args[1:]
		}
	}
	if len(pos) < want {
		return nil, usageError{"expected " + what}
	}
	return pos, nil
}

// defaultShown is how many entries of a long history the CLI lists unless asked for more.
const defaultShown = 5

// listFlags reads --all and -n count for the commands that list a history, and returns the positional arguments.
func (e *env) listFlags(name string, args []string, want int, what string) ([]string, error) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	n := fs.Int("n", 0, "how many to show")
	all := fs.Bool("all", false, "show everything")
	pos, err := parseWithPositional(fs, args, want, what)
	if err != nil {
		return nil, err
	}
	if *n < 0 {
		return nil, usageError{"-n must be a positive number"}
	}
	e.limit, e.all = *n, *all
	return pos, nil
}

// shown is how many of total entries to list.
func (e *env) shown(total int) int {
	n := e.limit
	if n == 0 {
		n = defaultShown
	}
	if e.all || n > total {
		return total
	}
	return n
}

// moreHint tells the reader a list was cut short, or "" when nothing was left out.
func moreHint(shown, total int) string {
	if shown >= total {
		return ""
	}
	return fmt.Sprintf("showing latest %d of %d; use --all", shown, total)
}

func (e *env) table() *table {
	return &table{out: e.out}
}

var ansiCode = regexp.MustCompile(`\x1b\[[0-9;]*m`)

// table aligns tab-separated columns like text/tabwriter with two spaces of padding, but measures
// a cell without its color codes, which tabwriter would count as visible width.
type table struct {
	out io.Writer
	buf bytes.Buffer
}

func (t *table) Write(p []byte) (int, error) { return t.buf.Write(p) }

func (t *table) Flush() error {
	text := t.buf.String()
	t.buf.Reset()
	if text == "" {
		return nil
	}
	endsLine := strings.HasSuffix(text, "\n")
	rows := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	cells := make([][]string, len(rows))
	maxCols := 0
	for i, row := range rows {
		cells[i] = strings.Split(row, "\t")
		maxCols = max(maxCols, len(cells[i])-1)
	}

	// A column's width is shared by the consecutive rows that end a cell in it with a tab.
	widths := make([][]int, len(rows))
	for i := range widths {
		widths[i] = make([]int, maxCols)
	}
	for col := 0; col < maxCols; col++ {
		for start := 0; start < len(rows); {
			if len(cells[start])-1 <= col {
				start++
				continue
			}
			end, width := start, 0
			for ; end < len(rows) && len(cells[end])-1 > col; end++ {
				width = max(width, visibleWidth(cells[end][col])+2)
			}
			for i := start; i < end; i++ {
				widths[i][col] = width
			}
			start = end
		}
	}

	var out strings.Builder
	for i, row := range cells {
		for col, cell := range row {
			out.WriteString(cell)
			if col < len(row)-1 {
				out.WriteString(strings.Repeat(" ", widths[i][col]-visibleWidth(cell)))
			}
		}
		if i < len(cells)-1 || endsLine {
			out.WriteByte('\n')
		}
	}
	_, err := io.WriteString(t.out, out.String())
	return err
}

func visibleWidth(s string) int {
	return utf8.RuneCountInString(ansiCode.ReplaceAllString(s, ""))
}

const (
	green  = "32"
	red    = "31"
	yellow = "33"
	dim    = "90"
)

func (e *env) paint(code, s string) string {
	if !e.color || s == "" {
		return s
	}
	return "\x1b[" + code + "m" + s + "\x1b[0m"
}

// splitMoveArgs reads `move <app>... [node]`: the last word is the target when it names a node, or one more app
// when it names an app (each then goes to its best node). A word that is neither is a typo, and nothing moves:
// guessing would move apps to a node nobody asked for. Every app must exist before any move starts.
func splitMoveArgs(c *client, args []string) (apps []string, to string, err error) {
	apps = args
	if len(args) > 1 {
		last := args[len(args)-1]
		_, nodeErr := c.findNode(last)
		_, appErr := c.findApp(last)
		var ambiguous ambiguousName
		switch {
		case nodeErr == nil:
			apps, to = args[:len(args)-1], last
		case appErr == nil:
			// one more app; each goes to its best node
		case errors.As(nodeErr, &ambiguous):
			return nil, "", nodeErr // the start of several node names: say which
		default:
			return nil, "", fmt.Errorf("%q is neither a node nor an app: %v", last, nodeErr)
		}
	}
	for _, a := range apps {
		if _, err := c.findApp(a); err != nil {
			return nil, "", err
		}
	}
	return apps, to, nil
}
