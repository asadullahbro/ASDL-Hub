package main

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/asdl/hub/internal/pluginsdk"
)

const (
	owner   = "111111111111111111"
	channel = "555555555555555555"
)

type sent struct{ Method, Path, Auth, Body string }

// env is a bot with a fake Discord and fake Hub tools behind it.
type env struct {
	t   *testing.T
	bot *Bot
	key ed25519.PrivateKey

	mu       sync.Mutex
	requests []sent
	calls    []string // "tool app"

	app      application
	existing string // the application's commands, as JSON
	fail     string // "METHOD path" Discord answers with an error
}

func newEnv(t *testing.T) *env {
	t.Helper()
	pub, priv, _ := ed25519.GenerateKey(nil)
	e := &env{t: t, key: priv, existing: "[]", app: application{ID: "999", Name: "Hub", VerifyKey: hex.EncodeToString(pub)}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		e.mu.Lock()
		defer e.mu.Unlock()
		e.requests = append(e.requests, sent{r.Method, r.URL.Path, r.Header.Get("Authorization"), string(raw)})
		switch key := r.Method + " " + r.URL.Path; {
		case key == e.fail:
			w.WriteHeader(http.StatusBadRequest)
		case key == "GET /applications/@me":
			json.NewEncoder(w).Encode(e.app)
		case key == "GET /applications/999/commands":
			io.WriteString(w, e.existing)
		default:
			io.WriteString(w, "{}")
		}
	}))
	t.Cleanup(srv.Close)
	// The Hub's side of the socket.
	dir, err := os.MkdirTemp("", "hub")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	l, err := net.Listen("unix", dir+"/hub.sock")
	if err != nil {
		t.Fatal(err)
	}
	tools := func(user, tool string, args map[string]any) (any, error) {
		if user != owner {
			t.Errorf("tool %s called as %s", tool, user)
		}
		app, _ := args["app"].(string)
		e.mu.Lock()
		e.calls = append(e.calls, strings.TrimSpace(tool+" "+app))
		e.mu.Unlock()
		switch tool {
		case "hub_status":
			return map[string]any{"nodes_online": 1, "nodes_total": 2, "nodes_offline": []any{"pc"}, "apps": 2,
				"apps_needing_attention": []any{map[string]any{"name": "api", "status": "failed", "node": "pc"}}}, nil
		case "list_apps":
			return []any{map[string]any{"name": "api", "status": "running", "health": "healthy"}, map[string]any{"name": "web", "status": "running"}}, nil
		case "get_app":
			if app == "nope" {
				return nil, errors.New("no app called nope")
			}
			return map[string]any{"name": "api"}, nil
		case "rollback_preview":
			return map[string]any{"current_image": "api:2", "previous": map[string]any{"image": "api:1"}}, nil
		case "app_logs":
			return "\x1b[31mred\x1b[0m ``` line\n" + strings.Repeat("x", 3000) + "\nlast", nil
		}
		return map[string]any{"finished": true, "status": "completed"}, nil
	}
	hub := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req pluginsdk.CallRequest
		json.NewDecoder(r.Body).Decode(&req)
		res, err := tools(req.User, req.Tool, req.Args)
		pluginsdk.Reply(w, res, err)
	})}
	go hub.Serve(l)
	t.Cleanup(func() { hub.Close() })
	e.bot = newBot(pluginsdk.NewHub(dir + "/hub.sock"))
	e.bot.api = srv.URL
	e.bot.publicURL = "https://hub.example.com/p"
	return e
}

func (e *env) connected() *env {
	e.bot.use(&connection{AppID: "999", Name: "Hub", PublicKey: e.app.VerifyKey, Token: "tok", AllowedUsers: []string{owner}})
	return e
}

func (e *env) post(body string, at time.Time, tamper string) *httptest.ResponseRecorder {
	ts := fmt.Sprint(at.Unix())
	w, r := httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, interactionsPath, strings.NewReader(body+tamper))
	r.Header.Set("X-Signature-Timestamp", ts)
	r.Header.Set("X-Signature-Ed25519", hex.EncodeToString(ed25519.Sign(e.key, []byte(ts+body))))
	e.bot.ServeHTTP(w, r)
	return w
}

