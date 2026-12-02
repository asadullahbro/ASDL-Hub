package mcp

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"
)

type tool struct {
	name, scope, desc string
	props             map[string]any
	required          []string
	readOnly          bool
	destructive       bool
	run               func(*call) (any, error)
}

func findTool(name string) *tool {
	for i := range tools {
		if tools[i].name == name {
			return &tools[i]
		}
	}
	return nil
}

type call struct {
	s    *Server
	who  *Caller
	args map[string]any
	app  string // for the log
}

func (c *call) str(k string) string {
	s, _ := c.args[k].(string)
	return strings.TrimSpace(s)
}
func (c *call) num(k string, def, lo, hi int) int {
	n := def
	if f, ok := c.args[k].(float64); ok {
		n = int(f)
	}
	if n < lo {
		n = lo
	}
	if n > hi {
		n = hi
	}
	return n
}
func (c *call) flag(k string) bool { b, _ := c.args[k].(bool); return b }

// send runs a request against the Hub's API. Reads use a viewer, anything that changes something an operator.
func (c *call) send(method, path string, body any, out any) error {
	role := "viewer"
	if method != "GET" {
		role = "operator"
	}
	status, data := c.s.Dispatch(role, "mcp:"+c.who.Name, method, path, body)
	if status >= 300 {
		var e struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(data, &e)
		if e.Error == "" {
			e.Error = fmt.Sprintf("the Hub answered %d", status)
		}
		return errors.New(e.Error)
	}
	if out != nil {
		return json.Unmarshal(data, out)
	}
	return nil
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
	LastDeployed time.Time `json:"last_deployed"`
	EnvVars      []struct {
		Key string `json:"key"`
	} `json:"env_vars"`
}

type node struct {
	ID            string    `json:"id"`
	Hostname      string    `json:"hostname"`
	VPNIP         string    `json:"vpn_ip"`
	Online        bool      `json:"online"`
	Status        string    `json:"status"`
	Maintenance   bool      `json:"maintenance"`
	HealthScore   int       `json:"health_score"`
	CPUCores      int       `json:"cpu_cores"`
	MemoryTotal   int64     `json:"memory_total"`
	MemoryUsed    int64     `json:"memory_used"`
	DiskTotal     int64     `json:"disk_total"`
	DiskUsed      int64     `json:"disk_used"`
	Load1         float64   `json:"load_avg_1"`
	AgentVersion  string    `json:"agent_version"`
	LastHeartbeat time.Time `json:"last_heartbeat"`
	ParallelJobs  int       `json:"parallel_jobs"`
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
	Payload     *struct {
		ContainerName string `json:"container_name"`
	} `json:"payload"`
}

func (c *call) projects() ([]project, error) {
	var out struct {
		Data []project `json:"data"`
	}
	if err := c.send("GET", "/projects?page=1&limit=500", nil, &out); err != nil {
		return nil, err
	}
	var keep []project
	for _, p := range out.Data {
		if c.who.AppAllowed(p.Name) {
			keep = append(keep, p)
		}
	}
	return keep, nil
}

func (c *call) nodes() ([]node, error) {
	var out []node
	return out, c.send("GET", "/nodes", nil, &out)
}

// findApp: exact name or ID first, then an unambiguous start of the name. Apps this token may not see don't exist.
func (c *call) findApp(name string) (*project, error) {
	if name == "" {
		return nil, errors.New("app is required")
	}
	list, err := c.projects()
	if err != nil {
		return nil, err
	}
	var near []project
	for i := range list {
		if strings.EqualFold(list[i].Name, name) || list[i].ID == name {
			c.app = list[i].Name
			return &list[i], nil
		}
		if len(name) >= 3 && strings.HasPrefix(strings.ToLower(list[i].Name), strings.ToLower(name)) {
			near = append(near, list[i])
		}
	}
	if len(near) == 1 {
		c.app = near[0].Name
		return &near[0], nil
	}
	names := make([]string, 0, len(list))
	for _, p := range list {
		names = append(names, p.Name)
	}
	if len(near) > 1 {
		return nil, fmt.Errorf("%q could mean several apps; use the full name", name)
	}
	return nil, fmt.Errorf("no app called %q. Apps: %s", name, strings.Join(names, ", "))
}

