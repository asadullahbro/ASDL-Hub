package hubplugins

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"time"

	"github.com/asdl/hub/internal/pluginsdk"
)

// DefaultCatalog is the list of official plugins, published with every release. Their programs sit next to it.
const DefaultCatalog = "https://github.com/asadullahbro/ASDL-Hub/releases/latest/download/plugins.json"

const (
	catalogLife = 15 * time.Minute
	retryAfter  = time.Minute // after a failure
	maxProgram  = 100 << 20
)

// Platform is the kind of program this Hub can run.
const Platform = runtime.GOOS + "-" + runtime.GOARCH

var (
	fileRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,150}$`)
	sumRe  = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// catalog returns the plugins on offer. A failed refresh keeps the last list and returns it with the error.
func (m *Manager) catalog(ctx context.Context, refresh bool) ([]pluginsdk.Entry, error) {
	m.catalogMu.Lock()
	defer m.catalogMu.Unlock()
	life := catalogLife
	if m.catalogErr != nil {
		life = retryAfter
	}
	if !refresh && time.Since(m.catalogAt) < life {
		return m.entries, m.catalogErr
	}
	entries, err := m.fetchCatalog(ctx)
	if err == nil {
		m.entries = entries
	}
	m.catalogErr, m.catalogAt = err, time.Now()
	return m.entries, err
}

func (m *Manager) fetchCatalog(ctx context.Context) ([]pluginsdk.Entry, error) {
	resp, err := m.get(ctx, m.catalogURL)
	if err != nil {
		return nil, fmt.Errorf("could not load the plugin list: %w", err)
	}
	defer resp.Body.Close()
	var c pluginsdk.Catalog
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&c); err != nil {
		return nil, errors.New("the plugin list is not valid")
	}
	var out []pluginsdk.Entry
	for _, e := range c.Plugins {
		// A plugin made for a newer Hub may use things this one doesn't know: leave it out instead of failing.
		if e.Validate() != nil {
			continue
		}
		out = append(out, e)
	}
	return out, nil
}

func (m *Manager) get(ctx context.Context, target string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "ASDL-Hub")
	resp, err := m.web.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("the server answered %d", resp.StatusCode)
	}
	return resp, nil
}

// find returns id's entry from a fresh catalog, if this Hub can run it.
func (m *Manager) find(ctx context.Context, id string) (*pluginsdk.Entry, error) {
	entries, err := m.catalog(ctx, true)
	if err != nil {
		return nil, err
	}
	for i := range entries {
		if entries[i].ID == id {
			if why := unsupported(&entries[i]); why != "" {
				return nil, errors.New(why)
			}
			return &entries[i], nil
		}
	}
	return nil, errors.New("there is no such plugin")
}

// unsupported says why this Hub can't run e, or is empty.
func unsupported(e *pluginsdk.Entry) string {
	if e.API > pluginsdk.API {
		return "This plugin needs a newer Hub. Update the Hub first."
	}
	if e.API < pluginsdk.API {
		return "This plugin was made for an older Hub."
	}
	f, ok := e.Files[Platform]
	if !ok || !fileRe.MatchString(f.Name) || !sumRe.MatchString(f.SHA256) {
		return "This plugin isn't available for this server (" + Platform + ")."
	}
	return ""
}

// download fetches e's program into the plugins folder and returns its file name. It only gets its final name, and
// becomes executable, once its checksum is right.
func (m *Manager) download(ctx context.Context, e *pluginsdk.Entry) (string, error) {
	f := e.Files[Platform]
	base, err := url.Parse(m.catalogURL)
	if err != nil {
		return "", err
	}
	resp, err := m.get(ctx, base.JoinPath("..", f.Name).String())
	if err != nil {
		return "", fmt.Errorf("could not download %s: %w", e.Name, err)
	}
	defer resp.Body.Close()
	if err := os.MkdirAll(m.dir, 0o700); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(m.dir, ".download-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	sum := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, sum), io.LimitReader(resp.Body, maxProgram+1))
	if err != nil {
		return "", fmt.Errorf("the download of %s broke off: %w", e.Name, err)
	}
	if n > maxProgram {
		return "", fmt.Errorf("%s is too big", e.Name)
	}
	if hex.EncodeToString(sum.Sum(nil)) != f.SHA256 {
		return "", fmt.Errorf("the download of %s doesn't match its checksum; nothing was installed", e.Name)
	}
	if err := tmp.Chmod(0o700); err != nil {
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	name := e.ID + "-" + e.Version + "-" + f.SHA256[:12]
	return name, os.Rename(tmp.Name(), filepath.Join(m.dir, name))
}

func sha256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	sum := sha256.New()
	if _, err := io.Copy(sum, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(sum.Sum(nil)), nil
}
