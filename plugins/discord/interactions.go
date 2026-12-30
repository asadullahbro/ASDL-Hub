package main

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

// What Discord sends, and how we answer.
const (
	typePing         = 1
	typeCommand      = 2
	typeButton       = 3
	typeAutocomplete = 4

	replyPong          = 1
	replyMessage       = 4
	replyLater         = 5
	replyUpdateMessage = 7
	replyChoices       = 8
)

const (
	maxSkew     = 5 * time.Minute // how old a signed request may be
	confirmLife = 5 * time.Minute // how long a confirm button works
)

type user struct {
	ID string `json:"id"`
}

type interaction struct {
	Type   int    `json:"type"`
	AppID  string `json:"application_id"`
	Token  string `json:"token"`
	User   *user  `json:"user"` // in a direct message
	Member *struct {
		User user `json:"user"`
	} `json:"member"` // in a server
	Message struct {
		ID string `json:"id"`
	} `json:"message"`
	Data struct {
		Name     string `json:"name"`
		CustomID string `json:"custom_id"`
		Options  []struct {
			Name  string `json:"name"`
			Value any    `json:"value"`
		} `json:"options"`
	} `json:"data"`
}

func (in *interaction) userID() string {
	if in.Member != nil {
		return in.Member.User.ID
	}
	if in.User != nil {
		return in.User.ID
	}
	return ""
}

func (in *interaction) app() string {
	for _, o := range in.Data.Options {
		if o.Name == "app" {
			s, _ := o.Value.(string)
			return s
		}
	}
	return ""
}

// signedByDiscord checks the signature Discord puts on every request.
func signedByDiscord(publicKey, signature, timestamp string, body []byte, now time.Time) bool {
	key, err := hex.DecodeString(publicKey)
	if err != nil || len(key) != ed25519.PublicKeySize { // Verify panics on another size
		return false
	}
	sig, err := hex.DecodeString(signature)
	if err != nil {
		return false
	}
	secs, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil || now.Sub(time.Unix(secs, 0)).Abs() > maxSkew {
		return false
	}
	return ed25519.Verify(key, append([]byte(timestamp), body...), sig)
}

func answer(w http.ResponseWriter, status int, v obj) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

// ServeHTTP answers POST /interactions, which Discord calls for every command and button press.
func (b *Bot) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	bot := b.current()
	if bot == nil || r.URL.Path != interactionsPath || r.Method != http.MethodPost {
		answer(w, http.StatusNotFound, obj{"error": "not found"})
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 256<<10))
	if err != nil {
		answer(w, http.StatusRequestEntityTooLarge, obj{"error": "request too large"})
		return
	}
	if !signedByDiscord(bot.PublicKey, r.Header.Get("X-Signature-Ed25519"), r.Header.Get("X-Signature-Timestamp"), body, b.now()) {
		answer(w, http.StatusUnauthorized, obj{"error": "invalid request signature"})
		return
	}
	var in interaction
	if err := json.Unmarshal(body, &in); err != nil {
		answer(w, http.StatusBadRequest, obj{"error": "invalid JSON"})
		return
	}
	if in.Type == typePing {
		answer(w, http.StatusOK, obj{"type": replyPong})
		return
	}
	who := in.userID()
	allowed := who != "" && slices.Contains(bot.AllowedUsers, who)
	if in.Type == typeAutocomplete {
		choices := []obj{}
		if allowed {
			choices = b.suggest(who, in.app())
		}
		answer(w, http.StatusOK, obj{"type": replyChoices, "data": obj{"choices": choices}})
		return
	}
	if !allowed {
		log.Printf("🤖 Discord user %s is not allowed to use the bot", who)
		answer(w, http.StatusOK, obj{"type": replyMessage, "data": message("You're not allowed to use this Hub.", nil)})
		return
	}

	switch in.Type {
	case typeCommand:
		app := in.app()
		var work func() (string, []obj, error)
		switch in.Data.Name {
		case "status":
			work = plain(func() (string, error) { return b.status(who) })
		case "apps":
			work = plain(func() (string, error) { return b.apps(who) })
		case "logs":
			work = plain(func() (string, error) { return b.logs(who, app) })
		case "redeploy", "rollback":
			work = func() (string, []obj, error) { return b.ask(who, in.Data.Name, app) }
		default:
			answer(w, http.StatusOK, obj{"type": replyMessage, "data": message("I don't know that command.", nil)})
			return
		}
		answer(w, http.StatusOK, obj{"type": replyLater, "data": obj{"flags": ephemeral}})
		b.later(&in, work)
	case typeButton:
		b.press(w, &in, who)
	default:
		answer(w, http.StatusBadRequest, obj{"error": "unknown interaction type"})
	}
}

