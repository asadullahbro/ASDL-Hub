package main

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"
)

type obj = map[string]any

// Discord's numbers for what we use of its API.
const (
	ephemeral = 64 // only the person who asked sees the message

	stylePrimary   = 1
	styleSecondary = 2
	styleDanger    = 4
)

var appOption = []obj{{"type": 3, "name": "app", "description": "The app", "required": true, "autocomplete": true}}

var commands = []obj{
	{"name": "status", "description": "How the Hub, its nodes and apps are doing"},
	{"name": "apps", "description": "Every app, where it runs and its health"},
	{"name": "logs", "description": "The last lines of an app's log", "options": appOption},
	{"name": "redeploy", "description": "Deploy an app's current version again", "options": appOption},
	{"name": "rollback", "description": "Put an app's previous version back", "options": appOption},
}

func isOurs(command string) bool {
	for _, c := range commands {
		if c["name"] == command {
			return true
		}
	}
	return false
}

func button(style int, label, id string) obj {
	return obj{"type": 2, "style": style, "label": label, "custom_id": id}
}

func row(buttons ...obj) []obj { return []obj{{"type": 1, "components": buttons}} }

// message is a reply only the person who asked sees, and that can't ping anyone.
func message(text string, components []obj) obj {
	if components == nil {
		components = []obj{}
	}
	return obj{"content": cut(text, 1950), "flags": ephemeral, "components": components, "allowed_mentions": obj{"parse": []string{}}}
}

func cut(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

// tool runs one of the Hub's tools and decodes its answer into out.
func (b *Bot) tool(user, name string, args obj, out any) error {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	return b.hub.Call(ctx, user, name, args, out)
}

type appInfo struct {
	Name         string    `json:"name"`
	Node         string    `json:"node"`
	Status       string    `json:"status"`
	Health       string    `json:"health"`
	LastDeployed time.Time `json:"last_deployed"`
}

func (a appInfo) line() string {
	icon := "🟢"
	switch {
	case a.Status == "failed" || a.Health == "unhealthy":
		icon = "🔴"
	case a.Status != "running" || a.Health == "degraded" || a.Health == "migrating":
		icon = "🟡"
	}
	s := fmt.Sprintf("%s **%s**: %s", icon, a.Name, a.Status)
	if a.Health != "" {
		s += ", " + a.Health
	}
	if a.Node != "" {
		s += " on " + a.Node
	}
	if !a.LastDeployed.IsZero() {
		s += fmt.Sprintf(", deployed <t:%d:R>", a.LastDeployed.Unix())
	}
	return s
}

func (b *Bot) status(user string) (string, error) {
	var s struct {
		Online    int       `json:"nodes_online"`
		Total     int       `json:"nodes_total"`
		Offline   []string  `json:"nodes_offline"`
		Apps      int       `json:"apps"`
		Attention []appInfo `json:"apps_needing_attention"`
	}
	if err := b.tool(user, "hub_status", nil, &s); err != nil {
		return "", err
	}
	lines := []string{fmt.Sprintf("**Nodes:** %d of %d online", s.Online, s.Total)}
	if len(s.Offline) > 0 {
		lines = append(lines, "Offline: "+strings.Join(s.Offline, ", "))
	}
	if len(s.Attention) == 0 {
		lines = append(lines, fmt.Sprintf("**Apps:** all %d fine", s.Apps))
	} else {
		lines = append(lines, fmt.Sprintf("**Apps:** %d of %d need attention", len(s.Attention), s.Apps))
		for _, a := range s.Attention {
			lines = append(lines, a.line())
		}
	}
	return strings.Join(lines, "\n"), nil
}

func (b *Bot) apps(user string) (string, error) {
	var list []appInfo
	if err := b.tool(user, "list_apps", nil, &list); err != nil {
		return "", err
	}
	if len(list) == 0 {
		return "There are no apps yet.", nil
	}
	lines := make([]string, len(list))
	for i, a := range list {
		lines[i] = a.line()
	}
	return strings.Join(lines, "\n"), nil
}

var ansi = regexp.MustCompile("\x1b\\[[0-9;?]*[A-Za-z]")

func (b *Bot) logs(user, app string) (string, error) {
	var out string
	if err := b.tool(user, "app_logs", obj{"app": app, "lines": 60}, &out); err != nil {
		return "", err
	}
	out = strings.TrimSpace(strings.ReplaceAll(ansi.ReplaceAllString(out, ""), "```", "'''"))
	if out == "" {
		return "The log is empty.", nil
	}
	if r := []rune(out); len(r) > 1800 { // the newest lines are the interesting ones
		out = "…" + string(r[len(r)-1800:])
	}
	return "```\n" + out + "\n```", nil
}

// ask describes what action would do to app and offers a button to go ahead.
func (b *Bot) ask(user, action, app string) (string, []obj, error) {
	var a appInfo
	if err := b.tool(user, "get_app", obj{"app": app}, &a); err != nil {
		return "", nil, err
	}
	text, label, style := fmt.Sprintf("Redeploy **%s**? It may be down for a moment.", a.Name), "Redeploy", stylePrimary
	if action == "rollback" {
		var p struct {
			Current  string `json:"current_image"`
			Previous *struct {
				Image string `json:"image"`
			} `json:"previous"`
		}
		if err := b.tool(user, "rollback_preview", obj{"app": app}, &p); err != nil {
			return "", nil, err
		}
		if p.Previous == nil {
			return fmt.Sprintf("**%s** has no earlier version to go back to.", a.Name), nil, nil
		}
		text = fmt.Sprintf("Roll **%s** back?\nNow: `%s`\nBack to: `%s`", a.Name, p.Current, p.Previous.Image)
		label, style = "Roll back", styleDanger
	}
	id := fmt.Sprintf("do:%s:%d:%s", action, b.now().Unix(), a.Name)
	if len(id) > 100 { // Discord's limit
		return "", nil, fmt.Errorf("%s's name is too long for a Discord button; use the dashboard", a.Name)
	}
	return text, row(button(style, label, id), button(styleSecondary, "Cancel", "cancel")), nil
}

// do carries out a confirmed action.
func (b *Bot) do(user, action, app string) (string, error) {
	name, args, done := "deploy_app", obj{"app": app}, "was redeployed"
	if action == "rollback" {
		name, args, done = "rollback_app", obj{"app": app, "confirm": true}, "was rolled back"
	}
	var res struct {
		Finished bool `json:"finished"`
	}
	if err := b.tool(user, name, args, &res); err != nil {
		return "", err
	}
	if !res.Finished {
		return fmt.Sprintf("⏳ **%s** is still deploying. Check it with `/apps`.", app), nil
	}
	return fmt.Sprintf("✅ **%s** %s.", app, done), nil
}
