package hubplugins

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/asdl/hub/internal/models"
	"github.com/asdl/hub/internal/notify"
	"github.com/asdl/hub/internal/pluginsdk"
	"github.com/asdl/hub/internal/testutil"
)

// The plugin these tests install is a copy of the test program itself.
func TestMain(m *testing.M) {
	if os.Getenv(pluginsdk.EnvPluginSocket) != "" {
		pluginsdk.Run(func(h *pluginsdk.Hub) pluginsdk.Plugin { return &fakePlugin{hub: h} })
	}
	os.Exit(m.Run())
}

type fakePlugin struct {
	hub   *pluginsdk.Hub
	start pluginsdk.Start
}

func (p *fakePlugin) Start(s pluginsdk.Start) error { p.start = s; return nil }
func (p *fakePlugin) Save(_ context.Context, s map[string]string, confirmed bool) (map[string]string, error) {
	if s["token"] == "taken" && !confirmed {
		return nil, pluginsdk.NeedsYes("replace it?")
	}
	if s["token"] == "bad" {
		return nil, errors.New("bad token")
	}
	p.start.Settings = s
	return map[string]string{"account": "for " + s["token"]}, nil
}
func (p *fakePlugin) Remove(ctx context.Context) error {
	return p.hub.Call(ctx, "", "removed", nil, nil)
}
func (p *fakePlugin) Info() pluginsdk.Info {
	return pluginsdk.Info{Ready: true, Status: p.start.State["account"], Links: []pluginsdk.Link{{Label: "bad", URL: "javascript:alert(1)"}, {Label: "good", URL: "https://example.com"}}}
}
func (p *fakePlugin) Notify(_ context.Context, cfg map[string]string, ev pluginsdk.Event) error {
	return fmt.Errorf("got %s for %s", ev.Title, cfg["channel"])
}
func (p *fakePlugin) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/crash":
		os.Exit(3)
	case "/call":
		var out string
		err := p.hub.Call(r.Context(), "bob", "hub_status", map[string]any{"a": 1}, &out)
		pluginsdk.Reply(w, out, err)
	default:
		w.Header().Set("Set-Cookie", "evil=1")
		body, _ := io.ReadAll(r.Body)
		json.NewEncoder(w).Encode(map[string]string{"path": r.URL.Path, "cookie": r.Header.Get("Cookie"), "auth": r.Header.Get("Authorization"),
			"signature": r.Header.Get("X-Signature"), "body": string(body), "db": os.Getenv("DB_PASSWORD"), "url": p.start.PublicURL})
	}
}

type env struct {
	*Manager
	t   *testing.T
	dir string

	mu      sync.Mutex
	entry   pluginsdk.Entry
	program []byte
	calls   []string
	down    bool
}

func newEnv(t *testing.T) *env {
	t.Helper()
	t.Setenv("DB_PASSWORD", "hub-secret")
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	program, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, dir: t.TempDir(), program: program}
	e.entry = pluginsdk.Entry{Manifest: pluginsdk.Manifest{ID: "fake", Name: "Fake", Version: "1.0.0", API: pluginsdk.API, Scopes: []string{"read"}, Public: true,
		Settings: []pluginsdk.Field{{Key: "token", Label: "Token", Secret: true, Required: true}, {Key: "color", Label: "Color", Default: "red"}},
		Channel:  &pluginsdk.Channel{Description: "d", Fields: []pluginsdk.Field{{Key: "channel", Label: "Channel"}}}}}
	e.publish("1.0.0", program)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.mu.Lock()
		defer e.mu.Unlock()
		switch {
		case e.down:
			w.WriteHeader(http.StatusBadGateway)
		case r.URL.Path == "/dl/plugins.json":
			json.NewEncoder(w).Encode(pluginsdk.Catalog{Plugins: []pluginsdk.Entry{e.entry, {Manifest: pluginsdk.Manifest{ID: "greedy", Name: "Greedy", Version: "1.0.0", API: 1, Scopes: []string{"exec"}}}}})
		case r.URL.Path == "/dl/fake-program":
			w.Write(e.program)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	db := testutil.NewDB(t, &models.HubPlugin{})
	e.Manager = New(db, e.dir, "https://hub.example.com/", srv.URL+"/dl/plugins.json", func(who string, scopes []string, tool string, args map[string]any) (any, error) {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.calls = append(e.calls, fmt.Sprint(who, scopes, tool))
		return "fine", nil
	})
	e.hurry = 20
	t.Cleanup(e.Close)
	return e
}

