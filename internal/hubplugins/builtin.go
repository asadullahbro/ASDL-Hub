package hubplugins

import (
	"fmt"
	"log"
	"slices"
	"strings"
	"time"

	"github.com/asdl/hub/internal/models"
	"github.com/asdl/hub/internal/pluginsdk"
)

// Builtin is a plugin whose code is part of the Hub, because the Hub's own work depends on it. It is offered, turned on
// and removed like any other, but there is nothing to download, and it updates with the Hub.
type Builtin struct {
	pluginsdk.Manifest
	// Page is its page in the dashboard.
	Page string
	// RemoveNote says what removing it does.
	RemoveNote string
	// Unavailable says why this Hub can't use it, or is empty.
	Unavailable func() string
	// UsedBy lists the apps that depend on it. While there are any it can't be turned off.
	UsedBy func() ([]string, error)
	// Status is what its card says; without it, the apps that use it.
	Status func() pluginsdk.Info
	// Set turns the feature on or off.
	Set func(on bool)
}

// AddBuiltin offers b and turns it on or off as it was left. Call it before StartAll. A Hub that already used the
// feature before it became a plugin gets it installed, so an update never switches off something apps depend on.
func (m *Manager) AddBuiltin(b Builtin) {
	m.change.Lock()
	defer m.change.Unlock()
	m.builtins = append(m.builtins, b)
	var rec models.HubPlugin
	found := m.db.Limit(1).Find(&rec, "id = ?", b.ID)
	on := found.RowsAffected > 0 && rec.Enabled
	if !on {
		apps, err := b.UsedBy()
		if found.Error != nil || err != nil {
			log.Printf("⚠️ Could not check whether apps use %s, so it stays on: %v %v", b.ID, found.Error, err)
			b.Set(true)
			return
		}
		if len(apps) > 0 {
			on = true
			if err := m.saveBuiltin(&b, true); err != nil {
				log.Printf("⚠️ Could not save that %s is on: %v", b.ID, err)
			}
		}
	}
	b.Set(on)
}

func (m *Manager) builtin(id string) *Builtin {
	for i := range m.builtins {
		if m.builtins[i].ID == id {
			return &m.builtins[i]
		}
	}
	return nil
}

func (m *Manager) saveBuiltin(b *Builtin, on bool) error {
	rec := m.load(b.ID)
	if rec == nil {
		rec = &models.HubPlugin{ID: b.ID, InstalledAt: time.Now()}
	}
	rec.Manifest, rec.Enabled = b.Manifest, on
	return m.db.Save(rec).Error
}

// switchBuiltin turns b on or off. The caller holds m.change.
func (m *Manager) switchBuiltin(b *Builtin, on bool) error {
	if on {
		if why := b.Unavailable(); why != "" {
			return fmt.Errorf("%s", why)
		}
	} else if err := b.free(); err != nil {
		return err
	}
	if err := m.saveBuiltin(b, on); err != nil {
		return err
	}
	b.Set(on)
	return nil
}

func (m *Manager) removeBuiltin(b *Builtin) error {
	if err := b.free(); err != nil {
		return err
	}
	if err := m.db.Delete(&models.HubPlugin{}, "id = ?", b.ID).Error; err != nil {
		return err
	}
	b.Set(false)
	return nil
}

// free is an error while apps depend on b.
func (b *Builtin) free() error {
	apps, err := b.UsedBy()
	if err != nil {
		return fmt.Errorf("could not check which apps use it: %w", err)
	}
	if len(apps) > 0 {
		return fmt.Errorf("it is still used by %s. Turn it off there first", strings.Join(apps, ", "))
	}
	return nil
}

func (b *Builtin) view(rec *models.HubPlugin) view {
	v := view{Manifest: b.Manifest, Builtin: true, Page: b.Page, RemoveNote: b.RemoveNote, Problem: b.Unavailable()}
	if rec == nil {
		return v
	}
	v.Installed, v.Enabled = true, rec.Enabled
	v.Running = rec.Enabled && v.Problem == ""
	if v.Running && b.Status != nil {
		info := b.Status()
		v.Info = &info
	} else if apps, err := b.UsedBy(); v.Running && err == nil {
		v.Info = &pluginsdk.Info{Ready: true, Status: "Not used by any app yet"}
		if len(apps) > 0 {
			v.Info.Status = "Used by " + strings.Join(apps, ", ")
		}
	}
	return v
}

// Pages are the dashboard pages of the built-in plugins that are on.
func (m *Manager) Pages() []string {
	pages := []string{}
	for _, rec := range m.installed() {
		if b := m.builtin(rec.ID); b != nil && rec.Enabled && !slices.Contains(pages, b.Page) {
			pages = append(pages, b.Page)
		}
	}
	return pages
}