func (e *env) command(who, name, app string) *httptest.ResponseRecorder {
	return e.post(fmt.Sprintf(`{"type":2,"application_id":"999","token":"it","member":{"user":{"id":%q}},"data":{"name":%q,"options":[{"name":"app","value":%q}]}}`, who, name, app), time.Now(), "")
}

func (e *env) press(id, messageID string) *httptest.ResponseRecorder {
	return e.post(fmt.Sprintf(`{"type":3,"application_id":"999","token":"it","user":{"id":%q},"message":{"id":%q},"data":{"custom_id":%q}}`, owner, messageID, id), time.Now(), "")
}

// reply waits for the nth message the bot filled in afterwards.
func (e *env) reply(n int) map[string]any {
	e.t.Helper()
	var got []sent
	waitFor(e.t, func() bool {
		e.mu.Lock()
		defer e.mu.Unlock()
		got = nil
		for _, r := range e.requests {
			if r.Method == "PATCH" && r.Path == "/webhooks/999/it/messages/@original" {
				got = append(got, r)
			}
		}
		return len(got) >= n
	})
	if got[n-1].Auth != "" {
		e.t.Error("a reply must not carry the bot token")
	}
	var m map[string]any
	json.Unmarshal([]byte(got[n-1].Body), &m)
	return m
}

func (e *env) called(tool string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	n := 0
	for _, c := range e.calls {
		if strings.HasPrefix(c, tool) {
			n++
		}
	}
	return n
}

func TestPing(t *testing.T) {
	e := newEnv(t).connected()
	if w := e.post(`{"type":1}`, time.Now(), ""); w.Code != 200 || strings.TrimSpace(w.Body.String()) != `{"type":1}` {
		t.Fatalf("got %d %s", w.Code, w.Body.String())
	}
}

func TestSignature(t *testing.T) {
	e := newEnv(t).connected()
	if w := e.post(`{"type":1}`, time.Now(), " "); w.Code != 401 {
		t.Errorf("changed body: got %d, want 401", w.Code)
	}
	if w := e.post(`{"type":1}`, time.Now().Add(-10*time.Minute), ""); w.Code != 401 {
		t.Errorf("old request: got %d, want 401", w.Code)
	}
	w := httptest.NewRecorder()
	e.bot.ServeHTTP(w, httptest.NewRequest(http.MethodPost, interactionsPath, strings.NewReader(`{"type":1}`)))
	if w.Code != 401 {
		t.Errorf("no signature: got %d, want 401", w.Code)
	}
	if signedByDiscord("abcd", "", "1", nil, time.Now()) {
		t.Error("a broken public key must never verify")
	}
}

func TestNotSetUpOrUnknownType(t *testing.T) {
	e := newEnv(t)
	if w := e.post(`{"type":1}`, time.Now(), ""); w.Code != 404 {
		t.Errorf("not set up: got %d, want 404", w.Code)
	}
	e.connected()
	if w := e.post(`{"type":99,"user":{"id":"`+owner+`"}}`, time.Now(), ""); w.Code != 400 {
		t.Errorf("unknown type: got %d, want 400", w.Code)
	}
}

func TestStrangersAreRefused(t *testing.T) {
	e := newEnv(t).connected()
	w := e.command("222222222222222222", "redeploy", "api")
	if !strings.Contains(w.Body.String(), "not allowed") || !strings.Contains(w.Body.String(), `"flags":64`) {
		t.Errorf("answer: %s", w.Body.String())
	}
	w = e.post(`{"type":4,"user":{"id":"222222222222222222"},"data":{"name":"logs"}}`, time.Now(), "")
	if strings.TrimSpace(w.Body.String()) != `{"data":{"choices":[]},"type":8}` {
		t.Errorf("app names leaked: %s", w.Body.String())
	}
	if len(e.calls) != 0 {
		t.Errorf("a stranger reached the Hub: %v", e.calls)
	}
}

func TestStatusAndLogs(t *testing.T) {
	e := newEnv(t).connected()
	if w := e.command(owner, "status", ""); !strings.Contains(w.Body.String(), `"type":5`) || !strings.Contains(w.Body.String(), `"flags":64`) {
		t.Fatalf("answer: %s", w.Body.String())
	}
	if s := e.reply(1)["content"].(string); !strings.Contains(s, "1 of 2 online") || !strings.Contains(s, "🔴 **api**: failed on pc") {
		t.Errorf("status: %s", s)
	}
	e.command(owner, "logs", "api")
	s := e.reply(2)["content"].(string)
	if len([]rune(s)) > 2000 || !strings.HasSuffix(s, "last\n```") || strings.Count(s, "```") != 2 {
		t.Errorf("logs: %d runes: %s", len([]rune(s)), s)
	}
}