func (e *env) publish(version string, program []byte) {
	e.mu.Lock()
	defer e.mu.Unlock()
	sum := sha256.Sum256(program)
	e.program, e.entry.Version = program, version
	e.entry.Files = map[string]pluginsdk.File{Platform: {Name: "fake-program", SHA256: hex.EncodeToString(sum[:])}}
}

func (e *env) mustInstall() {
	e.t.Helper()
	if err := e.install(context.Background(), "fake"); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) get() view {
	e.t.Helper()
	for _, v := range e.list(context.Background(), true)["plugins"].([]view) {
		if v.ID == "fake" {
			return v
		}
	}
	e.t.Fatal("the plugin isn't listed")
	return view{}
}

// public sends a request from the internet through the Hub.
func (e *env) public(path string) (*httptest.ResponseRecorder, map[string]string) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Any(PublicPath, e.Public)
	srv := httptest.NewServer(r)
	defer srv.Close()
	req, _ := http.NewRequest("POST", srv.URL+"/api/v1/hub-plugins/fake/public"+path, strings.NewReader("hello"))
	req.Header.Set("Cookie", "session=admin")
	req.Header.Set("Authorization", "Bearer admin")
	req.Header.Set("X-Signature", "sig")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	w := httptest.NewRecorder()
	w.Code = resp.StatusCode
	for k, v := range resp.Header {
		w.Header()[k] = v
	}
	io.Copy(w.Body, resp.Body)
	var body map[string]string
	json.Unmarshal(w.Body.Bytes(), &body)
	return w, body
}

func (e *env) files() int {
	list, _ := os.ReadDir(e.dir)
	return len(list)
}

func TestNothingIsThereUntilInstalled(t *testing.T) {
	e := newEnv(t)
	e.StartAll()
	if v := e.get(); v.Installed || v.Running || v.Problem != "" {
		t.Errorf("before: %+v", v)
	}
	if e.files() != 0 || len(e.Channels()) != 0 {
		t.Error("something is there before anyone asked for it")
	}
	if n := len(e.list(context.Background(), false)["plugins"].([]view)); n != 1 {
		t.Errorf("%d plugins offered; one that wants to run commands must not be", n)
	}
	e.mustInstall()
	if v := e.get(); !v.Installed || !v.Running || v.Update != "" {
		t.Errorf("after: %+v", v)
	}
	if err := e.install(context.Background(), "fake"); err == nil {
		t.Error("installed twice")
	}
}

func TestPublicRequests(t *testing.T) {
	e := newEnv(t)
	if w, _ := e.public("/x"); w.Code != 404 {
		t.Errorf("not installed: %d", w.Code)
	}
	e.mustInstall()
	w, got := e.public("/hook/x")
	if got["path"] != "/hook/x" || got["body"] != "hello" || got["signature"] != "sig" || got["url"] != "https://hub.example.com/api/v1/hub-plugins/fake/public" {
		t.Errorf("got %v", got)
	}
	if got["cookie"] != "" || got["auth"] != "" || got["db"] != "" {
		t.Errorf("the plugin saw the Hub's secrets: %v", got)
	}
	if w.Header().Get("Set-Cookie") != "" || !strings.Contains(w.Header().Get("Content-Security-Policy"), "sandbox") {
		t.Errorf("headers: %v", w.Header())
	}
	if w, _ := e.public("/call"); strings.TrimSpace(w.Body.String()) != `"fine"` || e.calls[0] != "plugin:fake:bob[read]hub_status" {
		t.Errorf("tool call: %s %v", w.Body.String(), e.calls)
	}
}

func TestSettings(t *testing.T) {
	e := newEnv(t)
	e.mustInstall()
	set := func(token string) error {
		return e.configure(context.Background(), "fake", map[string]string{"token": token, "other": "x"}, false)
	}
	if err := set(""); err == nil || !strings.Contains(err.Error(), "Token is required") {
		t.Errorf("empty: %v", err)
	}
	if err := set("bad"); err == nil || err.Error() != "bad token" {
		t.Errorf("refused by the plugin: %v", err)
	}
	if len(e.load("fake").Settings) != 0 {
		t.Error("refused settings were saved")
	}
	if err := set("s3cret"); err != nil {
		t.Fatal(err)
	}
	if err := set(models.MaskedValue); err != nil {
		t.Fatal(err)
	}
	if got := toMap(e.load("fake").Settings); got["token"] != "s3cret" || got["color"] != "red" || len(got) != 2 {
		t.Errorf("saved %v", got)
	}
	var raw string
	e.db.Raw("SELECT settings FROM hub_plugins").Scan(&raw)
	if strings.Contains(raw, "s3cret") {
		t.Error("the secret is stored in plain text")
	}
	// Settings and state come back after a restart.
	e.Close()
	e.StartAll()
	v := e.get()
	if v.Info == nil || v.Info.Status != "for s3cret" || len(v.Info.Links) != 1 || v.Values["token"] != models.MaskedValue {
		t.Errorf("after a restart: %+v %+v", v, v.Info)
	}
}

