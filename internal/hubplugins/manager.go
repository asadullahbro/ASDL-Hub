// Package hubplugins installs and runs plugins of the Hub itself. The Hub ships without any: an admin picks one from the
// catalog, and only then is its program downloaded, checked and started next to the Hub. See pluginsdk for how the two
// talk.
package hubplugins

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/asdl/hub/internal/models"
	"github.com/asdl/hub/internal/notify"
	"github.com/asdl/hub/internal/pluginsdk"
)

// PublicPath is where the internet reaches public plugins.
const PublicPath = "/api/v1/hub-plugins/:id/public/*path"

// Call runs one of the Hub's MCP tools for a plugin.
type Call func(who string, scopes []string, tool string, args map[string]any) (any, error)

type Manager struct {
	db         *gorm.DB
	dir        string
	hubURL     string
	catalogURL string
	call       Call
	web        *http.Client
	hurry      time.Duration // divides the wait before a restart; more than 1 in tests
	builtins   []Builtin     // set before the Hub serves anything

	change sync.Mutex // one install, update, removal or settings change at a time

	mu      sync.Mutex
	runners map[string]*runner

	catalogMu  sync.Mutex
	entries    []pluginsdk.Entry
	catalogAt  time.Time
	catalogErr error
}

func New(db *gorm.DB, dir, hubURL, catalogURL string, call Call) *Manager {
	if catalogURL == "" {
		catalogURL = DefaultCatalog
	}
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs // programs run in a folder of their own
	}
	return &Manager{db: db, dir: dir, hubURL: strings.TrimRight(hubURL, "/"), catalogURL: catalogURL, call: call,
		web: &http.Client{Timeout: 90 * time.Second}, hurry: 1, runners: map[string]*runner{}}
}

func (m *Manager) load(id string) *models.HubPlugin {
	var rec models.HubPlugin
	if m.db.Limit(1).Find(&rec, "id = ?", id).RowsAffected == 0 {
		return nil
	}
	return &rec
}

func (m *Manager) installed() []models.HubPlugin {
	var list []models.HubPlugin
	m.db.Order("id").Find(&list)
	return list
}

// StartAll starts the plugins that are turned on.
func (m *Manager) StartAll() {
	m.change.Lock()
	defer m.change.Unlock()
	list := m.installed()
	// Leftovers of a download or an update the Hub was stopped in.
	files, _ := os.ReadDir(m.dir)
	for _, f := range files {
		if !slices.ContainsFunc(list, func(r models.HubPlugin) bool { return r.File == f.Name() }) {
			os.Remove(filepath.Join(m.dir, f.Name()))
		}
	}
	for _, rec := range list {
		if rec.Enabled && m.builtin(rec.ID) == nil {
			m.fetchMissing(&rec)
			m.start(&rec, true)
		}
	}
}

// fetchMissing downloads a plugin's program again if it is gone: a Hub restored from a backup has the plugin's settings,
// but not its program.
func (m *Manager) fetchMissing(rec *models.HubPlugin) {
	if _, err := os.Stat(filepath.Join(m.dir, rec.File)); !os.IsNotExist(err) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	e, err := m.find(ctx, rec.ID)
	if err == nil && slices.ContainsFunc(e.Scopes, func(s string) bool { return !slices.Contains(rec.Manifest.Scopes, s) }) {
		err = errors.New("its new version wants more access; remove the plugin and install it again")
	}
	var file string
	if err == nil {
		file, err = m.download(ctx, e)
	}
	if err != nil {
		log.Printf("⚠️ Plugin %s has no program, and it could not be downloaded again: %v", rec.ID, err)
		return
	}
	rec.Manifest, rec.File, rec.SHA256 = e.Manifest, file, e.Files[Platform].SHA256
	if err := m.db.Save(rec).Error; err != nil {
		log.Printf("⚠️ Plugin %s: %v", rec.ID, err)
	}
}

// Close stops every plugin.
func (m *Manager) Close() {
	m.change.Lock()
	defer m.change.Unlock()
	m.mu.Lock()
	ids := make([]string, 0, len(m.runners))
	for id := range m.runners {
		ids = append(ids, id)
	}
	m.mu.Unlock()
	for _, id := range ids {
		m.stop(id)
	}
}

