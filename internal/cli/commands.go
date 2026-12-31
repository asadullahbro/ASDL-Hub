package cli

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/term"
)

type node struct {
	ID               string     `json:"id"`
	Hostname         string     `json:"hostname"`
	VPNIP            string     `json:"vpn_ip"`
	OS               string     `json:"os"`
	Architecture     string     `json:"architecture"`
	Online           bool       `json:"online"`
	Maintenance      bool       `json:"maintenance"`
	AgentVersion     string     `json:"agent_version"`
	CPUCores         int        `json:"cpu_cores"`
	MemoryTotal      int64      `json:"memory_total"`
	MemoryUsed       int64      `json:"memory_used"`
	DiskTotal        int64      `json:"disk_total"`
	DiskUsed         int64      `json:"disk_used"`
	LastHeartbeat    time.Time  `json:"last_heartbeat"`
	PingLatency      float64    `json:"ping_latency"`
	HealthScore      float64    `json:"health_score"`
	MaintenanceSince *time.Time `json:"maintenance_since"`
	Capabilities     []string   `json:"capabilities"`
	// How many jobs the node may run at once, and what its hardware suggests (0 from Hubs before v0.20.4).
	ParallelJobs            int `json:"parallel_jobs"`
	RecommendedParallelJobs int `json:"recommended_parallel_jobs"`
}

// supportsParallelJobs reports whether the node's agent can run several jobs at once.
func (n node) supportsParallelJobs() bool {
	for _, c := range n.Capabilities {
		if c == "parallel_jobs" {
			return true
		}
	}
	return false
}

// jobsCell is how many jobs the node runs at once: its setting (or the recommendation until it has one), "1 (old
// agent)" when its agent can only run one, and "-" from a Hub that doesn't know.
func jobsCell(n node) string {
	limit := n.ParallelJobs
	if limit == 0 {
		limit = n.RecommendedParallelJobs
	}
	switch {
	case limit == 0:
		return "-"
	case !n.supportsParallelJobs():
		return "1 (old agent)"
	}
	return strconv.Itoa(limit)
}

type project struct {
	ID           string    `json:"id"`
	Name         string    `json:"name"`
	Domain       string    `json:"domain"`
	RoutePath    string    `json:"route_path"`
	Repository   string    `json:"repository"`
	NodeID       string    `json:"node_id"`
	Status       string    `json:"status"`
	HealthStatus string    `json:"health_status"`
	Image        string    `json:"image"`
	Ports        []string  `json:"ports"`
	Pinned       bool      `json:"pinned"`
	Platforms    []string  `json:"platforms"`
	Emulate      bool      `json:"emulate"`
	LastDeployed time.Time `json:"last_deployed"`
	EnvVars      []struct {
		Key string `json:"key"`
	} `json:"env_vars"`
}

type job struct {
	ID          string     `json:"id"`
	NodeID      string     `json:"node_id"`
	Type        string     `json:"type"`
	Status      string     `json:"status"`
	ExitCode    int        `json:"exit_code"`
	CreatedAt   time.Time  `json:"created_at"`
	StartedAt   *time.Time `json:"started_at"`
	CompletedAt *time.Time `json:"completed_at"`
	Logs        string     `json:"logs"`
}