func TestWrongChecksumInstallsNothing(t *testing.T) {
	e := newEnv(t)
	e.program = append([]byte("evil"), e.program...)
	if err := e.install(context.Background(), "fake"); err == nil || !strings.Contains(err.Error(), "checksum") {
		t.Errorf("got %v", err)
	}
	if e.load("fake") != nil || e.files() != 0 {
		t.Error("something was left behind")
	}
}

func TestChangedProgramIsNotStarted(t *testing.T) {
	e := newEnv(t)
	e.mustInstall()
	e.Close()
	rec := e.load("fake")
	f, _ := os.OpenFile(e.dir+"/"+rec.File, os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString("x")
	f.Close()
	if err := e.setEnabled("fake", true); err == nil || !strings.Contains(err.Error(), "changed on disk") {
		t.Errorf("got %v", err)
	}
	if v := e.get(); v.Running || !strings.Contains(v.Problem, "changed on disk") {
		t.Errorf("shown as %+v", v)
	}
}

func TestStartsAgainAfterACrash(t *testing.T) {
	e := newEnv(t)
	e.mustInstall()
	before, _ := e.process("fake")
	e.public("/crash")
	testutil.WaitFor(t, func() bool { p, _ := e.process("fake"); return p != nil && p != before })
	if _, got := e.public("/ok"); got["path"] != "/ok" {
		t.Errorf("after the crash: %v", got)
	}
}

func TestUpdate(t *testing.T) {
	e := newEnv(t)
	e.mustInstall()
	if err := e.configure(context.Background(), "fake", map[string]string{"token": "t"}, false); err != nil {
		t.Fatal(err)
	}
	good := e.program
	e.publish("1.1.0", []byte("#!/bin/sh\nexit 1\n"))
	e.entry.Scopes = []string{"read", "logs"}
	if v := e.get(); v.Update != "1.1.0" || len(v.NewScopes) != 1 {
		t.Errorf("offered: %+v", v)
	}
	if err := e.update(context.Background(), "fake"); err == nil || !strings.Contains(err.Error(), "1.0.0 was kept") {
		t.Errorf("broken update: %v", err)
	}
	if v := e.get(); v.Version != "1.0.0" || !v.Running || e.files() != 1 {
		t.Errorf("after a broken update: %+v, %d files", v, e.files())
	}
	e.publish("1.2.0", append(bytes.Clone(good), "v2"...))
	if err := e.update(context.Background(), "fake"); err != nil {
		t.Fatal(err)
	}
	if v := e.get(); v.Version != "1.2.0" || !v.Running || v.Info.Status != "for t" || e.files() != 1 {
		t.Errorf("after the update: %+v, %d files", v, e.files())
	}
}

func TestTurnOffAndRemove(t *testing.T) {
	e := newEnv(t)
	e.mustInstall()
	e.configure(context.Background(), "fake", map[string]string{"token": "t"}, false)
	if n := len(e.Channels()); n != 1 {
		t.Errorf("%d channel types, want 1", n)
	}
	if err := e.setEnabled("fake", false); err != nil {
		t.Fatal(err)
	}
	if v := e.get(); v.Running || v.Enabled || !v.Installed || len(e.Channels()) != 0 {
		t.Errorf("turned off: %+v", v)
	}
	// Works without the internet, and the plugin still gets to clean up.
	e.down = true
	if err := e.remove(context.Background(), "fake"); err != nil {
		t.Fatal(err)
	}
	if e.load("fake") != nil || e.files() != 0 || !strings.Contains(strings.Join(e.calls, " "), "removed") {
		t.Errorf("left behind: %d files, calls %v", e.files(), e.calls)
	}
	if err := e.remove(context.Background(), "fake"); !errors.Is(err, errNotInstalled) {
		t.Errorf("removed twice: %v", err)
	}
}

func TestAlertsReachThePlugin(t *testing.T) {
	e := newEnv(t)
	e.mustInstall()
	db := testutil.NewDB(t, &models.NotificationChannel{}, &models.Setting{})
	s := notify.NewNotificationService(db, "")
	notify.PluginTypes = e.Channels
	t.Cleanup(func() { notify.PluginTypes = nil; notify.DisableNotifications() })
	db.Create(&models.NotificationChannel{ID: "c1", Name: "n", Type: "plugin-fake", Enabled: true, Config: models.SecretEnvVars{{Key: "channel", Value: "ops"}}})
	c, w := testutil.NewContext("POST", "/", "")
	c.Params = gin.Params{{Key: "id", Value: "c1"}}
	s.Test(c)
	if !strings.Contains(w.Body.String(), "got Notifications work for ops") {
		t.Errorf("got %s", w.Body.String())
	}
}

func TestCatalogProblems(t *testing.T) {
	e := newEnv(t)
	e.entry.API = 2
	if v := e.get(); !strings.Contains(v.Problem, "newer Hub") {
		t.Errorf("newer plugin: %+v", v)
	}
	if err := e.install(context.Background(), "fake"); err == nil {
		t.Error("installed a plugin for a newer Hub")
	}
	e.down = true
	if l := e.list(context.Background(), true); l["catalog_error"] == nil || len(l["plugins"].([]view)) != 1 {
		t.Errorf("without the internet the last list should stay: %v", l)
	}
}

func TestBuiltin(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	on, apps, why, broken := true, []string{"chat"}, "", error(nil)
	b := Builtin{Manifest: pluginsdk.Manifest{ID: "snaps", Name: "Snaps", Version: "1.0.0"}, Page: "/snaps",
		Unavailable: func() string { return why }, UsedBy: func() ([]string, error) { return apps, broken }, Set: func(v bool) { on = v }}
	restart := func() {
		on = true
		e.builtins = nil
		e.AddBuiltin(b)
		e.StartAll()
	}

	// A Hub that already used it keeps it, and can't lose it while an app depends on it.
	restart()
	if !on || !e.load("snaps").Enabled || len(e.Pages()) != 1 {
		t.Fatal("an update switched off a feature in use")
	}
	if e.setEnabled("snaps", false) == nil || e.remove(ctx, "snaps") == nil || !on {
		t.Fatal("it was switched off under an app")
	}
	broken = errors.New("database is busy")
	if e.remove(ctx, "snaps") == nil || !on {
		t.Fatal("it was removed without knowing who uses it")
	}
	broken, apps = nil, nil

	// Unused, it can be removed; that lasts, and leaves the plugins folder alone.
	if err := e.remove(ctx, "snaps"); err != nil || on || len(e.Pages()) != 0 {
		t.Fatal(err, on)
	}
	restart()
	if on || e.load("snaps") != nil {
		t.Fatal("it came back after a restart")
	}
	if _, err := os.Stat(e.dir); err != nil {
		t.Fatal(err)
	}
	broken = errors.New("database is busy")
	restart()
	if !on {
		t.Fatal("it must stay on when the Hub can't tell whether it is used")
	}
	broken = nil
	restart()

	// Installing needs no catalog, but does need the Hub to be able to use it.
	e.down = true
	why = "no mesh"
	if err := e.install(ctx, "snaps"); err == nil || on {
		t.Fatal("installed though it can't work")
	}
	why = ""
	if err := e.install(ctx, "snaps"); err != nil || !on {
		t.Fatal(err, on)
	}
	if err := e.update(ctx, "snaps"); err == nil {
		t.Fatal("a built-in plugin has no updates of its own")
	}
	if err := e.setEnabled("snaps", false); err != nil || on {
		t.Fatal(err, on)
	}
	restart()
	if on {
		t.Fatal("turned off, it came back on after a restart")
	}
	n := 0
	for _, v := range e.list(ctx, true)["plugins"].([]view) {
		if v.ID == "snaps" {
			n++
			if !v.Builtin || !v.Installed || v.Running {
				t.Errorf("view: %+v", v)
			}
		}
	}
	if n != 1 {
		t.Errorf("listed %d times", n)
	}
}

func TestSettingsThatNeedAYes(t *testing.T) {
	e := newEnv(t)
	e.mustInstall()
	put := func(body string) *httptest.ResponseRecorder {
		c, w := testutil.NewContext("PUT", "/", body)
		c.Params = gin.Params{{Key: "id", Value: "fake"}}
		e.Settings(c)
		return w
	}
	if w := put(`{"settings":{"token":"taken"}}`); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "replace it?") || len(e.load("fake").Settings) != 0 {
		t.Errorf("unconfirmed: %d %s", w.Code, w.Body)
	}
	if w := put(`{"settings":{"token":"bad"},"confirmed":true}`); w.Code != http.StatusUnprocessableEntity {
		t.Errorf("a real error: %d %s", w.Code, w.Body)
	}
	if w := put(`{"settings":{"token":"taken"},"confirmed":true}`); w.Code != http.StatusOK || toMap(e.load("fake").Settings)["token"] != "taken" {
		t.Errorf("confirmed: %d %s", w.Code, w.Body)
	}
}