// press handles a button. Its ID is "logs:<app>" or "ask:<action>:<app>" on alerts, "do:<action>:<unix time>:<app>"
// on a confirmation, or "cancel".
func (b *Bot) press(w http.ResponseWriter, in *interaction, who string) {
	update := func(text string) {
		answer(w, http.StatusOK, obj{"type": replyUpdateMessage, "data": message(text, nil)})
	}
	kind, rest, _ := strings.Cut(in.Data.CustomID, ":")
	switch kind {
	case "cancel":
		update("Cancelled.")
		return
	case "logs":
		answer(w, http.StatusOK, obj{"type": replyLater, "data": obj{"flags": ephemeral}})
		b.later(in, plain(func() (string, error) { return b.logs(who, rest) }))
		return
	case "ask":
		if action, app, ok := strings.Cut(rest, ":"); ok && (action == "redeploy" || action == "rollback") {
			answer(w, http.StatusOK, obj{"type": replyLater, "data": obj{"flags": ephemeral}})
			b.later(in, func() (string, []obj, error) { return b.ask(who, action, app) })
			return
		}
	case "do":
		p := strings.SplitN(rest, ":", 3)
		if len(p) != 3 || (p[0] != "redeploy" && p[0] != "rollback") {
			break
		}
		asked, err := strconv.ParseInt(p[1], 10, 64)
		if err != nil || b.now().Sub(time.Unix(asked, 0)) > confirmLife {
			update("That took too long. Run the command again.")
			return
		}
		if !b.firstPress(in.Message.ID) {
			update("⏳ Already started.")
			return
		}
		update("⏳ Working on **" + p[2] + "**…")
		b.later(in, plain(func() (string, error) { return b.do(who, p[0], p[2]) }))
		return
	}
	answer(w, http.StatusOK, obj{"type": replyMessage, "data": message("I don't know that button.", nil)})
}

// firstPress is false when the confirmation was already used: a double click must not deploy twice.
func (b *Bot) firstPress(messageID string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	for id, t := range b.pressed {
		if now.Sub(t) > 2*confirmLife {
			delete(b.pressed, id)
		}
	}
	if _, used := b.pressed[messageID]; used {
		return false
	}
	b.pressed[messageID] = now
	return true
}

func plain(f func() (string, error)) func() (string, []obj, error) {
	return func() (string, []obj, error) {
		s, err := f()
		return s, nil, err
	}
}

// later does work in the background and then fills in the reply: Discord wants an answer within three seconds.
func (b *Bot) later(in *interaction, work func() (string, []obj, error)) {
	path := "/webhooks/" + in.AppID + "/" + in.Token + "/messages/@original"
	go func() {
		text, components, err := work()
		if err != nil {
			text, components = "⚠️ "+err.Error(), nil
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := b.request(ctx, "", http.MethodPatch, path, message(text, components), nil); err != nil {
			log.Printf("⚠️ Discord reply failed: %v", err)
		}
	}()
}

// suggest lists app names containing typed, for Discord to offer while someone types.
func (b *Bot) suggest(who, typed string) []obj {
	b.mu.Lock()
	names, fresh := b.names, b.now().Sub(b.namesAt) < 30*time.Second
	b.mu.Unlock()
	if !fresh {
		var list []appInfo
		if err := b.tool(who, "list_apps", nil, &list); err != nil {
			return []obj{}
		}
		names = make([]string, len(list))
		for i, a := range list {
			names[i] = a.Name
		}
		b.mu.Lock()
		b.names, b.namesAt = names, b.now()
		b.mu.Unlock()
	}
	out := []obj{}
	for _, n := range names {
		if len(out) < 25 && len(n) <= 100 && strings.Contains(strings.ToLower(n), strings.ToLower(typed)) {
			out = append(out, obj{"name": n, "value": n})
		}
	}
	return out
}