func (c *call) findNode(name string) (*node, error) {
	list, err := c.nodes()
	if err != nil {
		return nil, err
	}
	var near []node
	for i := range list {
		if strings.EqualFold(list[i].Hostname, name) || list[i].ID == name {
			return &list[i], nil
		}
		if len(name) >= 3 && strings.Contains(strings.ToLower(list[i].Hostname), strings.ToLower(name)) {
			near = append(near, list[i])
		}
	}
	if len(near) == 1 {
		return &near[0], nil
	}
	names := make([]string, 0, len(list))
	for _, n := range list {
		names = append(names, n.Hostname)
	}
	if len(near) > 1 {
		return nil, fmt.Errorf("%q could mean several nodes; use the full name", name)
	}
	return nil, fmt.Errorf("no node called %q. Nodes: %s", name, strings.Join(names, ", "))
}

func pct(used, total int64) any {
	if total <= 0 {
		return nil
	}
	return int(used * 100 / total)
}

func nodeView(n node) map[string]any {
	return map[string]any{"name": n.Hostname, "online": n.Online, "status": n.Status, "maintenance": n.Maintenance, "health_score": n.HealthScore,
		"cpu_cores": n.CPUCores, "load_1m": n.Load1, "memory_percent": pct(n.MemoryUsed, n.MemoryTotal), "disk_percent": pct(n.DiskUsed, n.DiskTotal),
		"agent_version": n.AgentVersion, "last_heartbeat": n.LastHeartbeat, "parallel_jobs": n.ParallelJobs}
}

func appView(p project, nodes map[string]string) map[string]any {
	return map[string]any{"name": p.Name, "domain": p.Domain + strings.TrimSuffix(p.RoutePath, "/"), "node": nodes[p.NodeID], "status": p.Status,
		"health": p.HealthStatus, "image": p.Image, "pinned": p.Pinned, "last_deployed": p.LastDeployed}
}

func nodeNames(ns []node) map[string]string {
	m := map[string]string{}
	for _, n := range ns {
		m[n.ID] = n.Hostname
	}
	return m
}

var jobOutRe = regexp.MustCompile(`(?s)\nSTDOUT:\n(.*?)(?:\nSTDERR:\n(.*))?$`)

// jobOutput is what a job printed, without the bookkeeping the agent adds around it, and no more than the last 8000 characters.
func jobOutput(logs string) string {
	if i := strings.Index(logs, "\nCompleted at:"); i >= 0 {
		if m := jobOutRe.FindStringSubmatch(logs[i:]); m != nil {
			var parts []string
			for _, s := range m[1:] {
				if s = strings.TrimRight(s, "\n "); s != "" {
					parts = append(parts, s)
				}
			}
			logs = strings.Join(parts, "\n")
		}
	}
	if len(logs) > 8000 {
		logs = "…" + logs[len(logs)-8000:]
	}
	return logs
}

// wait follows a job until it ends or the time is up. A job that is still running is not an error.
func (c *call) wait(jobID string, max time.Duration) (map[string]any, error) {
	if jobID == "" {
		return nil, errors.New("the Hub did not start a job")
	}
	deadline := time.Now().Add(max)
	for {
		var j job
		if err := c.send("GET", "/jobs/"+url.PathEscape(jobID), nil, &j); err != nil {
			return nil, err
		}
		done := j.Status == "completed" || j.Status == "failed" || j.Status == "cancelled"
		if done || time.Now().After(deadline) {
			res := map[string]any{"job": jobID, "status": j.Status, "finished": done}
			if c.who.Has("logs") {
				var l struct {
					Logs string `json:"logs"`
				}
				if c.send("GET", "/jobs/"+url.PathEscape(jobID)+"/logs", nil, &l) == nil {
					res["output"] = jobOutput(l.Logs)
				}
			}
			if !done {
				res["note"] = "still running; check it with get_job"
			} else if j.Status != "completed" {
				return res, fmt.Errorf("the job %s: %v", j.Status, res["output"])
			}
			return res, nil
		}
		time.Sleep(c.s.Poll)
	}
}

func (c *call) running(p *project) error {
	if p.NodeID == "" {
		return fmt.Errorf("%s isn't running on any node", p.Name)
	}
	return nil
}

func str(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }
func integer(desc string) map[string]any {
	return map[string]any{"type": "integer", "description": desc}
}
func boolean(desc string) map[string]any {
	return map[string]any{"type": "boolean", "description": desc}
}