func (e *env) printJSON(v interface{}) error {
	enc := json.NewEncoder(e.out)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func (c *client) nodes() ([]node, error) {
	var out []node
	return out, c.do("GET", "/nodes", nil, &out)
}

// nodeUptime is a node's availability (GET /nodes/uptime). Older Hubs don't have it.
type nodeUptime struct {
	NodeID     string   `json:"node_id"`
	Uptime7d   *float64 `json:"uptime_7d"`
	LastOutage *struct {
		StartedAt time.Time  `json:"started_at"`
		EndedAt   *time.Time `json:"ended_at"`
		Seconds   int64      `json:"seconds"`
		Cause     string     `json:"cause"`
		Planned   bool       `json:"planned"`
	} `json:"last_outage"`
}

// uptimes is best effort: an older Hub without the endpoint just gives no columns' worth of data.
func (c *client) uptimes() map[string]nodeUptime {
	var out struct {
		Nodes []nodeUptime `json:"nodes"`
	}
	if c.do("GET", "/nodes/uptime", nil, &out) != nil {
		return nil
	}
	m := make(map[string]nodeUptime, len(out.Nodes))
	for _, u := range out.Nodes {
		m[u.NodeID] = u
	}
	return m
}

func (c *client) projects() ([]project, error) {
	var out struct {
		Data []project `json:"data"`
	}
	return out.Data, c.do("GET", "/projects?page=1&limit=500", nil, &out)
}

// findApp finds an app by name or ID (or a unique ID prefix).
// ambiguousName is a name that is the start of more than one node's or app's name.
type ambiguousName struct {
	kind, name string
	matches    []string
}

func (e ambiguousName) Error() string {
	return fmt.Sprintf("%q could be more than one %s (%s): type more of the name", e.name, e.kind, strings.Join(e.matches, ", "))
}

func (c *client) findApp(name string) (*project, error) {
	list, err := c.projects()
	if err != nil {
		return nil, err
	}
	var prefix []project
	for i := range list {
		if list[i].Name == name || list[i].ID == name {
			return &list[i], nil
		}
		if (len(name) >= 3 && strings.HasPrefix(strings.ToLower(list[i].Name), strings.ToLower(name))) ||
			(len(name) >= 4 && strings.HasPrefix(list[i].ID, name)) {
			prefix = append(prefix, list[i])
		}
	}
	if len(prefix) == 1 {
		return &prefix[0], nil
	}
	if len(prefix) > 1 {
		matches := make([]string, len(prefix))
		for i, p := range prefix {
			matches[i] = p.Name
		}
		return nil, ambiguousName{"app", name, matches}
	}
	names := make([]string, len(list))
	for i, p := range list {
		names[i] = p.Name
	}
	return nil, fmt.Errorf("no app called %q (apps: %s)", name, strings.Join(names, ", "))
}

func (c *client) findNode(name string) (*node, error) {
	list, err := c.nodes()
	if err != nil {
		return nil, err
	}
	var loose []node
	for i := range list {
		n := list[i]
		if n.Hostname == name || n.ID == name || n.VPNIP == name {
			return &list[i], nil
		}
		// Any unambiguous start of the hostname or ID: "macbook" for
		// "MacBook-Pro.local".
		if (len(name) >= 3 && strings.HasPrefix(strings.ToLower(n.Hostname), strings.ToLower(name))) ||
			(len(name) >= 4 && strings.HasPrefix(n.ID, name)) {
			loose = append(loose, n)
		}
	}
	if len(loose) == 1 {
		return &loose[0], nil
	}
	if len(loose) > 1 {
		matches := make([]string, len(loose))
		for i, n := range loose {
			matches[i] = n.Hostname
		}
		return nil, ambiguousName{"node", name, matches}
	}
	names := make([]string, len(list))
	for i, n := range list {
		names[i] = n.Hostname
	}
	return nil, fmt.Errorf("no node called %q (nodes: %s)", name, strings.Join(names, ", "))
}

func nodeNames(list []node) map[string]string {
	m := map[string]string{}
	for _, n := range list {
		m[n.ID] = n.Hostname
	}
	return m
}

func (e *env) nodeState(n node) string {
	switch {
	case !n.Online:
		return e.paint(red, "offline")
	case n.Maintenance:
		return e.paint(yellow, "maintenance")
	default:
		return e.paint(green, "online")
	}
}

func (e *env) health(h string) string {
	switch h {
	case "healthy":
		return e.paint(green, h)
	case "unhealthy":
		return e.paint(red, h)
	case "degraded", "migrating":
		return e.paint(yellow, h)
	}
	return e.paint(dim, h)
}

func gb(b int64) string {
	return fmt.Sprintf("%.1f", float64(b)/(1<<30))
}

func ago(t time.Time) string {
	if t.IsZero() {
		return "never"
	}
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds ago", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	}
	return fmt.Sprintf("%dd ago", int(d.Hours()/24))
}

func appAddress(p project) string {
	if p.Domain == "" {
		return "-"
	}
	return p.Domain + strings.TrimSuffix(p.RoutePath, "/")
}

// --- commands ---

func (e *env) status(c *client) error {
	var stats map[string]interface{}
	if err := c.do("GET", "/stats?since="+url.QueryEscape(midnight().Format(time.RFC3339)), nil, &stats); err != nil {
		return err
	}
	var ver struct {
		Current         string `json:"current"`
		Latest          string `json:"latest"`
		UpdateAvailable bool   `json:"update_available"`
	}
	_ = c.do("GET", "/system/version", nil, &ver)
	if e.json {
		return e.printJSON(map[string]interface{}{"stats": stats, "version": ver, "hub": c.url})
	}
	num := func(k string) int { f, _ := stats[k].(float64); return int(f) }
	update := e.paint(green, "up to date")
	if ver.UpdateAvailable {
		update = e.paint(yellow, ver.Latest+" available: asdl-hub update install")
	}
	w := e.table()
	fmt.Fprintf(w, "Hub\t%s\t%s (%s)\n", c.url, ver.Current, update)
	fmt.Fprintf(w, "Nodes\t%d/%d online\t\n", num("onlineNodes"), num("nodes"))
	apps := fmt.Sprintf("%d healthy", num("healthyProjects"))
	if u := num("unhealthyProjects"); u > 0 {
		apps += ", " + e.paint(red, fmt.Sprintf("%d unhealthy", u))
	}
	fmt.Fprintf(w, "Apps\t%d\t%s\n", num("projects"), apps)
	jobs := fmt.Sprintf("%d succeeded", num("success"))
	if f := num("failed"); f > 0 {
		jobs += ", " + e.paint(red, fmt.Sprintf("%d failed", f))
	}
	if r := num("running") + num("pending"); r > 0 {
		jobs += fmt.Sprintf(", %d running or waiting", r)
	}
	fmt.Fprintf(w, "Jobs today\t%d\t%s\n", num("jobs"), jobs)
	return w.Flush()
}

func midnight() time.Time {
	y, m, d := time.Now().Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.Local)
}

