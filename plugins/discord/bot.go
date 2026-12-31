package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/asdl/hub/internal/pluginsdk"
)

const interactionsPath = "/interactions"

// View Channel, Send Messages and Embed Links.
const permissions = 1<<10 | 1<<11 | 1<<14

// connection is a Discord application that is set up for this Hub.
type connection struct {
	Token, AppID, Name, PublicKey string
	// AllowedUsers are the Discord user IDs the bot obeys; it refuses everyone else.
	AllowedUsers []string
}

type Bot struct {
	hub    *pluginsdk.Hub
	client *http.Client
	api    string
	now    func() time.Time

	publicURL string

	mu      sync.Mutex
	conn    *connection
	pressed map[string]time.Time // confirmations already used, by message
	names   []string             // app names for autocomplete
	namesAt time.Time
}

func newBot(hub *pluginsdk.Hub) *Bot {
	return &Bot{hub: hub, client: &http.Client{Timeout: 10 * time.Second}, api: discordAPI, now: time.Now, pressed: map[string]time.Time{}}
}

func (b *Bot) current() *connection {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.conn
}

func (b *Bot) use(c *connection) {
	b.mu.Lock()
	b.conn = c
	b.mu.Unlock()
}

func (b *Bot) Start(s pluginsdk.Start) error {
	b.publicURL = s.PublicURL
	users, err := parseUsers(s.Settings["allowed_users"])
	if s.State["app_id"] == "" || err != nil {
		return nil // not set up yet
	}
	b.use(&connection{Token: s.Settings["token"], AppID: s.State["app_id"], Name: s.State["name"], PublicKey: s.State["public_key"], AllowedUsers: users})
	return nil
}

func (b *Bot) Info() pluginsdk.Info {
	c := b.current()
	if c == nil {
		if b.publicURL == "" {
			return pluginsdk.Info{Status: "Discord can only reach a Hub with an https address. Give this Hub a domain first."}
		}
		return pluginsdk.Info{Status: "Not set up yet"}
	}
	return pluginsdk.Info{Ready: true, Status: "Connected as " + c.Name, Links: []pluginsdk.Link{{Label: "Add it to a server",
		URL: fmt.Sprintf("https://discord.com/oauth2/authorize?client_id=%s&scope=bot+applications.commands&permissions=%d", c.AppID, permissions)}}}
}

var userID = regexp.MustCompile(`^[0-9]{17,20}$`)

func parseUsers(list string) ([]string, error) {
	users := []string{}
	for _, u := range strings.FieldsFunc(list, func(r rune) bool { return r == ',' || r == ' ' || r == '\n' || r == '\t' }) {
		if !userID.MatchString(u) {
			return nil, fmt.Errorf("%q is not a Discord user ID", u)
		}
		if !slices.Contains(users, u) {
			users = append(users, u)
		}
	}
	if len(users) == 0 {
		return nil, errors.New("add at least one Discord user ID")
	}
	return users, nil
}

func (b *Bot) Save(ctx context.Context, settings map[string]string, confirmed bool) (map[string]string, error) {
	users, err := parseUsers(settings["allowed_users"])
	if err != nil {
		return nil, err
	}
	next := b.current()
	if next != nil && next.Token == settings["token"] {
		changed := *next
		changed.AllowedUsers = users
		next = &changed
		b.use(next)
	} else if next, err = b.connect(ctx, settings["token"], users, confirmed); err != nil {
		return nil, err
	}
	return map[string]string{"app_id": next.AppID, "name": next.Name, "public_key": next.PublicKey}, nil
}