var tools = []tool{
	{name: "hub_status", scope: "read", readOnly: true, desc: "Start here. How many nodes are online, which apps are unhealthy or down, and the latest failed jobs.",
		run: func(c *call) (any, error) {
			ns, err := c.nodes()
			if err != nil {
				return nil, err
			}
			ps, err := c.projects()
			if err != nil {
				return nil, err
			}
			names := nodeNames(ns)
			online := 0
			down, bad := []any{}, []any{}
			for _, n := range ns {
				if n.Online {
					online++
				} else {
					down = append(down, n.Hostname)
				}
			}
			byStatus := map[string]int{}
			for _, p := range ps {
				byStatus[p.Status]++
				if p.HealthStatus != "" && p.HealthStatus != "healthy" || p.Status != "running" {
					bad = append(bad, appView(p, names))
				}
			}
			var jobs struct {
				Data []job `json:"data"`
			}
			failed := []any{}
			if c.send("GET", "/jobs?page=1&limit=40", nil, &jobs) == nil {
				for _, j := range jobs.Data {
					if j.Status == "failed" && len(failed) < 5 && c.jobAllowed(j) {
						failed = append(failed, map[string]any{"job": j.ID, "type": j.Type, "app": jobApp(j), "at": j.CreatedAt})
					}
				}
			}
			return map[string]any{"nodes_online": online, "nodes_total": len(ns), "nodes_offline": down, "apps": len(ps), "apps_by_status": byStatus,
				"apps_needing_attention": bad, "recent_failed_jobs": failed}, nil
		}},
	{name: "list_nodes", scope: "read", readOnly: true, desc: "The nodes: online or not, maintenance, load, memory and disk use, agent version.",
		run: func(c *call) (any, error) {
			ns, err := c.nodes()
			if err != nil {
				return nil, err
			}
			out := []any{}
			for _, n := range ns {
				out = append(out, nodeView(n))
			}
			return out, nil
		}},
	{name: "list_apps", scope: "read", readOnly: true, desc: "The apps: where each runs, its status and health, image and last deploy.",
		run: func(c *call) (any, error) {
			ps, err := c.projects()
			if err != nil {
				return nil, err
			}
			ns, _ := c.nodes()
			out := []any{}
			for _, p := range ps {
				out = append(out, appView(p, nodeNames(ns)))
			}
			return out, nil
		}},
	{name: "get_app", scope: "read", readOnly: true, props: map[string]any{"app": str("app name")}, required: []string{"app"},
		desc: "One app in detail: where it runs, ports, repository and the NAMES of its environment variables (values are never shown).",
		run: func(c *call) (any, error) {
			p, err := c.findApp(c.str("app"))
			if err != nil {
				return nil, err
			}
			ns, _ := c.nodes()
			v := appView(*p, nodeNames(ns))
			keys := []string{}
			for _, e := range p.EnvVars {
				keys = append(keys, e.Key)
			}
			sort.Strings(keys)
			v["ports"], v["repository"], v["env_variable_names"] = p.Ports, p.Repository, keys
			return v, nil
		}},
	{name: "list_jobs", scope: "read", readOnly: true, props: map[string]any{"limit": integer("1 to 50, default 15")}, desc: "Recent jobs (deploys, restarts, moves, snapshots) and how they ended.",
		run: func(c *call) (any, error) {
			var res struct {
				Data []job `json:"data"`
			}
			if err := c.send("GET", fmt.Sprintf("/jobs?page=1&limit=%d", 200), nil, &res); err != nil {
				return nil, err
			}
			n := c.num("limit", 15, 1, 50)
			ns, _ := c.nodes()
			names := nodeNames(ns)
			out := []any{}
			for _, j := range res.Data {
				if len(out) >= n {
					break
				}
				if c.jobAllowed(j) {
					out = append(out, jobView(j, names))
				}
			}
			return out, nil
		}},
	{name: "get_job", scope: "read", readOnly: true, props: map[string]any{"id": str("job id from list_jobs")}, required: []string{"id"},
		desc: "One job's status. With the logs scope it also includes what the job printed.",
		run: func(c *call) (any, error) {
			id := c.str("id")
			if id == "" {
				return nil, errors.New("id is required")
			}
			var j job
			if err := c.send("GET", "/jobs/"+url.PathEscape(id), nil, &j); err != nil {
				return nil, err
			}
			if !c.jobAllowed(j) {
				return nil, errors.New("no such job")
			}
			ns, _ := c.nodes()
			v := jobView(j, nodeNames(ns))
			if c.who.Has("logs") {
				var l struct {
					Logs string `json:"logs"`
				}
				if c.send("GET", "/jobs/"+url.PathEscape(id)+"/logs", nil, &l) == nil {
					v["output"] = jobOutput(l.Logs)
				}
			}
			return v, nil
		}},
	{name: "app_logs", scope: "logs", readOnly: true, props: map[string]any{"app": str("app name"), "lines": integer("10 to 300, default 100")}, required: []string{"app"},
		desc: "The last lines of an app's container logs.",
		run: func(c *call) (any, error) {
			p, err := c.findApp(c.str("app"))
			if err != nil {
				return nil, err
			}
			if err := c.running(p); err != nil {
				return nil, err
			}
			var res struct {
				JobID string `json:"job_id"`
			}
			path := fmt.Sprintf("/nodes/%s/containers/%s/logs?lines=%d", url.PathEscape(p.NodeID), url.PathEscape(p.Name), c.num("lines", 100, 10, 300))
			if err := c.send("POST", path, nil, &res); err != nil {
				return nil, err
			}
			out, err := c.wait(res.JobID, 30*time.Second)
			if err != nil {
				return nil, err
			}
			if s, ok := out["output"].(string); ok {
				return s, nil
			}
			return out, nil
		}},
	{name: "restart_app", scope: "restart", destructive: true, props: map[string]any{"app": str("app name")}, required: []string{"app"},
		desc: "Restart an app's container. It is briefly down.",
		run: func(c *call) (any, error) {
			p, err := c.findApp(c.str("app"))
			if err != nil {
				return nil, err
			}
			if err := c.running(p); err != nil {
				return nil, err
			}
			var res struct {
				JobID string `json:"job_id"`
			}
			if err := c.send("POST", "/nodes/"+url.PathEscape(p.NodeID)+"/containers/"+url.PathEscape(p.Name)+"/restart", nil, &res); err != nil {
				return nil, err
			}
			return c.wait(res.JobID, 45*time.Second)
		}},
	{name: "deploy_app", scope: "deploy", destructive: true, props: map[string]any{"app": str("app name")}, required: []string{"app"},
		desc: "Redeploy an app with its current image.",
		run: func(c *call) (any, error) {
			p, err := c.findApp(c.str("app"))
			if err != nil {
				return nil, err
			}
			var res struct {
				JobID string `json:"job_id"`
			}
			if err := c.send("POST", "/projects/"+url.PathEscape(p.ID)+"/redeploy", nil, &res); err != nil {
				return nil, err
			}
			return c.wait(res.JobID, maxWait)
		}},
	{name: "rollback_preview", scope: "deploy", readOnly: true, props: map[string]any{"app": str("app name")}, required: []string{"app"},
		desc: "What rollback_app would put back: the previous image and when it was deployed.",
		run: func(c *call) (any, error) {
			p, err := c.findApp(c.str("app"))
			if err != nil {
				return nil, err
			}
			var info map[string]any
			if err := c.send("GET", "/projects/"+url.PathEscape(p.ID)+"/rollback", nil, &info); err != nil {
				return nil, err
			}
			return map[string]any{"app": p.Name, "current_image": info["current_image"], "previous": info["previous"]}, nil
		}},
	{name: "rollback_app", scope: "deploy", destructive: true, props: map[string]any{"app": str("app name"), "confirm": boolean("must be true; look at rollback_preview first")}, required: []string{"app", "confirm"},
		desc: "Put an app's previous version back.",
		run: func(c *call) (any, error) {
			p, err := c.findApp(c.str("app"))
			if err != nil {
				return nil, err
			}
			if !c.flag("confirm") {
				return nil, errors.New("set confirm to true after checking rollback_preview")
			}
			var res struct {
				JobID string `json:"job_id"`
			}
			if err := c.send("POST", "/projects/"+url.PathEscape(p.ID)+"/rollback", map[string]string{}, &res); err != nil {
				return nil, err
			}
			return c.wait(res.JobID, maxWait)
		}},
	{name: "move_app", scope: "move", destructive: true, props: map[string]any{"app": str("app name"), "node": str("target node name")}, required: []string{"app", "node"},
		desc: "Move an app to another node. It is down while it moves; the job keeps running after this returns.",
		run: func(c *call) (any, error) {
			p, err := c.findApp(c.str("app"))
			if err != nil {
				return nil, err
			}
			n, err := c.findNode(c.str("node"))
			if err != nil {
				return nil, err
			}
			if n.ID == p.NodeID {
				return nil, fmt.Errorf("%s already runs on %s", p.Name, n.Hostname)
			}
			var res map[string]any
			if err := c.send("POST", "/migrations", map[string]string{"project_id": p.ID, "target_node_id": n.ID}, &res); err != nil {
				return nil, err
			}
			jobID, _ := res["start_job_id"].(string)
			if m, ok := res["migration"].(map[string]any); ok && jobID == "" {
				jobID, _ = m["job_id"].(string)
			}
			return map[string]any{"moving": p.Name, "to": n.Hostname, "job": jobID, "note": "started; follow it with get_job"}, nil
		}},
	{name: "run_command", scope: "exec", destructive: true,
		props: map[string]any{"node": str("node name"), "command": str("the shell command, run by the node's agent (as root)"),
			"timeout_seconds": integer("10 to 600, default 60"), "confirm": boolean("must be true, and only after the user has seen this exact command and said yes")},
		required: []string{"node", "command", "confirm"},
		desc:     "DANGEROUS. Runs a shell command on a node as root. ALWAYS show the user the exact command and the node and get an explicit yes BEFORE calling this; never run commands the user did not ask for; never run anything destructive (rm, drop, kill, reboot, disk or network changes, anything that prints secrets) unless they asked for exactly that.",
		run: func(c *call) (any, error) {
			if c.who.Apps != nil {
				return nil, errors.New("this token is limited to certain apps, so it can't run commands on a node")
			}
			cmd := strings.TrimSpace(c.str("command"))
			if cmd == "" || len(cmd) > 4000 {
				return nil, errors.New("command is required (up to 4000 characters)")
			}
			if !c.flag("confirm") {
				return nil, errors.New("set confirm to true only after showing the user this exact command and node and getting a yes")
			}
			n, err := c.findNode(c.str("node"))
			if err != nil {
				return nil, err
			}
			if !n.Online {
				return nil, fmt.Errorf("%s is offline", n.Hostname)
			}
			secs := c.num("timeout_seconds", 60, 10, 600)
			c.s.Logf("mcp EXEC token=%s node=%s command=%q", c.who.Name, n.Hostname, cmd)
			var res struct {
				ID string `json:"id"`
			}
			body := map[string]any{"node_id": n.ID, "type": "command", "command": cmd, "timeout": secs}
			if err := c.send("POST", "/jobs", body, &res); err != nil {
				return nil, err
			}
			wait := time.Duration(secs) * time.Second
			if wait > maxWait {
				wait = maxWait
			}
			out, err := c.wait(res.ID, wait)
			if out != nil && !c.who.Has("logs") {
				// the command's output is the point of running it, so it is shown even without the logs scope
				var l struct {
					Logs string `json:"logs"`
				}
				if c.send("GET", "/jobs/"+url.PathEscape(res.ID)+"/logs", nil, &l) == nil {
					out["output"] = jobOutput(l.Logs)
				}
			}
			return out, err
		}},
	{name: "set_maintenance", scope: "maintenance", destructive: true, props: map[string]any{"node": str("node name"), "enabled": boolean("true to start maintenance, false to end it")}, required: []string{"node", "enabled"},
		desc: "Put a node in or out of maintenance. Going in moves its apps to other nodes.",
		run: func(c *call) (any, error) {
			if c.who.Apps != nil {
				return nil, errors.New("this token is limited to certain apps, so it can't change a whole node")
			}
			n, err := c.findNode(c.str("node"))
			if err != nil {
				return nil, err
			}
			on, ok := c.args["enabled"].(bool)
			if !ok {
				return nil, errors.New("enabled must be true or false")
			}
			var res map[string]any
			if err := c.send("PUT", "/nodes/"+url.PathEscape(n.ID)+"/maintenance", map[string]bool{"enabled": on}, &res); err != nil {
				return nil, err
			}
			return map[string]any{"node": n.Hostname, "maintenance": on, "moving": res["moving"], "staying": res["stays"]}, nil
		}},
}

// jobApp is the app a job belongs to, when it says.
func jobApp(j job) string {
	if j.Payload != nil {
		return j.Payload.ContainerName
	}
	return ""
}

// jobAllowed: a token limited to some apps only sees jobs that name one of them.
func (c *call) jobAllowed(j job) bool {
	if c.who.Apps == nil {
		return true
	}
	a := jobApp(j)
	return a != "" && c.who.AppAllowed(a)
}

func jobView(j job, nodes map[string]string) map[string]any {
	v := map[string]any{"id": j.ID, "type": j.Type, "status": j.Status, "node": nodes[j.NodeID], "app": jobApp(j), "created_at": j.CreatedAt}
	if j.CompletedAt != nil {
		v["completed_at"] = j.CompletedAt
	}
	if j.Status == "failed" {
		v["exit_code"] = j.ExitCode
	}
	return v
}