func (e *env) nodes(c *client) error {
	list, err := c.nodes()
	if err != nil {
		return err
	}
	if e.json {
		return e.printJSON(list)
	}
	apps, _ := c.projects()
	count := map[string]int{}
	for _, p := range apps {
		count[p.NodeID]++
	}
	up := c.uptimes()
	w := e.table()
	fmt.Fprintln(w, "NODE\tSTATE\tARCH\tADDRESS\tAGENT\tMEMORY GB\tDISK GB\tAPPS\tJOBS\tLAST SEEN\tUPTIME 7D\tLAST OUTAGE")
	for _, n := range list {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s/%s\t%s/%s\t%d\t%s\t%s\t%s\t%s\n", n.Hostname, e.nodeState(n), orDash(n.Architecture), n.VPNIP, orDash(n.AgentVersion),
			gb(n.MemoryUsed), gb(n.MemoryTotal), gb(n.DiskUsed), gb(n.DiskTotal), count[n.ID], jobsCell(n), ago(n.LastHeartbeat),
			uptimeCell(up[n.ID]), lastOutageCell(up[n.ID]))
	}
	return w.Flush()
}

// uptimeCell is "99.37%", or "-" when the Hub has none (a node that never reported, or an older Hub).
func uptimeCell(u nodeUptime) string {
	if u.Uptime7d == nil {
		return "-"
	}
	return fmt.Sprintf("%.2f%%", *u.Uptime7d)
}

// lastOutageCell is how long the node's latest outage lasted and when it was, or "ongoing" while it is down.
func lastOutageCell(u nodeUptime) string {
	o := u.LastOutage
	if o == nil {
		return "-"
	}
	if o.EndedAt == nil {
		return "ongoing, " + duration(time.Since(o.StartedAt))
	}
	cell := duration(time.Duration(o.Seconds)*time.Second) + ", " + ago(*o.EndedAt)
	if l := outageLabel(o.Cause, o.Planned); l != "-" {
		cell += " (" + l + ")"
	}
	return cell
}

// duration is a length of time in its two largest units: "2d 3h", "4h 5m", "2m 38s", "45s".
func duration(d time.Duration) string {
	s := int64(d.Seconds())
	switch {
	case s < 60:
		return fmt.Sprintf("%ds", s)
	case s < 3600:
		return fmt.Sprintf("%dm %ds", s/60, s%60)
	case s < 86400:
		return fmt.Sprintf("%dh %dm", s/3600, s%3600/60)
	}
	return fmt.Sprintf("%dd %dh", s/86400, s%86400/3600)
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func (e *env) apps(c *client) error {
	list, err := c.projects()
	if err != nil {
		return err
	}
	if e.json {
		return e.printJSON(list)
	}
	nodes, _ := c.nodes()
	names := nodeNames(nodes)
	w := e.table()
	fmt.Fprintln(w, "APP\tNODE\tSTATUS\tHEALTH\tADDRESS\tDEPLOYED")
	for _, p := range list {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", p.Name, orDash(names[p.NodeID]), p.Status, e.health(p.HealthStatus),
			appAddress(p), ago(p.LastDeployed))
	}
	return w.Flush()
}

func (e *env) app(c *client, name string) error {
	p, err := c.findApp(name)
	if err != nil {
		return err
	}
	var plugins []struct {
		PluginID  string `json:"plugin_id"`
		Domain    string `json:"domain"`
		RoutePath string `json:"route_path"`
		HostPort  int    `json:"host_port"`
	}
	_ = c.do("GET", "/projects/"+p.ID+"/plugins", nil, &plugins)
	if e.json {
		return e.printJSON(map[string]interface{}{"app": p, "plugins": plugins})
	}
	nodes, _ := c.nodes()
	names := nodeNames(nodes)
	w := e.table()
	fmt.Fprintf(w, "App\t%s\n", p.Name)
	fmt.Fprintf(w, "ID\t%s\n", p.ID)
	node := orDash(names[p.NodeID])
	if p.Pinned {
		node += " (pinned: never moved to another node)"
	}
	fmt.Fprintf(w, "Node\t%s\n", node)
	fmt.Fprintf(w, "Status\t%s, %s\n", p.Status, e.health(p.HealthStatus))
	fmt.Fprintf(w, "Address\t%s\n", appAddress(*p))
	fmt.Fprintf(w, "Image\t%s\n", orDash(p.Image))
	fmt.Fprintf(w, "Ports\t%s\n", orDash(strings.Join(p.Ports, ", ")))
	platforms := "unknown (learned from the next deploy)"
	if len(p.Platforms) > 0 {
		platforms = strings.Join(p.Platforms, ", ")
	}
	fmt.Fprintf(w, "Platforms\t%s\n", platforms)
	fmt.Fprintf(w, "Emulate\t%t\n", p.Emulate)
	fmt.Fprintf(w, "Repository\t%s\n", orDash(p.Repository))
	fmt.Fprintf(w, "Deployed\t%s\n", ago(p.LastDeployed))
	keys := make([]string, len(p.EnvVars))
	for i, v := range p.EnvVars {
		keys[i] = v.Key
	}
	sort.Strings(keys)
	fmt.Fprintf(w, "Env vars\t%s\n", orDash(strings.Join(keys, ", ")))
	for i, pl := range plugins {
		label := ""
		if i == 0 {
			label = "Plugins"
		}
		extra := ""
		if pl.Domain != "" {
			extra = " (" + pl.Domain + strings.TrimSuffix(pl.RoutePath, "/") + ")"
		}
		fmt.Fprintf(w, "%s\t%s%s\n", label, pl.PluginID, extra)
	}
	return w.Flush()
}