func (m *Manager) publicURL(man *pluginsdk.Manifest) string {
	if !man.Public || !strings.HasPrefix(m.hubURL, "https://") {
		return ""
	}
	return m.hubURL + "/api/v1/hub-plugins/" + man.ID + "/public"
}

func toMap(vars []models.EnvVar) map[string]string {
	out := make(map[string]string, len(vars))
	for _, v := range vars {
		out[v.Key] = v.Value
	}
	return out
}

func toVars(values map[string]string) models.SecretEnvVars {
	out := make(models.SecretEnvVars, 0, len(values))
	for k, v := range values {
		out = append(out, models.EnvVar{Key: k, Value: v})
	}
	slices.SortFunc(out, func(a, b models.EnvVar) int { return strings.Compare(a.Key, b.Key) })
	return out
}

// install downloads and starts a plugin.
func (m *Manager) install(ctx context.Context, id string) error {
	m.change.Lock()
	defer m.change.Unlock()
	if m.load(id) != nil {
		return errors.New("this plugin is already installed")
	}
	if b := m.builtin(id); b != nil {
		return m.switchBuiltin(b, true)
	}
	e, err := m.find(ctx, id)
	if err != nil {
		return err
	}
	file, err := m.download(ctx, e)
	if err != nil {
		return err
	}
	rec := &models.HubPlugin{ID: id, Manifest: e.Manifest, File: file, SHA256: e.Files[Platform].SHA256, Enabled: true, InstalledAt: time.Now()}
	if err := m.start(rec, false); err != nil {
		m.stop(id)
		os.Remove(filepath.Join(m.dir, file))
		return err
	}
	if err := m.db.Create(rec).Error; err != nil {
		m.stop(id)
		os.Remove(filepath.Join(m.dir, file))
		return err
	}
	log.Printf("🧩 Installed plugin %s %s", id, e.Version)
	return nil
}

// update moves a plugin to the catalog's version, and back to the old one if the new one doesn't start.
func (m *Manager) update(ctx context.Context, id string) error {
	m.change.Lock()
	defer m.change.Unlock()
	old := m.load(id)
	if old == nil {
		return errNotInstalled
	}
	if m.builtin(id) != nil {
		return errors.New("this plugin updates with the Hub")
	}
	e, err := m.find(ctx, id)
	if err != nil {
		return err
	}
	if e.Version == old.Manifest.Version {
		return errors.New("this plugin is already up to date")
	}
	file, err := m.download(ctx, e)
	if err != nil {
		return err
	}
	rec := *old
	rec.Manifest, rec.File, rec.SHA256 = e.Manifest, file, e.Files[Platform].SHA256
	if old.Enabled {
		m.stop(id)
		err = m.start(&rec, false)
	}
	if err == nil {
		err = m.db.Save(&rec).Error
	}
	if err != nil {
		if old.Enabled {
			m.stop(id)
			m.start(old, true)
		}
		if file != old.File {
			os.Remove(filepath.Join(m.dir, file))
		}
		return fmt.Errorf("the update failed, so version %s was kept: %w", old.Manifest.Version, err)
	}
	if file != old.File {
		os.Remove(filepath.Join(m.dir, old.File))
	}
	log.Printf("🧩 Updated plugin %s from %s to %s", id, old.Manifest.Version, e.Version)
	return nil
}

func (m *Manager) setEnabled(id string, on bool) error {
	m.change.Lock()
	defer m.change.Unlock()
	rec := m.load(id)
	if rec == nil {
		return errNotInstalled
	}
	if b := m.builtin(id); b != nil {
		return m.switchBuiltin(b, on)
	}
	m.stop(id)
	rec.Enabled = on
	if err := m.db.Save(rec).Error; err != nil {
		return err
	}
	if on {
		return m.start(rec, false)
	}
	return nil
}

