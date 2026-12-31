package pluginsdk

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"time"
)

// Plugin is what a plugin implements.
type Plugin interface {
	// Start hands over the saved settings. It runs once, before anything else.
	Start(Start) error
	// Save checks and applies new settings, and returns what to remember with them. After an error the old settings
	// must still apply. It may return a NeedsYes; if the admin agrees, it is called again with confirmed set.
	Save(ctx context.Context, settings map[string]string, confirmed bool) (state map[string]string, err error)
	// Remove undoes what the plugin set up elsewhere, before it is removed.
	Remove(ctx context.Context) error
	Info() Info
	// Notify delivers an alert to a channel of the plugin's kind.
	Notify(ctx context.Context, config map[string]string, ev Event) error
	// ServeHTTP answers public requests; the path is relative to Start.PublicURL.
	ServeHTTP(http.ResponseWriter, *http.Request)
}

// Hub calls the Hub's tools.
type Hub struct{ client *http.Client }

// UnixClient is an HTTP client that sends every request to a unix socket.
func UnixClient(socket string) *http.Client {
	return &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", socket)
	}}}
}

// Call runs one of the Hub's MCP tools and decodes its answer into out.
func (h *Hub) Call(ctx context.Context, user, tool string, args map[string]any, out any) error {
	return Do(ctx, h.client, http.MethodPost, "/call", CallRequest{User: user, Tool: tool, Args: args}, out)
}

// Do sends a JSON request over a socket client. An answer of 300 or more becomes an error with the other side's words.
func Do(ctx context.Context, client *http.Client, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://plugin"+path, body)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		var e ErrorReply
		if json.Unmarshal(raw, &e) != nil || e.Error == "" {
			e.Error = fmt.Sprintf("answered %d", resp.StatusCode)
		}
		if e.Confirm {
			return NeedsYes(e.Error)
		}
		return errors.New(e.Error)
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(raw, out)
}

// Reply writes v as JSON, or err as an ErrorReply.
func Reply(w http.ResponseWriter, v any, err error) {
	w.Header().Set("Content-Type", "application/json")
	if err != nil {
		w.WriteHeader(http.StatusUnprocessableEntity)
		var ask NeedsYes
		v = ErrorReply{Error: err.Error(), Confirm: errors.As(err, &ask)}
	}
	json.NewEncoder(w).Encode(v)
}

// Handler serves p the way the Hub calls it.
func Handler(p Plugin) http.Handler {
	read := func(w http.ResponseWriter, r *http.Request, v any) bool {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(v); err != nil {
			Reply(w, nil, err)
			return false
		}
		return true
	}
	ok := struct{}{}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) { Reply(w, ok, nil) })
	mux.HandleFunc("GET /info", func(w http.ResponseWriter, r *http.Request) { Reply(w, p.Info(), nil) })
	mux.HandleFunc("POST /start", func(w http.ResponseWriter, r *http.Request) {
		var s Start
		if read(w, r, &s) {
			Reply(w, ok, p.Start(s))
		}
	})
	mux.HandleFunc("PUT /settings", func(w http.ResponseWriter, r *http.Request) {
		var s SaveRequest
		if read(w, r, &s) {
			state, err := p.Save(r.Context(), s.Settings, s.Confirmed)
			Reply(w, SaveReply{State: state}, err)
		}
	})
	mux.HandleFunc("DELETE /settings", func(w http.ResponseWriter, r *http.Request) { Reply(w, ok, p.Remove(r.Context())) })
	mux.HandleFunc("POST /notify", func(w http.ResponseWriter, r *http.Request) {
		var n NotifyRequest
		if read(w, r, &n) {
			Reply(w, ok, p.Notify(r.Context(), n.Config, n.Event))
		}
	})
	mux.Handle("/public/", http.StripPrefix("/public", p))
	return mux
}

// Run serves the plugin until the Hub stops it or goes away.
func Run(make func(*Hub) Plugin) {
	log.SetFlags(0)
	socket, hub := os.Getenv(EnvPluginSocket), os.Getenv(EnvHubSocket)
	if socket == "" || hub == "" {
		fmt.Fprintln(os.Stderr, "This is an ASDL Hub plugin. Install it from the Plugins page of your Hub.")
		os.Exit(2)
	}
	l, err := net.Listen("unix", socket)
	if err != nil {
		log.Fatal(err)
	}
	// The Hub holds the other end of stdin, so it closes when the Hub stops, even if it was killed.
	go func() {
		io.Copy(io.Discard, os.Stdin)
		os.Exit(0)
	}()
	srv := &http.Server{Handler: Handler(make(&Hub{client: UnixClient(hub)})), ReadHeaderTimeout: 10 * time.Second}
	log.Fatal(srv.Serve(l))
}

// NewHub is a Hub reached on socket, for tests.
func NewHub(socket string) *Hub { return &Hub{client: UnixClient(socket)} }