func TestAutocomplete(t *testing.T) {
	e := newEnv(t).connected()
	for range 3 {
		w := e.post(`{"type":4,"user":{"id":"`+owner+`"},"data":{"name":"logs","options":[{"name":"app","value":"AP"}]}}`, time.Now(), "")
		if strings.TrimSpace(w.Body.String()) != `{"data":{"choices":[{"name":"api","value":"api"}]},"type":8}` {
			t.Fatalf("got %s", w.Body.String())
		}
	}
	if n := e.called("list_apps"); n != 1 {
		t.Errorf("app names were read %d times, want 1", n)
	}
}

func confirmID(t *testing.T, msg map[string]any) string {
	t.Helper()
	raw, _ := json.Marshal(msg["components"])
	var rows []struct {
		Components []struct {
			ID string `json:"custom_id"`
		} `json:"components"`
	}
	json.Unmarshal(raw, &rows)
	if len(rows) != 1 || len(rows[0].Components) != 2 {
		t.Fatalf("no confirm buttons: %s", raw)
	}
	return rows[0].Components[0].ID
}

func TestRedeployNeedsOneConfirmation(t *testing.T) {
	e := newEnv(t).connected()
	e.command(owner, "redeploy", "api")
	id := confirmID(t, e.reply(1))
	if e.called("deploy_app") != 0 {
		t.Fatal("deployed without a confirmation")
	}
	e.press(id, "m1")
	if w := e.press(id, "m1"); !strings.Contains(w.Body.String(), "Already started") {
		t.Errorf("second press: %s", w.Body.String())
	}
	if s := e.reply(2)["content"].(string); s != "✅ **api** was redeployed." {
		t.Errorf("result: %s", s)
	}
	if n := e.called("deploy_app api"); n != 1 {
		t.Errorf("deployed %d times, want 1", n)
	}
}

func TestOldConfirmationAndUnknownAction(t *testing.T) {
	e := newEnv(t).connected()
	old := fmt.Sprintf("do:redeploy:%d:api", time.Now().Add(-time.Hour).Unix())
	if w := e.press(old, "m1"); !strings.Contains(w.Body.String(), "too long") {
		t.Errorf("old button: %s", w.Body.String())
	}
	for _, id := range []string{fmt.Sprintf("do:delete:%d:api", time.Now().Unix()), "ask:delete:api", "x", "do:redeploy"} {
		if w := e.press(id, "m2"); !strings.Contains(w.Body.String(), "don't know that button") {
			t.Errorf("%s: %s", id, w.Body.String())
		}
	}
	if len(e.calls) != 0 {
		t.Errorf("tools called: %v", e.calls)
	}
}

func TestRollbackFromAnAlert(t *testing.T) {
	e := newEnv(t).connected()
	e.press("ask:rollback:project-id", "alert")
	msg := e.reply(1)
	if s := msg["content"].(string); !strings.Contains(s, "`api:2`") || !strings.Contains(s, "`api:1`") {
		t.Errorf("question: %s", s)
	}
	e.press(confirmID(t, msg), "m1")
	if s := e.reply(2)["content"].(string); !strings.Contains(s, "was rolled back") {
		t.Errorf("result: %s", s)
	}
}

func TestErrorsAreShown(t *testing.T) {
	e := newEnv(t).connected()
	e.command(owner, "redeploy", "nope")
	if s := e.reply(1)["content"].(string); s != "⚠️ no app called nope" {
		t.Errorf("got %s", s)
	}
}

func TestAlertButtons(t *testing.T) {
	e := newEnv(t)
	ev := pluginsdk.Event{Type: "deploy.failed", ProjectID: "p1"}
	if err := e.bot.Notify(context.Background(), map[string]string{"channel_id": channel}, ev); err == nil {
		t.Error("an alert without a bot should fail")
	}
	e.connected()
	if err := e.bot.Notify(context.Background(), map[string]string{"channel_id": channel}, ev); err != nil {
		t.Fatal(err)
	}
	r := e.requests[0]
	if r.Path != "/channels/"+channel+"/messages" || r.Auth != "Bot tok" || !strings.Contains(r.Body, "ask:rollback:p1") {
		t.Errorf("sent %+v", r)
	}
	e.bot.Notify(context.Background(), map[string]string{"channel_id": channel}, pluginsdk.Event{Type: "node.offline"})
	if strings.Contains(e.requests[1].Body, "components") {
		t.Error("a node alert has no app to act on")
	}
}