func (e *env) deploy(c *client, name string) error {
	p, err := c.findApp(name)
	if err != nil {
		return err
	}
	var res struct {
		JobID string `json:"job_id"`
	}
	if err := c.do("POST", "/projects/"+p.ID+"/redeploy", nil, &res); err != nil {
		return err
	}
	fmt.Fprintf(e.out, "Deploying %s…\n", p.Name)
	return e.follow(c, res.JobID, 10*time.Minute, false)
}

func (e *env) move(c *client, app, to string) error {
	m, err := e.startMove(c, app, to)
	if err != nil || m == nil {
		return err
	}
	fmt.Fprintf(e.out, "Moving %s to %s…\n", m.app, m.node)
	if m.jobID == "" {
		fmt.Fprintln(e.out, "Started; follow it with `asdl-hub jobs`.")
		return nil
	}
	return e.follow(c, m.jobID, 10*time.Minute, false)
}

// startedMove is a move the Hub has accepted: the app, where it goes, and the deploy job doing it.
type startedMove struct {
	app, node, nodeID, jobID string
	started                  time.Time
}

// startMove asks the Hub to move app to the node named to (the best match when empty). It returns nil, nil when
// the app already runs there.
func (e *env) startMove(c *client, app, to string) (*startedMove, error) {
	p, err := c.findApp(app)
	if err != nil {
		return nil, err
	}
	if to == "" {
		to, err = e.suggestNode(c, p)
		if err != nil {
			return nil, err
		}
	}
	n, err := c.findNode(to)
	if err != nil {
		return nil, err
	}
	if n.ID == p.NodeID {
		fmt.Fprintf(e.out, "%s already runs on %s.\n", p.Name, n.Hostname)
		return nil, nil
	}
	var res map[string]interface{}
	if err := c.do("POST", "/migrations", map[string]string{"project_id": p.ID, "target_node_id": n.ID}, &res); err != nil {
		return nil, fmt.Errorf("%s: %w", p.Name, err)
	}
	jobID, _ := res["start_job_id"].(string)
	if jobID == "" {
		if m, ok := res["migration"].(map[string]interface{}); ok {
			jobID, _ = m["job_id"].(string)
		}
	}
	return &startedMove{app: p.Name, node: n.Hostname, nodeID: n.ID, jobID: jobID, started: time.Now()}, nil
}

// moveMany moves several apps at once: every move is handed to the Hub first, so each target node runs as many
// side by side as its parallel jobs setting allows, then it waits for all of them and reports each as it ends.
// With to empty each app goes to its own best node.
func (e *env) moveMany(c *client, apps []string, to string) error {
	var moves []*startedMove
	var failed []string
	for _, a := range apps {
		m, err := e.startMove(c, a, to)
		if err != nil {
			fmt.Fprintln(e.out, e.paint(red, "✗ "+err.Error()))
			failed = append(failed, a)
			continue
		}
		if m != nil {
			moves = append(moves, m)
		}
	}
	if len(moves) == 0 {
		if len(failed) > 0 {
			return fmt.Errorf("%d move(s) could not start", len(failed))
		}
		return nil
	}

	// Say how many each target runs at once, so a queue isn't mistaken for a hang.
	perNode := map[string]int{}
	for _, m := range moves {
		perNode[m.nodeID]++
	}
	nodes, _ := c.nodes()
	for _, n := range nodes {
		count := perNode[n.ID]
		if count == 0 {
			continue
		}
		at := jobsCell(n)
		switch {
		case at == "-" || at == "1 (old agent)" || at == "1":
			at = "one at a time"
		default:
			at = "up to " + at + " at a time"
		}
		fmt.Fprintf(e.out, "Moving %d app(s) to %s, %s…\n", count, n.Hostname, at)
	}

	deadline := time.Now().Add(15 * time.Minute)
	pending := moves
	for len(pending) > 0 && time.Now().Before(deadline) {
		time.Sleep(1500 * time.Millisecond)
		var still []*startedMove
		for _, m := range pending {
			if m.jobID == "" {
				fmt.Fprintf(e.out, "• %s → %s started; follow it with `asdl-hub jobs`\n", m.app, m.node)
				continue
			}
			var j job
			if err := c.do("GET", "/jobs/"+m.jobID, nil, &j); err != nil {
				still = append(still, m)
				continue
			}
			switch j.Status {
			case "completed":
				fmt.Fprintln(e.out, e.paint(green, fmt.Sprintf("✓ %s moved to %s (%s)", m.app, m.node, time.Since(m.started).Round(time.Second))))
			case "failed", "cancelled":
				fmt.Fprintln(e.out, e.paint(red, fmt.Sprintf("✗ %s did not move to %s: job %s (see `asdl-hub job %s`)", m.app, m.node, j.Status, short(m.jobID))))
				failed = append(failed, m.app)
			default:
				still = append(still, m)
			}
		}
		pending = still
	}
	for _, m := range pending {
		fmt.Fprintf(e.out, "… %s is still moving; follow it with `asdl-hub job %s`\n", m.app, short(m.jobID))
	}
	if len(failed) > 0 {
		return fmt.Errorf("%d of %d move(s) failed", len(failed), len(apps))
	}
	if len(pending) > 0 {
		return fmt.Errorf("%d move(s) still running after 15 minutes", len(pending))
	}
	return nil
}

