package cli

import (
	"flag"
	"fmt"
	"strconv"
	"strings"
	"time"
)

const mcpUsage = `asdl-hub mcp: tokens that let an AI assistant (Claude) use the Hub's MCP endpoint

  mcp scopes                          What each scope allows
  mcp token create <name> --scopes read,logs[,restart,deploy,maintenance,move]
                  [--apps app1,app2] [--expires 30d|never] [--i-understand-exec]
                                      Make a token (shown once). --apps limits it to those apps.
  mcp token list                      Tokens, what they allow, when last used
  mcp token revoke <name>             End a token at once (its name is free to use again)

Needs an admin login.`

type mcpScope struct {
	Name  string `json:"name"`
	Gives string `json:"gives"`
	Risk  string `json:"risk"`
}

type mcpToken struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	Scopes     []string   `json:"scopes"`
	Apps       []string   `json:"apps"`
	ExpiresAt  *time.Time `json:"expires_at"`
	CreatedBy  string     `json:"created_by"`
	CreatedAt  time.Time  `json:"created_at"`
	LastUsedAt *time.Time `json:"last_used_at"`
	Calls      int64      `json:"calls"`
	RevokedAt  *time.Time `json:"revoked_at"`
}

func (e *env) mcpCmd(c *client, args []string) error {
	if len(args) == 0 {
		return usageError{"expected scopes or token create|list|revoke\n" + mcpUsage}
	}
	switch {
	case args[0] == "scopes":
		var res struct {
			Scopes []mcpScope `json:"scopes"`
		}
		if err := c.do("GET", "/mcp/tokens", nil, &res); err != nil {
			return err
		}
		w := e.table()
		fmt.Fprintln(w, "SCOPE\tALLOWS\tRISK")
		for _, s := range res.Scopes {
			fmt.Fprintf(w, "%s\t%s\t%s\n", s.Name, s.Gives, s.Risk)
		}
		return w.Flush()
	case args[0] == "token" && len(args) >= 2:
		switch args[1] {
		case "list":
			return e.mcpList(c)
		case "create":
			return e.mcpCreate(c, args[2:])
		case "revoke", "delete":
			if err := needArgs(args, 3, "asdl-hub mcp token revoke <name>"); err != nil {
				return err
			}
			if err := c.do("DELETE", "/mcp/tokens/"+args[2], nil, nil); err != nil {
				return err
			}
			fmt.Fprintf(e.out, "Token %s is gone; you can use that name again.\n", args[2])
			return nil
		}
	}
	return usageError{mcpUsage}
}

func (e *env) mcpList(c *client) error {
	var res struct {
		Tokens []mcpToken `json:"tokens"`
	}
	if err := c.do("GET", "/mcp/tokens", nil, &res); err != nil {
		return err
	}
	if e.json {
		return e.printJSON(res.Tokens)
	}
	if len(res.Tokens) == 0 {
		fmt.Fprintln(e.out, "No tokens yet. Make one with: asdl-hub mcp token create <name> --scopes read")
		return nil
	}
	w := e.table()
	fmt.Fprintln(w, "NAME\tSCOPES\tAPPS\tEXPIRES\tLAST USED\tCALLS\tSTATE")
	for _, t := range res.Tokens {
		apps, exp, last, state := "all", "never", "never", "active"
		if len(t.Apps) > 0 {
			apps = strings.Join(t.Apps, ",")
		}
		if t.ExpiresAt != nil {
			exp = t.ExpiresAt.Local().Format("2006-01-02")
			if time.Now().After(*t.ExpiresAt) {
				state = "expired"
			}
		}
		if t.LastUsedAt != nil {
			last = ago(*t.LastUsedAt)
		}
		if t.RevokedAt != nil {
			state = "revoked"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%d\t%s\n", t.Name, strings.Join(t.Scopes, ","), apps, exp, last, t.Calls, state)
	}
	return w.Flush()
}

func (e *env) mcpCreate(c *client, args []string) error {
	fs := flag.NewFlagSet("mcp token create", flag.ContinueOnError)
	scopes := fs.String("scopes", "", "comma separated scopes")
	apps := fs.String("apps", "", "limit to these apps")
	expires := fs.String("expires", "never", "30d, 12w or never")
	ack := fs.Bool("i-understand-exec", false, "confirm the exec scope")
	pos, err := parseWithPositional(fs, args, 1, "a name: asdl-hub mcp token create <name> --scopes read")
	if err != nil {
		return err
	}
	if *scopes == "" {
		return usageError{"--scopes is required (see: asdl-hub mcp scopes)"}
	}
	if strings.Contains(","+*scopes+",", ",exec,") && !*ack {
		return usageError{"the exec scope lets Claude RUN ANY COMMAND AS ROOT on every node: it can read all secrets, delete data and break the Hub.\nIf you really want that, repeat the command with --i-understand-exec (use --expires 7d, and revoke it when done)"}
	}
	days, err := parseDays(*expires)
	if err != nil {
		return usageError{err.Error()}
	}
	body := map[string]interface{}{"name": pos[0], "scopes": splitList(*scopes), "apps": splitList(*apps), "expires_days": days, "acknowledge_exec": *ack}
	var res struct {
		Token  string   `json:"token"`
		Scopes []string `json:"scopes"`
	}
	if err := c.do("POST", "/mcp/tokens", body, &res); err != nil {
		return err
	}
	if e.json {
		return e.printJSON(res)
	}
	fmt.Fprintf(e.out, "Token %q made. It is shown only now; copy it somewhere safe.\n\n  %s\n\n", pos[0], res.Token)
	fmt.Fprintf(e.out, "Scopes: %s\n", strings.Join(res.Scopes, ", "))
	if *apps != "" {
		fmt.Fprintf(e.out, "Apps:   %s\n", *apps)
	}
	fmt.Fprintf(e.out, "\nEndpoint: %s/mcp\nHeader:   Authorization: Bearer <token>\n", strings.TrimRight(c.url, "/"))
	fmt.Fprintf(e.out, "\nClaude Code:\n  claude mcp add --transport http --scope user hub %s/mcp --header \"Authorization: Bearer <token>\"\n", strings.TrimRight(c.url, "/"))
	fmt.Fprintln(e.out, "claude.ai / phone: Add custom connector, URL above, Authentication: No sign-in, then add the header.")
	return nil
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// parseDays reads 30d, 12w or never (0 days).
func parseDays(s string) (int, error) {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" || s == "never" || s == "0" {
		return 0, nil
	}
	mult := 1
	switch {
	case strings.HasSuffix(s, "d"):
		s = strings.TrimSuffix(s, "d")
	case strings.HasSuffix(s, "w"):
		s, mult = strings.TrimSuffix(s, "w"), 7
	default:
		return 0, fmt.Errorf("--expires: use 30d, 12w or never")
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 || n > 3650 {
		return 0, fmt.Errorf("--expires: use 30d, 12w or never")
	}
	return n * mult, nil
}