func (e *env) save(token, users string) (map[string]string, error) {
	return e.bot.Save(context.Background(), map[string]string{"token": token, "allowed_users": users}, false)
}

func TestConnectAndStartAgain(t *testing.T) {
	e := newEnv(t)
	state, err := e.save("tok", owner)
	if err != nil {
		t.Fatal(err)
	}
	if last := e.requests[len(e.requests)-1]; last.Method != "PUT" || !strings.Contains(last.Body, "redeploy") {
		t.Errorf("commands not registered: %+v", last)
	}
	n := len(e.requests)
	if _, err := e.save("tok", owner+", 222222222222222222"); err != nil || len(e.requests) != n || len(e.bot.current().AllowedUsers) != 2 {
		t.Errorf("changing the users: %v, %d requests to Discord", err, len(e.requests)-n)
	}
	again := newBot(nil)
	again.Start(pluginsdk.Start{PublicURL: "https://hub.example.com/p", State: state, Settings: map[string]string{"token": "tok", "allowed_users": owner}})
	if c := again.current(); c == nil || c.PublicKey != e.app.VerifyKey || !again.Info().Ready {
		t.Errorf("after a restart: %+v", c)
	}
}

func TestABotInUseIsOnlyTakenOverWhenConfirmed(t *testing.T) {
	const elsewhere = "https://other.example.com"
	for says, set := range map[string]func(*env){
		"another address": func(e *env) { e.app.InteractionsEndpointURL = elsewhere },
		"/roast":          func(e *env) { e.existing = `[{"name":"roast"}]` },
		"/status":         func(e *env) { e.existing = `[{"name":"status"}]` },
	} {
		e := newEnv(t)
		set(e)
		_, err := e.save("tok", owner)
		var ask pluginsdk.NeedsYes
		if !errors.As(err, &ask) || !strings.Contains(err.Error(), says) || e.bot.current() != nil {
			t.Errorf("%s: got %v", says, err)
		}
		for _, r := range e.requests {
			if r.Method != "GET" {
				t.Errorf("%s: the other bot was changed without asking: %+v", says, r)
			}
		}

		yes := func() error {
			_, err := e.bot.Save(context.Background(), map[string]string{"token": "tok", "allowed_users": owner}, true)
			return err
		}
		// If it then fails, the other bot is left as it was: its address is put back and its commands never go.
		e.fail, e.requests = "PUT /applications/999/commands", nil
		if yes() == nil || e.bot.current() != nil {
			t.Errorf("%s: a failure was ignored", says)
		}
		last := e.requests[len(e.requests)-1]
		if last.Method != "PATCH" || !strings.Contains(last.Body, `"`+e.app.InteractionsEndpointURL+`"`) {
			t.Errorf("%s: the address was not put back: %+v", says, last)
		}
		for _, r := range e.requests {
			if r.Method == "PUT" && r.Body == "[]" {
				t.Errorf("%s: the other bot's commands were deleted", says)
			}
		}
		e.fail = ""
		if err := yes(); err != nil || e.bot.current() == nil {
			t.Errorf("%s: confirmed, but: %v", says, err)
		}
	}
}

func TestFailedConnectKeepsTheOldBot(t *testing.T) {
	e := newEnv(t).connected()
	for _, users := range []string{"", "bob"} {
		if _, err := e.save("tok", users); err == nil {
			t.Errorf("users %q accepted", users)
		}
	}
	e.fail = "PATCH /applications/@me"
	if _, err := e.save("new", owner); err == nil || e.bot.current().Token != "tok" {
		t.Errorf("err %v, token now %s", err, e.bot.current().Token)
	}
}

func TestRemove(t *testing.T) {
	e := newEnv(t).connected()
	if err := e.bot.Remove(context.Background()); err != nil || e.bot.current() != nil || len(e.requests) != 2 {
		t.Errorf("err %v, requests %+v", err, e.requests)
	}
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	for range 100 {
		if ok() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("timed out")
}
