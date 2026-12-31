package hubplugins

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/asdl/hub/internal/models"
	"github.com/asdl/hub/internal/pluginsdk"
)

var errNotInstalled = errors.New("this plugin is not installed")

// view is a plugin as the dashboard shows it. Manifest is the installed one, or the catalog's when it isn't installed.
type view struct {
	pluginsdk.Manifest
	Installed bool `json:"installed"`
	Enabled   bool `json:"enabled"`
	Running   bool `json:"running"`
	// Problem is why it can't be installed, or isn't running.
	Problem string `json:"problem,omitempty"`
	// Update is the version it can be updated to, and NewScopes what that one may do that this one may not.
	Update    string            `json:"update,omitempty"`
	NewScopes []string          `json:"new_scopes,omitempty"`
	Values    map[string]string `json:"values,omitempty"`
	Info      *pluginsdk.Info   `json:"info,omitempty"`
	// These are for plugins that are part of the Hub.
	Builtin    bool   `json:"builtin,omitempty"`
	Page       string `json:"page,omitempty"`
	RemoveNote string `json:"remove_note,omitempty"`
}

func (m *Manager) view(ctx context.Context, rec *models.HubPlugin) view {
	v := view{Manifest: rec.Manifest, Installed: true, Enabled: rec.Enabled, Values: toMap(rec.Settings)}
	for _, f := range rec.Manifest.Settings {
		if f.Secret && v.Values[f.Key] != "" {
			v.Values[f.Key] = models.MaskedValue
		}
	}
	p, err := m.process(rec.ID)
	if err != nil {
		v.Problem = "It " + strings.TrimPrefix(err.Error(), "it ")
	}
	if p == nil {
		return v
	}
	v.Running = true
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var info pluginsdk.Info
	if err := pluginsdk.Do(ctx, p.client, http.MethodGet, "/info", nil, &info); err != nil {
		v.Problem = "The plugin doesn't answer."
		return v
	}
	// Links end up in the dashboard: only ones that lead to a website.
	info.Links = slices.DeleteFunc(info.Links, func(l pluginsdk.Link) bool { return !strings.HasPrefix(l.URL, "https://") })
	v.Info = &info
	return v
}

func (m *Manager) list(ctx context.Context, refresh bool) gin.H {
	entries, err := m.catalog(ctx, refresh)
	out, seen := []view{}, map[string]int{}
	for i := range m.builtins {
		b := &m.builtins[i]
		seen[b.ID] = len(out)
		out = append(out, b.view(m.load(b.ID)))
	}
	for _, rec := range m.installed() {
		if m.builtin(rec.ID) != nil {
			continue
		}
		seen[rec.ID] = len(out)
		out = append(out, m.view(ctx, &rec))
	}
	for i := range entries {
		e := &entries[i]
		at, installed := seen[e.ID]
		if !installed {
			out = append(out, view{Manifest: e.Manifest, Problem: unsupported(e)})
			continue
		}
		v := &out[at]
		if v.Builtin {
			continue
		}
		if e.Version != v.Version && unsupported(e) == "" {
			v.Update = e.Version
			for _, s := range e.Scopes {
				if !slices.Contains(v.Scopes, s) {
					v.NewScopes = append(v.NewScopes, s)
				}
			}
		}
	}
	res := gin.H{"plugins": out}
	if err != nil {
		res["catalog_error"] = err.Error()
	}
	return res
}

// List handles GET /hub-plugins: what is installed and what can be.
func (m *Manager) List(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), 12*time.Second)
	defer cancel()
	c.JSON(http.StatusOK, m.list(ctx, c.Query("refresh") == "1"))
}

// ListPages handles GET /hub-plugins/pages: what the menu shows, for every role.
func (m *Manager) ListPages(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"pages": m.Pages()}) }

// act runs one change and answers with the new list.
func (m *Manager) act(c *gin.Context, work func(ctx context.Context, id string) error) {
	// The Hub's server gives every response 15 seconds; a download may take longer.
	_ = http.NewResponseController(c.Writer).SetWriteDeadline(time.Now().Add(130 * time.Second))
	// Not the request's context: closing the page halfway must not break off an install.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(c.Request.Context()), 110*time.Second)
	defer cancel()
	if err := work(ctx, c.Param("id")); err != nil {
		status := http.StatusUnprocessableEntity
		if errors.Is(err, errNotInstalled) {
			status = http.StatusNotFound
		}
		var ask pluginsdk.NeedsYes
		if errors.As(err, &ask) {
			status = http.StatusConflict // the dashboard asks, and sends it again with "confirmed"
		}
		c.JSON(status, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, m.list(ctx, false))
}

// Install handles POST /hub-plugins/:id/install.
func (m *Manager) Install(c *gin.Context) { m.act(c, m.install) }

// Update handles POST /hub-plugins/:id/update.
func (m *Manager) Update(c *gin.Context) { m.act(c, m.update) }

// Remove handles DELETE /hub-plugins/:id.
func (m *Manager) Remove(c *gin.Context) { m.act(c, m.remove) }

// Enabled handles PUT /hub-plugins/:id/enabled {"enabled": bool}.
func (m *Manager) Enabled(c *gin.Context) {
	var req struct {
		Enabled *bool `json:"enabled"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || req.Enabled == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": `expected {"enabled": true|false}`})
		return
	}
	m.act(c, func(_ context.Context, id string) error { return m.setEnabled(id, *req.Enabled) })
}

// Settings handles PUT /hub-plugins/:id/settings {"settings": {key: value}, "confirmed": bool}. It answers 409 when the
// plugin wants the admin to agree to something first.
func (m *Manager) Settings(c *gin.Context) {
	var req pluginsdk.SaveRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	m.act(c, func(ctx context.Context, id string) error {
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		return m.configure(ctx, id, req.Settings, req.Confirmed)
	})
}
