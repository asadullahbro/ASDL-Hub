package mcp

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

// Dispatch runs one request against the Hub's own API as a user with the given role, and returns the status and body.
// main wires it to the router; tests use a fake.
type Dispatch func(role, user, method, path string, body any) (int, []byte)

type Server struct {
	Tokens   *TokenStore
	Dispatch Dispatch
	Logf     func(format string, args ...any)

	mu     sync.Mutex
	window map[string][]time.Time
	// Poll is how often a started job is looked at while a tool waits for it; tests make it fast.
	Poll time.Duration
}

func New(tokens *TokenStore, dispatch Dispatch) *Server {
	return &Server{Tokens: tokens, Dispatch: dispatch, Logf: log.Printf, window: map[string][]time.Time{}, Poll: 1500 * time.Millisecond}
}

const (
	maxBody       = 256 << 10
	maxWait       = 60 * time.Second // the longest a tool waits for a job
	callsPerMin   = 90
	serverName    = "asdl-hub"
	serverVersion = "1.0.0"
)

var knownProtocols = []string{"2025-06-18", "2025-03-26", "2024-11-05"}

func (s *Server) allow(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	cut := time.Now().Add(-time.Minute)
	w := s.window[name][:0]
	for _, t := range s.window[name] {
		if t.After(cut) {
			w = append(w, t)
		}
	}
	if len(w) >= callsPerMin {
		s.window[name] = w
		return false
	}
	s.window[name] = append(w, time.Now())
	return true
}

type rpcMsg struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

func rpcResult(id json.RawMessage, result any) gin.H {
	return gin.H{"jsonrpc": "2.0", "id": id, "result": result}
}
func rpcError(id json.RawMessage, code int, msg string) gin.H {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	return gin.H{"jsonrpc": "2.0", "id": id, "error": gin.H{"code": code, "message": msg}}
}

// Handle is POST /mcp.
func (s *Server) Handle(c *gin.Context) {
	if c.Request.Method != http.MethodPost {
		c.Header("Allow", "POST")
		c.Status(http.StatusMethodNotAllowed)
		return
	}
	token := ""
	if m := bearerRe.FindStringSubmatch(c.GetHeader("Authorization")); m != nil {
		token = m[1]
	}
	who, err := s.Tokens.Check(token)
	if err != nil {
		c.Header("WWW-Authenticate", "Bearer")
		msg := "Authentication required."
		if errors.Is(err, ErrTokenRevoked) || errors.Is(err, ErrTokenExpired) {
			msg = err.Error() + "."
		}
		c.JSON(http.StatusUnauthorized, gin.H{"error": msg})
		return
	}
	// The Hub's server gives every response 15 seconds; tools that wait for a job need longer than that.
	_ = http.NewResponseController(c.Writer).SetWriteDeadline(time.Now().Add(maxWait + 20*time.Second))
	raw, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, maxBody))
	if err != nil {
		c.JSON(http.StatusRequestEntityTooLarge, rpcError(nil, -32600, "request too large"))
		return
	}
	var msgs []rpcMsg
	batch := len(raw) > 0 && strings.HasPrefix(strings.TrimSpace(string(raw)), "[")
	if batch {
		err = json.Unmarshal(raw, &msgs)
	} else {
		var m rpcMsg
		if err = json.Unmarshal(raw, &m); err == nil {
			msgs = []rpcMsg{m}
		}
	}
	if err != nil || len(msgs) == 0 || len(msgs) > 20 {
		c.JSON(http.StatusBadRequest, rpcError(nil, -32700, "parse error"))
		return
	}
	var out []gin.H
	for _, m := range msgs {
		if r := s.one(who, m); r != nil {
			out = append(out, r)
		}
	}
	switch {
	case len(out) == 0:
		c.Status(http.StatusAccepted)
	case batch:
		c.JSON(http.StatusOK, out)
	default:
		c.JSON(http.StatusOK, out[0])
	}
}

var bearerRe = regexp.MustCompile(`(?i)^Bearer\s+(\S+)$`)

func (s *Server) one(who *Caller, m rpcMsg) gin.H {
	if m.Method == "" {
		return rpcError(m.ID, -32600, "invalid request")
	}
	if len(m.ID) == 0 { // a notification: nothing to answer
		return nil
	}
	switch m.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(m.Params, &p)
		v := knownProtocols[0]
		for _, k := range knownProtocols {
			if k == p.ProtocolVersion {
				v = k
			}
		}
		return rpcResult(m.ID, gin.H{"protocolVersion": v, "capabilities": gin.H{"tools": gin.H{}},
			"serverInfo":   gin.H{"name": serverName, "version": serverVersion},
			"instructions": "ASDL Hub. This token can only use the tools listed to it. Start with hub_status."})
	case "ping":
		return rpcResult(m.ID, gin.H{})
	case "tools/list":
		var list []gin.H
		for _, t := range tools {
			if !who.Has(t.scope) {
				continue
			}
			props := t.props
			if props == nil {
				props = map[string]any{}
			}
			schema := gin.H{"type": "object", "properties": props}
			if len(t.required) > 0 {
				schema["required"] = t.required
			}
			list = append(list, gin.H{"name": t.name, "description": t.desc, "inputSchema": schema,
				"annotations": gin.H{"readOnlyHint": t.readOnly, "destructiveHint": !t.readOnly && t.destructive}})
		}
		return rpcResult(m.ID, gin.H{"tools": list})
	case "tools/call":
		var p struct {
			Name string         `json:"name"`
			Args map[string]any `json:"arguments"`
		}
		if err := json.Unmarshal(m.Params, &p); err != nil {
			return rpcError(m.ID, -32602, "invalid params")
		}
		t := findTool(p.Name)
		if t == nil {
			return rpcError(m.ID, -32602, "unknown tool: "+p.Name)
		}
		res, err := s.Call(who, t.name, p.Args)
		if err != nil {
			return rpcResult(m.ID, toolText(true, err.Error()))
		}
		b, _ := json.MarshalIndent(res, "", " ")
		if s, ok := res.(string); ok {
			b = []byte(s)
		}
		return rpcResult(m.ID, toolText(false, string(b)))
	}
	return rpcError(m.ID, -32601, fmt.Sprintf("method not found: %s", m.Method))
}

// Call runs a tool for who, within its scopes and call limit. The Discord bot uses it too.
func (s *Server) Call(who *Caller, name string, args map[string]any) (any, error) {
	t := findTool(name)
	if t == nil {
		return nil, errors.New("unknown tool: " + name)
	}
	if !who.Has(t.scope) {
		s.Logf("mcp token=%s tool=%s denied (no %s scope)", who.Name, t.name, t.scope)
		return nil, errors.New("This token doesn't have the " + t.scope + " scope, so it can't use " + t.name + ".")
	}
	if !s.allow(who.Name) {
		return nil, errors.New("Too many calls; wait a minute.")
	}
	cl := &call{s: s, who: who, args: args}
	res, err := t.run(cl)
	s.Logf("mcp token=%s tool=%s app=%q ok=%v", who.Name, t.name, cl.app, err == nil)
	return res, err
}

func toolText(isErr bool, text string) gin.H {
	r := gin.H{"content": []gin.H{{"type": "text", "text": text}}}
	if isErr {
		r["isError"] = true
	}
	return r
}