// remove deletes a plugin with its settings. The plugin first gets the chance to clean up, but can't prevent it.
func (m *Manager) remove(ctx context.Context, id string) error {
	m.change.Lock()
	defer m.change.Unlock()
	rec := m.load(id)
	if rec == nil {
		return errNotInstalled
	}
	if b := m.builtin(id); b != nil {
		return m.removeBuiltin(b)
	}
	p, _ := m.process(id)
	if p == nil && len(rec.Settings) > 0 { // turned off, but it may have something to clean up
		if m.start(rec, false) == nil {
			p, _ = m.process(id)
		}
	}
	if p != nil {
		ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		if err := pluginsdk.Do(ctx, p.client, http.MethodDelete, "/settings", nil, nil); err != nil {
			log.Printf("⚠️ Plugin %s could not clean up: %v", id, err)
		}
		cancel()
	}
	m.stop(id)
	if err := m.db.Delete(&models.HubPlugin{}, "id = ?", id).Error; err != nil {
		return err
	}
	os.Remove(filepath.Join(m.dir, rec.File))
	log.Printf("🧩 Removed plugin %s", id)
	return nil
}

// configure checks new settings with the plugin and saves them. A secret left empty or masked keeps its value.
func (m *Manager) configure(ctx context.Context, id string, given map[string]string, confirmed bool) error {
	m.change.Lock()
	defer m.change.Unlock()
	rec := m.load(id)
	if rec == nil {
		return errNotInstalled
	}
	p, _ := m.process(id)
	if p == nil {
		return errors.New("the plugin isn't running")
	}
	old := toMap(rec.Settings)
	settings := map[string]string{}
	for _, f := range rec.Manifest.Settings {
		v := strings.TrimSpace(given[f.Key])
		if f.Secret && (v == "" || v == models.MaskedValue) {
			v = old[f.Key]
		}
		if v == "" {
			v = f.Default
		}
		if v == "" && f.Required {
			return fmt.Errorf("%s is required", f.Label)
		}
		settings[f.Key] = v
	}
	var reply pluginsdk.SaveReply
	if err := pluginsdk.Do(ctx, p.client, http.MethodPut, "/settings", pluginsdk.SaveRequest{Settings: settings, Confirmed: confirmed}, &reply); err != nil {
		return err
	}
	rec.Settings, rec.State = toVars(settings), toVars(reply.State)
	return m.db.Save(rec).Error
}

// Channels are the notification channel types that running plugins add.
func (m *Manager) Channels() []notify.NotificationType {
	var out []notify.NotificationType
	for _, rec := range m.installed() {
		c, id := rec.Manifest.Channel, rec.ID
		if c == nil || !rec.Enabled {
			continue
		}
		fields := make([]notify.NotificationField, len(c.Fields))
		for i, f := range c.Fields {
			fields[i] = notify.NotificationField(f)
		}
		out = append(out, notify.PluginType(id, rec.Manifest.Name, c.Description, fields, func(ctx context.Context, cfg map[string]string, ev notify.Event) error {
			p, _ := m.process(id)
			if p == nil {
				return errors.New("the plugin isn't running")
			}
			return pluginsdk.Do(ctx, p.client, http.MethodPost, "/notify", map[string]any{"config": cfg, "event": ev}, nil)
		}))
	}
	return out
}

// Public hands requests from the internet to a public plugin.
func (m *Manager) Public(c *gin.Context) {
	rec := m.load(c.Param("id"))
	var p *process
	if rec != nil && rec.Manifest.Public {
		p, _ = m.process(rec.ID)
	}
	if p == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
		return
	}
	path := "/public" + c.Param("path")
	proxy := httputil.ReverseProxy{
		Transport: p.client.Transport,
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(&url.URL{Scheme: "http", Host: "plugin"})
			r.Out.URL.Path, r.Out.URL.RawPath = path, ""
			// The visitor may be signed in to the Hub: that is none of the plugin's business.
			r.Out.Header.Del("Cookie")
			r.Out.Header.Del("Authorization")
		},
		ModifyResponse: func(r *http.Response) error {
			// What a plugin answers must not act as a page of the Hub.
			r.Header.Del("Set-Cookie")
			r.Header.Set("Content-Security-Policy", "sandbox; default-src 'none'")
			r.Header.Set("X-Content-Type-Options", "nosniff")
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			pluginsdk.Reply(w, nil, errors.New("the plugin did not answer"))
		},
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 1<<20)
	proxy.ServeHTTP(c.Writer, c.Request)
}