func (e *env) restart(c *client, name string) error {
	p, err := c.findApp(name)
	if err != nil {
		return err
	}
	if p.NodeID == "" {
		return fmt.Errorf("%s isn't running on any node", p.Name)
	}
	var res struct {
		JobID string `json:"job_id"`
	}
	if err := c.do("POST", "/nodes/"+p.NodeID+"/containers/"+url.PathEscape(p.Name)+"/restart", nil, &res); err != nil {
		return err
	}
	fmt.Fprintf(e.out, "Restarting %s…\n", p.Name)
	return e.follow(c, res.JobID, 2*time.Minute, false)
}

// logs prints an app's recent logs; with follow it keeps printing new lines as they come (for up to 10 minutes).
func (e *env) logs(c *client, name string, lines int, follow bool) error {
	p, err := c.findApp(name)
	if err != nil {
		return err
	}
	if p.NodeID == "" {
		return fmt.Errorf("%s isn't running on any node", p.Name)
	}
	var res struct {
		JobID string `json:"job_id"`
	}
	path := fmt.Sprintf("/nodes/%s/containers/%s/logs?lines=%d", p.NodeID, url.PathEscape(p.Name), lines)
	if follow {
		path += "&follow=1"
	}
	if err := c.do("POST", path, nil, &res); err != nil {
		return err
	}
	if follow {
		return e.followJob(c, res.JobID)
	}
	return e.follow(c, res.JobID, time.Minute, true)
}

// follow waits for a job and prints its output (quiet: only the output).
func (e *env) follow(c *client, jobID string, timeout time.Duration, quiet bool) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		time.Sleep(1500 * time.Millisecond)
		var j job
		if err := c.do("GET", "/jobs/"+jobID, nil, &j); err != nil {
			return err
		}
		switch j.Status {
		case "completed", "failed", "cancelled":
			var l struct {
				Logs string `json:"logs"`
			}
			_ = c.do("GET", "/jobs/"+jobID+"/logs", nil, &l)
			out := JobOutput(l.Logs)
			if quiet {
				if out != "" {
					fmt.Fprintln(e.out, out)
				}
			} else if j.Status != "completed" && out != "" {
				fmt.Fprintln(e.out, out)
			}
			if j.Status != "completed" {
				return fmt.Errorf("job %s %s (see `asdl-hub job %s`)", short(jobID), j.Status, short(jobID))
			}
			if !quiet {
				fmt.Fprintln(e.out, e.paint(green, "Done."))
			}
			return nil
		}
	}
	return fmt.Errorf("still running after %s; follow it with `asdl-hub job %s`", timeout, short(jobID))
}

