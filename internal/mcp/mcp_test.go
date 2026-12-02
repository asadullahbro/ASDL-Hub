package mcp

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/asdl/hub/internal/models"
	"github.com/asdl/hub/internal/testutil"
)

type fakeHub struct {
	mu    sync.Mutex
	calls []string // "METHOD path"
}

func (f *fakeHub) dispatch(role, user, method, path string, body any) (int, []byte) {
	f.mu.Lock()
	f.calls = append(f.calls, method+" "+path)
	f.mu.Unlock()
	if method != "GET" && role != "operator" || method == "GET" && role != "viewer" {
		return 500, []byte(`{"error":"wrong role"}`)
	}
	j := func(v any) (int, []byte) { b, _ := json.Marshal(v); return 200, b }
	switch {
	case path == "/nodes":
		return j([]map[string]any{{"id": "n1", "hostname": "tower", "online": true, "status": "online", "memory_total": 100, "memory_used": 50},
			{"id": "n2", "hostname": "laptop", "online": false}})
	case strings.HasPrefix(path, "/projects?"):
		return j(map[string]any{"data": []map[string]any{
			{"id": "p1", "name": "ai-chat", "node_id": "n1", "status": "running", "health_status": "healthy", "env_vars": []map[string]any{{"key": "GROQ_API_KEY", "value": "SECRET-VALUE"}}},
			{"id": "p2", "name": "marks", "node_id": "n1", "status": "running", "health_status": "healthy"},
			{"id": "p3", "name": "gamer-ak", "node_id": "n2", "status": "stopped", "health_status": "unhealthy"}}})
	case strings.HasPrefix(path, "/jobs?"):
		return j(map[string]any{"data": []map[string]any{
			{"id": "j1", "type": "deploy", "status": "failed", "payload": map[string]any{"container_name": "ai-chat"}},
			{"id": "j2", "type": "deploy", "status": "failed", "payload": map[string]any{"container_name": "gamer-ak"}}}})
	case path == "/jobs/jr":
		return j(map[string]any{"id": "jr", "status": "completed"})
	case path == "/jobs/jr/logs":
		return j(map[string]any{"logs": "started\nCompleted at: now\nSTDOUT:\nhello from the container\n"})
	case strings.HasSuffix(path, "/restart"), strings.HasSuffix(path, "/redeploy"), strings.Contains(path, "/rollback") && method == "POST", strings.Contains(path, "/logs?"):
		return j(map[string]any{"job_id": "jr"})
	}
	return 404, []byte(`{"error":"not found"}`)
}

type rig struct {
	t   *testing.T
	srv *Server
	hub *fakeHub
	st  *TokenStore
	r   *gin.Engine
}

func newRig(t *testing.T) *rig {
	gin.SetMode(gin.TestMode)
	db := testutil.NewDB(t, &models.MCPToken{})
	st := NewTokenStore(db)
	hub := &fakeHub{}
	srv := New(st, hub.dispatch)
	srv.Poll = time.Millisecond
	srv.Logf = func(string, ...any) {}
	r := gin.New()
	r.Any("/mcp", srv.Handle)
	return &rig{t: t, srv: srv, hub: hub, st: st, r: r}
}

func (g *rig) token(name string, scopes []string, apps ...string) string {
	_, tok, err := g.st.Create(CreateInput{Name: name, Scopes: scopes, Apps: apps})
	if err != nil {
		g.t.Fatal(err)
	}
	return tok
}