// connect points a Discord application at this Hub and gives it our commands. An application that is already
// used for something else is only taken over once that is confirmed, because it loses its own commands.
func (b *Bot) connect(ctx context.Context, token string, users []string, confirmed bool) (*connection, error) {
	if b.publicURL == "" {
		return nil, errors.New("Discord can only reach a Hub with an https address")
	}
	endpoint := b.publicURL + interactionsPath
	var app application
	if err := b.request(ctx, token, http.MethodGet, "/applications/@me", nil, &app); err != nil {
		return nil, err
	}
	var existing []struct {
		Name string `json:"name"`
	}
	if err := b.request(ctx, token, http.MethodGet, "/applications/"+app.ID+"/commands", nil, &existing); err != nil {
		return nil, err
	}
	// Commands without our endpoint belong to a bot that is running somewhere, even if a name matches one of ours.
	var lost []string
	for _, e := range existing {
		if !isOurs(e.Name) || app.InteractionsEndpointURL != endpoint {
			lost = append(lost, "/"+e.Name)
		}
	}
	if elsewhere := app.InteractionsEndpointURL != "" && app.InteractionsEndpointURL != endpoint; !confirmed && (elsewhere || len(lost) > 0) {
		return nil, inUse(app.Name, lost, elsewhere)
	}
	old := b.current()
	next := &connection{Token: token, AppID: app.ID, Name: app.Name, PublicKey: app.VerifyKey, AllowedUsers: users}
	// Used from here on: Discord tests the endpoint while we set it, and that needs the public key.
	b.use(next)
	err := b.request(ctx, token, http.MethodPatch, "/applications/@me", obj{"interactions_endpoint_url": endpoint}, nil)
	if err == nil {
		err = b.request(ctx, token, http.MethodPut, "/applications/"+app.ID+"/commands", commands, nil)
	}
	if err != nil {
		// Its commands are only replaced by the last step, so the address is all there is to put back.
		undo, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		if e := b.request(undo, token, http.MethodPatch, "/applications/@me", obj{"interactions_endpoint_url": app.InteractionsEndpointURL}, nil); e != nil {
			log.Printf("could not put back the address of %s: %v", app.Name, e)
		}
		b.use(old)
		return nil, err
	}
	if old != nil && old.AppID != app.ID {
		b.release(old)
	}
	return next, nil
}

// inUse asks whether to take over an application that something else uses.
func inUse(name string, commands []string, elsewhere bool) error {
	text := name + " is already used by another bot. "
	if n := len(commands); n > 0 {
		if n > 10 {
			commands = append(commands[:10:10], fmt.Sprintf("%d more", n-10))
		}
		text += "Its commands (" + strings.Join(commands, ", ") + ") will be replaced by the Hub's. "
	}
	if elsewhere {
		text += "It sends commands to another address now; they will come to this Hub instead. "
	}
	return pluginsdk.NeedsYes(text + "If that bot is still running, its commands stop working, and removing this plugin doesn't bring them back.")
}

// release takes our commands and endpoint off a Discord application.
func (b *Bot) release(c *connection) error {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	err := errors.Join(
		b.request(ctx, c.Token, http.MethodPut, "/applications/"+c.AppID+"/commands", []obj{}, nil),
		b.request(ctx, c.Token, http.MethodPatch, "/applications/@me", obj{"interactions_endpoint_url": ""}, nil))
	if err != nil {
		log.Printf("could not disconnect from %s: %v", c.Name, err)
	}
	return err
}

func (b *Bot) Remove(context.Context) error {
	c := b.current()
	if c == nil {
		return nil
	}
	b.use(nil)
	return b.release(c)
}

var levelColors = map[string]int{"info": 0xf29a00, "success": 0x22c55e, "warning": 0xf59e0b, "error": 0xef4444}

func embed(ev pluginsdk.Event) obj {
	text := cut(ev.Message, 3500)
	if ev.Details != "" {
		text = cut(ev.Message, 2000) + "\n```\n" + cut(strings.ReplaceAll(ev.Details, "```", "'''"), 1400) + "\n```"
	}
	e := obj{"title": cut(ev.Title, 256), "description": text, "color": levelColors[ev.Level],
		"timestamp": ev.Time.UTC().Format(time.RFC3339), "footer": obj{"text": "ASDL Hub"}}
	if ev.URL != "" {
		e["url"] = ev.URL
	}
	var fields []obj
	for _, f := range ev.Fields {
		fields = append(fields, obj{"name": cut(f.Name, 256), "value": cut(f.Value, 1024), "inline": true})
	}
	if fields != nil {
		e["fields"] = fields
	}
	return e
}

// Notify posts an alert to a channel, with buttons when an app is in trouble.
func (b *Bot) Notify(ctx context.Context, config map[string]string, ev pluginsdk.Event) error {
	c := b.current()
	if c == nil {
		return errors.New("set the Discord bot up on the Plugins page first")
	}
	channel := config["channel_id"]
	if !userID.MatchString(channel) {
		return errors.New("that is not a Discord channel ID")
	}
	msg := obj{"embeds": []obj{embed(ev)}, "allowed_mentions": obj{"parse": []string{}}}
	if ev.ProjectID != "" && (ev.Type == "deploy.failed" || ev.Type == "app.down") {
		msg["components"] = row(
			button(styleSecondary, "View logs", "logs:"+ev.ProjectID),
			button(stylePrimary, "Redeploy", "ask:redeploy:"+ev.ProjectID),
			button(styleDanger, "Roll back", "ask:rollback:"+ev.ProjectID))
	}
	return b.request(ctx, c.Token, http.MethodPost, "/channels/"+channel+"/messages", msg, nil)
}
