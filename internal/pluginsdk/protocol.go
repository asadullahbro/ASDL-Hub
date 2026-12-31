// Package pluginsdk is what a Hub plugin and the Hub share. A plugin is a small program the Hub downloads when an admin
// installs it, and runs beside itself. They talk over two private unix sockets: the Hub calls the plugin on
// plugin.sock, and the plugin uses the Hub's tools, within the scopes shown at install, on hub.sock.
//
// It uses only the standard library, to keep plugins small.
package pluginsdk

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"time"
)

// API is the version of the protocol. The Hub only runs plugins made for the version it speaks.
const API = 1

// Environment variables a plugin is started with.
const (
	EnvPluginSocket = "ASDL_PLUGIN_SOCKET"
	EnvHubSocket    = "ASDL_HUB_SOCKET"
)

// AllowedScopes are the MCP scopes a plugin may ask for. Running commands on nodes is not one of them.
var AllowedScopes = []string{"read", "logs", "restart", "deploy"}

// Field is a setting; the Hub draws the form and stores the value encrypted.
type Field struct {
	Key         string `json:"key"`
	Label       string `json:"label"`
	Placeholder string `json:"placeholder,omitempty"`
	Help        string `json:"help,omitempty"`
	Default     string `json:"default,omitempty"`
	Secret      bool   `json:"secret,omitempty"`
	Required    bool   `json:"required,omitempty"`
}

// Channel makes a plugin a kind of notification channel. Fields are the settings of one channel.
type Channel struct {
	Description string  `json:"description"`
	Fields      []Field `json:"fields"`
}

// Manifest describes a plugin (plugin.json).
type Manifest struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Version     string `json:"version"`
	API         int    `json:"api"`
	// Scopes are what it may do on the Hub.
	Scopes []string `json:"scopes"`
	// Public plugins answer requests from the internet at Start.PublicURL.
	Public bool `json:"public,omitempty"`
	// Setup are the steps shown above the settings before the plugin is set up.
	Setup    []string `json:"setup,omitempty"`
	Settings []Field  `json:"settings,omitempty"`
	Channel  *Channel `json:"channel,omitempty"`
}

var (
	idRe      = regexp.MustCompile(`^[a-z][a-z0-9-]{1,21}$`)
	versionRe = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)
	keyRe     = regexp.MustCompile(`^[a-z][a-z0-9_]{0,39}$`)
)

func (m *Manifest) Validate() error {
	switch {
	case !idRe.MatchString(m.ID):
		return fmt.Errorf("invalid plugin id %q", m.ID)
	case m.Name == "":
		return errors.New("a plugin needs a name")
	case !versionRe.MatchString(m.Version):
		return fmt.Errorf("invalid version %q", m.Version)
	}
	for _, s := range m.Scopes {
		if !slices.Contains(AllowedScopes, s) {
			return fmt.Errorf("a plugin can't have the %q scope", s)
		}
	}
	fields := slices.Clone(m.Settings)
	if m.Channel != nil {
		fields = append(fields, m.Channel.Fields...)
	}
	for _, f := range fields {
		if !keyRe.MatchString(f.Key) || f.Label == "" {
			return fmt.Errorf("invalid setting %q", f.Key)
		}
	}
	return nil
}

// File is a plugin's program for one platform.
type File struct {
	Name   string `json:"name"`
	SHA256 string `json:"sha256"`
}

// Entry is a plugin in the catalog. Files are by platform ("linux-amd64") and sit next to the catalog.
type Entry struct {
	Manifest
	Files map[string]File `json:"files"`
}

// Catalog is plugins.json, published with every release.
type Catalog struct {
	Plugins []Entry `json:"plugins"`
}

// Start is what a plugin gets when it starts.
type Start struct {
	// PublicURL is where the internet reaches the plugin; empty without an https address or for private plugins.
	PublicURL string            `json:"public_url"`
	Settings  map[string]string `json:"settings"`
	// State is what the plugin returned when the settings were last saved.
	State map[string]string `json:"state"`
}

// Info is what the plugin's page shows.
type Info struct {
	Ready  bool   `json:"ready"` // set up and working
	Status string `json:"status"`
	Links  []Link `json:"links"`
}

type Link struct {
	Label string `json:"label"`
	URL   string `json:"url"`
}

// Event is an alert, as notify.Event writes it.
type Event struct {
	Type      string       `json:"event"`
	Level     string       `json:"level"`
	Title     string       `json:"title"`
	Message   string       `json:"message"`
	Fields    []EventField `json:"fields"`
	Details   string       `json:"details"`
	URL       string       `json:"url"`
	ProjectID string       `json:"project_id"`
	Project   string       `json:"project"`
	Node      string       `json:"node"`
	Time      time.Time    `json:"time"`
}

type EventField struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// Bodies of the calls between the two.
type (
	SaveRequest struct {
		Settings map[string]string `json:"settings"`
		// Confirmed is set when the admin was shown a NeedsYes and chose to go on.
		Confirmed bool `json:"confirmed,omitempty"`
	}
	SaveReply struct {
		State map[string]string `json:"state"`
	}
	NotifyRequest struct {
		Config map[string]string `json:"config"`
		Event  Event             `json:"event"`
	}
	CallRequest struct {
		User string         `json:"user"` // who in the plugin asked, for the Hub's log
		Tool string         `json:"tool"`
		Args map[string]any `json:"args"`
	}
	ErrorReply struct {
		Error string `json:"error"`
		// Confirm marks an error that is a question: see NeedsYes.
		Confirm bool `json:"confirm,omitempty"`
	}
)

// NeedsYes is what Save returns when it can go on, but only if the admin agrees to what the text says.
type NeedsYes string

func (n NeedsYes) Error() string { return string(n) }