func (g *rig) rpc(token, method string, params any) (int, map[string]any) {
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	req := httptest.NewRequest("POST", "/mcp", bytes.NewReader(b))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	g.r.ServeHTTP(w, req)
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

// tool calls a tool and returns its text and whether it was an error.
func (g *rig) tool(token, name string, args map[string]any) (string, bool) {
	code, out := g.rpc(token, "tools/call", map[string]any{"name": name, "arguments": args})
	if code != 200 {
		g.t.Fatalf("status %d", code)
	}
	res := out["result"].(map[string]any)
	text := res["content"].([]any)[0].(map[string]any)["text"].(string)
	isErr, _ := res["isError"].(bool)
	return text, isErr
}

func (g *rig) wrote() []string {
	var w []string
	for _, c := range g.hub.calls {
		if !strings.HasPrefix(c, "GET ") {
			w = append(w, c)
		}
	}
	return w
}

func TestTokensAreChecked(t *testing.T) {
	g := newRig(t)
	good := g.token("a", []string{"read"})
	if code, _ := g.rpc("", "ping", nil); code != 401 {
		t.Fatalf("no token: %d", code)
	}
	if code, _ := g.rpc("hubmcp_wrong", "ping", nil); code != 401 {
		t.Fatalf("wrong token: %d", code)
	}
	if code, _ := g.rpc(good, "ping", nil); code != 200 {
		t.Fatalf("good token: %d", code)
	}
	if ok, _ := g.st.Revoke("a"); !ok {
		t.Fatal("revoke")
	}
	if code, _ := g.rpc(good, "ping", nil); code != 401 {
		t.Fatalf("revoked token still works: %d", code)
	}
	exp := g.token("short", []string{"read"})
	g.st.db.Model(&models.MCPToken{}).Where("name = ?", "short").Update("expires_at", time.Now().Add(-time.Minute))
	if code, _ := g.rpc(exp, "ping", nil); code != 401 {
		t.Fatalf("expired token still works: %d", code)
	}
	req := httptest.NewRequest("GET", "/mcp", nil)
	w := httptest.NewRecorder()
	g.r.ServeHTTP(w, req)
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET: %d", w.Code)
	}
}

func TestOnlyTheHashIsStored(t *testing.T) {
	g := newRig(t)
	tok := g.token("a", []string{"read"})
	var row models.MCPToken
	g.st.db.First(&row)
	if row.TokenHash == tok || strings.Contains(row.TokenHash, "hubmcp_") || row.TokenHash != hashToken(tok) {
		t.Fatal("token stored in the clear")
	}
}