func short(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

var jobOutRe = regexp.MustCompile(`(?s)\nSTDOUT:\n(.*?)(?:\nSTDERR:\n(.*))?$`)

// JobOutput returns what a job printed: the agent's final STDOUT/STDERR
// copy, or else the streamed part between its header and footer.
func JobOutput(logs string) string {
	if i := strings.Index(logs, "\nCompleted at:"); i >= 0 {
		if m := jobOutRe.FindStringSubmatch(logs[i:]); m != nil {
			parts := []string{}
			for _, s := range m[1:] {
				if s = strings.TrimRight(s, "\n "); s != "" {
					parts = append(parts, s)
				}
			}
			return strings.Join(parts, "\n")
		}
	}
	body := logs
	if i := strings.Index(body, "====================================\n\n"); i >= 0 {
		body = body[i+len("====================================\n\n"):]
	}
	if i := strings.Index(body, "\n====================================\nCompleted at:"); i >= 0 {
		body = body[:i]
	}
	return strings.TrimRight(body, "\n ")
}

func (e *env) maintenance(c *client, name string, on bool) error {
	n, err := c.findNode(name)
	if err != nil {
		return err
	}
	var res struct {
		Moving []string `json:"moving"`
		Stays  []string `json:"stays"`
	}
	if err := c.do("PUT", "/nodes/"+n.ID+"/maintenance", map[string]bool{"enabled": on}, &res); err != nil {
		return err
	}
	if e.json {
		return e.printJSON(res)
	}
	if !on {
		fmt.Fprintf(e.out, "%s is out of maintenance and takes apps again.\n", n.Hostname)
		return nil
	}
	fmt.Fprintf(e.out, "%s is in maintenance: it takes no new apps.\n", n.Hostname)
	for _, m := range res.Moving {
		fmt.Fprintf(e.out, "  moving  %s\n", m)
	}
	for _, s := range res.Stays {
		fmt.Fprintf(e.out, "  %s    %s (no other node can take it)\n", e.paint(yellow, "stays"), s)
	}
	return nil
}

func (e *env) jobs(c *client, n int) error {
	var res struct {
		Data []job `json:"data"`
	}
	if err := c.do("GET", fmt.Sprintf("/jobs?page=1&limit=%d", n), nil, &res); err != nil {
		return err
	}
	if e.json {
		return e.printJSON(res.Data)
	}
	nodes, _ := c.nodes()
	names := nodeNames(nodes)
	w := e.table()
	fmt.Fprintln(w, "JOB\tTYPE\tSTATUS\tNODE\tCREATED\tTOOK")
	for _, j := range res.Data {
		took := "-"
		if j.StartedAt != nil && j.CompletedAt != nil {
			took = j.CompletedAt.Sub(*j.StartedAt).Round(100 * time.Millisecond).String()
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", short(j.ID), j.Type, e.jobStatus(j.Status), orDash(names[j.NodeID]), ago(j.CreatedAt), took)
	}
	return w.Flush()
}

func (e *env) jobStatus(s string) string {
	switch s {
	case "completed":
		return e.paint(green, s)
	case "failed", "cancelled":
		return e.paint(red, s)
	}
	return e.paint(yellow, s)
}

func (e *env) job(c *client, id string) error {
	// Accept the short IDs `jobs` prints.
	if len(id) < 36 {
		var res struct {
			Data []job `json:"data"`
		}
		if err := c.do("GET", "/jobs?page=1&limit=200", nil, &res); err != nil {
			return err
		}
		for _, j := range res.Data {
			if strings.HasPrefix(j.ID, id) {
				id = j.ID
				break
			}
		}
	}
	var j job
	if err := c.do("GET", "/jobs/"+id, nil, &j); err != nil {
		return err
	}
	var l struct {
		Logs string `json:"logs"`
	}
	_ = c.do("GET", "/jobs/"+id+"/logs", nil, &l)
	if e.json {
		j.Logs = l.Logs
		return e.printJSON(j)
	}
	nodes, _ := c.nodes()
	w := e.table()
	fmt.Fprintf(w, "Job\t%s\n", j.ID)
	fmt.Fprintf(w, "Type\t%s\n", j.Type)
	fmt.Fprintf(w, "Status\t%s (exit code %d)\n", e.jobStatus(j.Status), j.ExitCode)
	fmt.Fprintf(w, "Node\t%s\n", orDash(nodeNames(nodes)[j.NodeID]))
	fmt.Fprintf(w, "Created\t%s\n", j.CreatedAt.Local().Format("2006-01-02 15:04:05"))
	w.Flush()
	if out := JobOutput(l.Logs); out != "" {
		fmt.Fprintln(e.out)
		fmt.Fprintln(e.out, out)
	}
	return nil
}

type channel struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	Type       string     `json:"type"`
	Events     []string   `json:"events"`
	Enabled    bool       `json:"enabled"`
	LastSentAt *time.Time `json:"last_sent_at"`
	LastError  string     `json:"last_error"`
}

func (e *env) notifyList(c *client) error {
	var list []channel
	if err := c.do("GET", "/notifications", nil, &list); err != nil {
		return err
	}
	if e.json {
		return e.printJSON(list)
	}
	if len(list) == 0 {
		fmt.Fprintln(e.out, "No notification channels. Add one in the dashboard: Plugins → Notifications.")
		return nil
	}
	w := e.table()
	fmt.Fprintln(w, "CHANNEL\tPLUGIN\tON\tEVENTS\tLAST SENT\tLAST ERROR")
	for _, ch := range list {
		on := e.paint(green, "yes")
		if !ch.Enabled {
			on = e.paint(dim, "no ")
		}
		last := "never"
		if ch.LastSentAt != nil {
			last = ago(*ch.LastSentAt)
		}
		errText := "-"
		if ch.LastError != "" {
			errText = e.paint(red, truncate(ch.LastError, 50))
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%d\t%s\t%s\n", ch.Name, ch.Type, on, len(ch.Events), last, errText)
	}
	return w.Flush()
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

func (e *env) notifyTest(c *client, name string) error {
	var list []channel
	if err := c.do("GET", "/notifications", nil, &list); err != nil {
		return err
	}
	for _, ch := range list {
		if strings.EqualFold(ch.Name, name) || ch.ID == name {
			if err := c.do("POST", "/notifications/"+ch.ID+"/test", nil, nil); err != nil {
				return fmt.Errorf("%s: %v", ch.Name, err)
			}
			fmt.Fprintf(e.out, "Test sent to %s.\n", ch.Name)
			return nil
		}
	}
	return fmt.Errorf("no notification channel called %q (see `asdl-hub notify`)", name)
}

type versionInfo struct {
	Current         string `json:"current"`
	Latest          string `json:"latest"`
	UpdateAvailable bool   `json:"update_available"`
	CanUpdate       bool   `json:"can_update"`
	ReleaseURL      string `json:"release_url"`
	CheckError      string `json:"check_error"`
	Upgrading       string `json:"upgrading"`
	WaitingForJobs  int    `json:"waiting_for_jobs"`
}

func (e *env) updateStatus(c *client) error {
	var v versionInfo
	if err := c.do("GET", "/system/version?refresh=1", nil, &v); err != nil {
		return err
	}
	if e.json {
		return e.printJSON(v)
	}
	switch {
	case v.Upgrading != "" && v.WaitingForJobs > 0:
		fmt.Fprintf(e.out, "Running %s; updating to %s once %d job(s) finish.\n", v.Current, v.Upgrading, v.WaitingForJobs)
	case v.Upgrading != "":
		fmt.Fprintf(e.out, "Running %s; updating to %s now.\n", v.Current, v.Upgrading)
	case v.CheckError != "":
		fmt.Fprintf(e.out, "Running %s; couldn't check for updates: %s\n", v.Current, v.CheckError)
	case v.UpdateAvailable:
		fmt.Fprintf(e.out, "%s is available (running %s): %s\nInstall it with `asdl-hub update install`.\n", v.Latest, v.Current, v.ReleaseURL)
	default:
		fmt.Fprintf(e.out, "Running %s, the latest release.\n", v.Current)
	}
	return nil
}

func (e *env) updateInstall(c *client, now bool) error {
	var v versionInfo
	if err := c.do("GET", "/system/version?refresh=1", nil, &v); err != nil {
		return err
	}
	if !v.UpdateAvailable {
		fmt.Fprintf(e.out, "Running %s, the latest release.\n", v.Current)
		return nil
	}
	path := "/system/update"
	if now {
		path += "?now=1"
	}
	var started struct {
		WaitingForJobs int `json:"waiting_for_jobs"`
	}
	if err := c.do("POST", path, nil, &started); err != nil {
		return err
	}
	deadline := time.Now().Add(5 * time.Minute)
	if started.WaitingForJobs > 0 {
		// The Hub restarts once they finish, so agents don't lose a job's result to the restart.
		fmt.Fprintf(e.out, "Waiting for %d running or queued job(s) to finish, then installing %s (at most 30 minutes; --now skips the wait)…\n",
			started.WaitingForJobs, v.Latest)
		deadline = time.Now().Add(36 * time.Minute)
	} else {
		fmt.Fprintf(e.out, "Installing %s (the Hub restarts; this takes a minute)…\n", v.Latest)
	}
	for time.Now().Before(deadline) {
		time.Sleep(5 * time.Second)
		var now versionInfo
		if c.do("GET", "/system/version", nil, &now) == nil && now.Current == v.Latest {
			fmt.Fprintln(e.out, e.paint(green, "Now running "+now.Current+"."))
			return nil
		}
	}
	return fmt.Errorf("the Hub isn't on %s yet; check `asdl-hub update` and `journalctl -u asdl-hub` on its server", v.Latest)
}

func (e *env) whoami(c *client) error {
	var me struct {
		Username string `json:"username"`
		Role     string `json:"role"`
	}
	if err := c.do("GET", "/auth/me", nil, &me); err != nil {
		return err
	}
	fmt.Fprintf(e.out, "%s (%s) on %s, using %s\n", me.Username, me.Role, c.url, c.where)
	return nil
}

// restoreHistory gives a node the history of the removed node that looks like the same machine.
func (e *env) restoreHistory(c *client, name string) error {
	n, err := c.findNode(name)
	if err != nil {
		return err
	}
	var removed []struct {
		ID       string `json:"id"`
		Hostname string `json:"hostname"`
		NodeID   string `json:"node_id"`
		Jobs     int    `json:"jobs"`
		Outages  int    `json:"outages"`
	}
	if err := c.do("GET", "/nodes/removed", nil, &removed); err != nil {
		return err
	}
	for _, r := range removed {
		if r.NodeID != n.ID {
			continue
		}
		if err := c.do("POST", "/nodes/"+n.ID+"/restore-history", map[string]string{"removed_id": r.ID}, nil); err != nil {
			return err
		}
		fmt.Fprintf(e.out, "%s has its history back: %d jobs, %d outages, its graphs and the date it was first added.\n", n.Hostname, r.Jobs, r.Outages)
		return nil
	}
	return fmt.Errorf("no node called %s was removed before this one was added", n.Hostname)
}

// removeNode forgets a node. The Hub has an online node's agent uninstall itself first, unless keepAgent.
func (e *env) removeNode(c *client, name string, yes, keepAgent bool) error {
	n, err := c.findNode(name)
	if err != nil {
		return err
	}
	if !yes {
		if !term.IsTerminal(int(os.Stdin.Fd())) {
			return usageError{"add --yes to remove a node without a prompt"}
		}
		state := "offline"
		if n.Online {
			state = "ONLINE: its agent will be uninstalled from the machine"
			if keepAgent {
				state = "ONLINE: its agent will be cut off from the Hub"
			}
		}
		fmt.Fprintf(e.out, "Remove %s (%s, %s)? Its WireGuard access and keys go; its history stays for if you add it again. [y/N] ", n.Hostname, n.VPNIP, state)
		var answer string
		fmt.Fscanln(os.Stdin, &answer)
		if a := strings.ToLower(strings.TrimSpace(answer)); a != "y" && a != "yes" {
			fmt.Fprintln(e.out, "Nothing removed.")
			return nil
		}
	}
	path := "/nodes/" + n.ID
	if n.Online && !keepAgent {
		path += "?uninstall=true"
		fmt.Fprintln(e.out, "Uninstalling the agent; this can take up to 45 seconds...")
		// Longer than the Hub waits for the agent.
		slow := *c
		slow.http = &http.Client{Timeout: 90 * time.Second}
		c = &slow
	}
	var res struct {
		Uninstalled bool   `json:"uninstalled"`
		Note        string `json:"uninstall_note"` // older Hubs send neither
	}
	if err := c.do("DELETE", path, nil, &res); err != nil {
		return err
	}
	if res.Uninstalled {
		fmt.Fprintf(e.out, "Removed %s and uninstalled its agent. Docker, other containers and app data are still on the machine.\n", n.Hostname)
		return nil
	}
	if res.Note == "" {
		res.Note = "The agent is still on the machine. To remove it from the machine: sudo asdl-agent uninstall"
	}
	fmt.Fprintf(e.out, "Removed %s.\n%s\n", n.Hostname, res.Note)
	return nil
}

// nodeSet changes a node's settings from key=value pairs. Only parallel-jobs exists so far: how many jobs the node
// runs at once, 1 to 8, 1 for one after another, or "auto" for what its hardware suggests.
func (e *env) nodeSet(c *client, name string, pairs []string) error {
	n, err := c.findNode(name)
	if err != nil {
		return err
	}
	if len(pairs) == 0 {
		return usageError{"expected asdl-hub node set <node> parallel-jobs=N|auto"}
	}
	for _, p := range pairs {
		key, value, ok := strings.Cut(p, "=")
		if !ok {
			return usageError{fmt.Sprintf("expected key=value, got %q", p)}
		}
		switch strings.ReplaceAll(strings.ToLower(key), "_", "-") {
		case "parallel-jobs", "parallel", "jobs":
			jobs := 0 // the Hub's recommendation for the node's hardware
			if value != "auto" {
				jobs, err = strconv.Atoi(value)
				if err != nil || jobs < 1 || jobs > 8 {
					return usageError{fmt.Sprintf("parallel-jobs must be a number from 1 to 8, or auto; got %q", value)}
				}
			}
			var res struct {
				ParallelJobs            int  `json:"parallel_jobs"`
				RecommendedParallelJobs int  `json:"recommended_parallel_jobs"`
				AgentSupportsParallel   bool `json:"agent_supports_parallel"`
			}
			body := map[string]int{"parallel_jobs": jobs}
			if err := c.do("PUT", "/nodes/"+n.ID+"/parallel-jobs", body, &res); err != nil {
				return err
			}
			if e.json {
				return e.printJSON(res)
			}
			what := fmt.Sprintf("%d jobs at once", res.ParallelJobs)
			if res.ParallelJobs == 1 {
				what = "one job at a time"
			}
			fmt.Fprintf(e.out, "%s now runs %s (recommended for its hardware: %d).\n", n.Hostname, what, res.RecommendedParallelJobs)
			if !res.AgentSupportsParallel && res.ParallelJobs > 1 {
				fmt.Fprintf(e.out, "Its agent (%s) runs one job at a time until it is updated.\n", orDash(n.AgentVersion))
			}
		default:
			return usageError{fmt.Sprintf("unknown node setting %q (there is parallel-jobs)", key)}
		}
	}
	return nil
}