func TestCreateValidation(t *testing.T) {
	g := newRig(t)
	for name, in := range map[string]CreateInput{
		"no scopes":        {Name: "x"},
		"bad scope":        {Name: "x", Scopes: []string{"admin"}},
		"bad name":         {Name: "no spaces", Scopes: []string{"read"}},
		"maintenance+apps": {Name: "x", Scopes: []string{"maintenance"}, Apps: []string{"ai-chat"}},
		"negative expiry":  {Name: "x", Scopes: []string{"read"}, ExpiresIn: -time.Hour},
	} {
		if _, _, err := g.st.Create(in); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	g.token("dup", []string{"read"})
	if _, _, err := g.st.Create(CreateInput{Name: "dup", Scopes: []string{"read"}}); err == nil {
		t.Error("duplicate name accepted")
	}
}

func TestToolsFollowScopes(t *testing.T) {
	g := newRig(t)
	ro := g.token("ro", []string{"read"})
	_, out := g.rpc(ro, "tools/list", nil)
	names := map[string]bool{}
	for _, x := range out["result"].(map[string]any)["tools"].([]any) {
		names[x.(map[string]any)["name"].(string)] = true
	}
	if !names["hub_status"] || !names["list_apps"] {
		t.Fatalf("read tools missing: %v", names)
	}
	for _, n := range []string{"restart_app", "deploy_app", "rollback_app", "move_app", "set_maintenance", "app_logs"} {
		if names[n] {
			t.Errorf("%s listed for a read-only token", n)
		}
	}
	// calling one anyway is refused and nothing is sent to the Hub
	text, isErr := g.tool(ro, "restart_app", map[string]any{"app": "ai-chat"})
	if !isErr || !strings.Contains(text, "restart scope") {
		t.Fatalf("got %q %v", text, isErr)
	}
	if len(g.wrote()) != 0 {
		t.Fatalf("a write went through: %v", g.wrote())
	}
}

func TestNeverShowsEnvValues(t *testing.T) {
	g := newRig(t)
	all := g.token("all", []string{"read", "logs", "restart", "deploy", "move", "maintenance"})
	text, isErr := g.tool(all, "get_app", map[string]any{"app": "ai-chat"})
	if isErr || !strings.Contains(text, "GROQ_API_KEY") || strings.Contains(text, "SECRET-VALUE") {
		t.Fatalf("env: %q", text)
	}
	text, _ = g.tool(all, "list_apps", nil)
	if strings.Contains(text, "SECRET-VALUE") {
		t.Fatal("value leaked")
	}
}

func TestAppLimitedToken(t *testing.T) {
	g := newRig(t)
	tok := g.token("lim", []string{"read", "logs", "restart", "deploy", "move"}, "ai-chat")
	text, _ := g.tool(tok, "list_apps", nil)
	if !strings.Contains(text, "ai-chat") || strings.Contains(text, "marks") || strings.Contains(text, "gamer-ak") {
		t.Fatalf("list_apps: %s", text)
	}
	for _, name := range []string{"get_app", "restart_app", "deploy_app", "app_logs", "rollback_preview"} {
		text, isErr := g.tool(tok, name, map[string]any{"app": "marks"})
		if !isErr || !strings.Contains(text, "no app called") || strings.Contains(text, "gamer-ak") {
			t.Errorf("%s on another app: %q", name, text)
		}
	}
	if len(g.wrote()) != 0 {
		t.Fatalf("wrote to a forbidden app: %v", g.wrote())
	}
	text, _ = g.tool(tok, "list_jobs", nil)
	if !strings.Contains(text, "j1") || strings.Contains(text, "j2") {
		t.Fatalf("jobs not filtered: %s", text)
	}
	text, _ = g.tool(tok, "hub_status", nil)
	if strings.Contains(text, "gamer-ak") || strings.Contains(text, "j2") {
		t.Fatalf("status leaks other apps: %s", text)
	}
}

func TestRestartWaitsAndReportsOutput(t *testing.T) {
	g := newRig(t)
	tok := g.token("r", []string{"read", "logs", "restart"})
	text, isErr := g.tool(tok, "restart_app", map[string]any{"app": "ai-chat"})
	if isErr || !strings.Contains(text, `"completed"`) || !strings.Contains(text, "hello from the container") {
		t.Fatalf("%q %v", text, isErr)
	}
	if w := g.wrote(); len(w) != 1 || w[0] != "POST /nodes/n1/containers/ai-chat/restart" {
		t.Fatalf("wrote %v", w)
	}
	// without the logs scope the output stays out
	tok2 := g.token("r2", []string{"restart"})
	text, _ = g.tool(tok2, "restart_app", map[string]any{"app": "ai-chat"})
	if strings.Contains(text, "hello from the container") {
		t.Fatal("output shown without logs scope")
	}
}

func TestRollbackNeedsConfirm(t *testing.T) {
	g := newRig(t)
	tok := g.token("d", []string{"deploy"})
	if _, isErr := g.tool(tok, "rollback_app", map[string]any{"app": "ai-chat"}); !isErr {
		t.Fatal("rolled back without confirm")
	}
	if len(g.wrote()) != 0 {
		t.Fatal("wrote")
	}
	if _, isErr := g.tool(tok, "rollback_app", map[string]any{"app": "ai-chat", "confirm": true}); isErr {
		t.Fatal("confirmed rollback failed")
	}
}

func TestMaintenanceNotForAppLimitedTokens(t *testing.T) {
	g := newRig(t)
	// made directly in the table: Create refuses this combination
	g.st.db.Create(&models.MCPToken{ID: "x", Name: "x", TokenHash: hashToken("hubmcp_x"), Scopes: "maintenance", Apps: "ai-chat"})
	if _, isErr := g.tool("hubmcp_x", "set_maintenance", map[string]any{"node": "tower", "enabled": true}); !isErr {
		t.Fatal("app-limited token changed a node")
	}
	if len(g.wrote()) != 0 {
		t.Fatal("wrote")
	}
}

func TestRateLimit(t *testing.T) {
	g := newRig(t)
	tok := g.token("rl", []string{"read"})
	limited := false
	for i := 0; i < callsPerMin+5; i++ {
		if text, isErr := g.tool(tok, "list_nodes", nil); isErr && strings.Contains(text, "Too many") {
			limited = true
		}
	}
	if !limited {
		t.Fatal("no limit")
	}
}

// The Hub's HTTP server cuts responses off after 15 seconds; /mcp must outlast that for tools that wait on a job.
func TestSlowToolOutlivesServerWriteTimeout(t *testing.T) {
	g := newRig(t)
	tok := g.token("slow", []string{"read"})
	slow := g.srv.Dispatch
	g.srv.Dispatch = func(role, user, method, path string, body any) (int, []byte) {
		time.Sleep(300 * time.Millisecond)
		return slow(role, user, method, path, body)
	}
	ts := httptest.NewUnstartedServer(g.r)
	ts.Config.WriteTimeout = 200 * time.Millisecond
	ts.Start()
	defer ts.Close()
	req, _ := http.NewRequest("POST", ts.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_nodes","arguments":{}}}`))
	req.Header.Set("Authorization", "Bearer "+tok)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("response cut off: %v", err)
	}
	defer res.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(res.Body).Decode(&out); err != nil || out["result"] == nil {
		t.Fatalf("bad answer: %v %v", out, err)
	}
}

func TestRevokedNameIsFreeAndRowsAreTidied(t *testing.T) {
	g := newRig(t)
	old := g.token("claude", []string{"read"})
	if ok, _ := g.st.Revoke("claude"); !ok {
		t.Fatal("revoke")
	}
	if rows, _ := g.st.List(); len(rows) != 0 {
		t.Fatalf("revoked token still listed: %d", len(rows))
	}
	// the revoked token says so, and the name can be used again at once
	if code, out := g.rpc(old, "ping", nil); code != 401 || !strings.Contains(out["error"].(string), "revoked") {
		t.Fatalf("old token: %d %v", code, out)
	}
	fresh := g.token("claude", []string{"read"})
	if code, _ := g.rpc(fresh, "ping", nil); code != 200 {
		t.Fatalf("new token with the same name: %d", code)
	}
	if code, _ := g.rpc(old, "ping", nil); code != 401 {
		t.Fatal("old token works again")
	}
	// revoked rows are deleted after a week
	g.token("other", []string{"read"})
	g.st.Revoke("other")
	g.st.db.Model(&models.MCPToken{}).Where("name = ?", "other").Update("revoked_at", time.Now().Add(-RevokedKept-time.Hour))
	g.st.List()
	var n int64
	g.st.db.Model(&models.MCPToken{}).Where("name = ?", "other").Count(&n)
	if n != 0 {
		t.Fatal("old revoked row kept")
	}
}

func TestExpiredTokenIsRemovedNotRevoked(t *testing.T) {
	g := newRig(t)
	g.token("short", []string{"read"})
	g.st.db.Model(&models.MCPToken{}).Where("name = ?", "short").Update("expires_at", time.Now().Add(-time.Minute))
	if rows, _ := g.st.List(); len(rows) != 1 {
		t.Fatal("expired token should still be listed")
	}
	if ok, _ := g.st.Revoke("short"); !ok {
		t.Fatal("remove")
	}
	var n int64
	g.st.db.Model(&models.MCPToken{}).Where("name = ?", "short").Count(&n)
	if n != 0 {
		t.Fatal("expired row kept")
	}
}

func TestExecScopeIsGuarded(t *testing.T) {
	g := newRig(t)
	if _, _, err := g.st.Create(CreateInput{Name: "x", Scopes: []string{"exec"}}); err == nil {
		t.Fatal("exec made without acknowledgement")
	}
	if _, _, err := g.st.Create(CreateInput{Name: "x", Scopes: []string{"exec"}, Apps: []string{"a"}, AckExec: true}); err == nil {
		t.Fatal("exec combined with an app list")
	}
	_, tok, err := g.st.Create(CreateInput{Name: "x", Scopes: []string{"exec"}, AckExec: true})
	if err != nil {
		t.Fatal(err)
	}
	ro := g.token("ro", []string{"read", "restart"})
	if _, isErr := g.tool(ro, "run_command", map[string]any{"node": "tower", "command": "id", "confirm": true}); !isErr {
		t.Fatal("run_command worked without the exec scope")
	}
	if _, isErr := g.tool(tok, "run_command", map[string]any{"node": "tower", "command": "id"}); !isErr {
		t.Fatal("ran without confirm")
	}
	if len(g.wrote()) != 0 {
		t.Fatalf("wrote: %v", g.wrote())
	}
}
