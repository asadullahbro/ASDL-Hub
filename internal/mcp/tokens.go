// Package mcp is the Hub's MCP server: AI assistants (Claude) use it to look at the Hub and, if their token allows it,
// restart, deploy or move apps. Each token carries scopes (and optionally a list of apps) chosen by the admin who made
// it; a tool a token has no scope for is not even listed, and is refused if called anyway.
package mcp

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/asdl/hub/internal/models"
)

// Scopes, in the order they are shown. Each one opens a group of tools.
type ScopeInfo struct {
	Name  string `json:"name"`
	Gives string `json:"gives"`
	Risk  string `json:"risk"`
}

var Scopes = []ScopeInfo{
	{"read", "status, nodes, apps, jobs and their state; env variable names (never values)", "none"},
	{"logs", "app logs and job output (logs can contain secrets)", "may expose secrets printed in logs"},
	{"restart", "restart an app", "brief downtime"},
	{"deploy", "redeploy an app and roll it back to its previous version", "changes what is running"},
	{"maintenance", "put a node in or out of maintenance (moves its apps away)", "moves apps"},
	{"move", "move an app to another node", "downtime while it moves"},
	{"exec", "RUN ANY SHELL COMMAND on any node", "DANGEROUS: same as root on every node. Can read every secret, delete data, break the Hub"},
}

func validScope(s string) bool {
	for _, x := range Scopes {
		if x.Name == s {
			return true
		}
	}
	return false
}

const tokenPrefix = "hubmcp_"

func hashToken(t string) string { s := sha256.Sum256([]byte(t)); return hex.EncodeToString(s[:]) }

var (
	ErrTokenUnknown = errors.New("unknown token")
	ErrTokenRevoked = errors.New("token revoked")
	ErrTokenExpired = errors.New("token expired")
	nameRe          = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,49}$`)
)

// Caller is what a valid token allows.
type Caller struct {
	ID, Name string
	Scopes   map[string]bool
	Apps     map[string]bool // nil: every app
}

func (c *Caller) Has(scope string) bool { return c.Scopes[scope] }

// AppAllowed: names are compared without case.
func (c *Caller) AppAllowed(name string) bool { return c.Apps == nil || c.Apps[strings.ToLower(name)] }

func split(s string) []string {
	out := []string{}
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

type TokenStore struct {
	db  *gorm.DB
	now func() time.Time
}

func NewTokenStore(db *gorm.DB) *TokenStore { return &TokenStore{db: db, now: time.Now} }

type CreateInput struct {
	Name      string
	Scopes    []string
	Apps      []string
	ExpiresIn time.Duration // 0: never
	AckExec   bool          // the admin confirmed they understand the exec scope
	By        string
}

// Create makes a token and returns it; this is the only time the token itself exists in readable form.
func (s *TokenStore) Create(in CreateInput) (*models.MCPToken, string, error) {
	if !nameRe.MatchString(in.Name) {
		return nil, "", errors.New("name: letters, digits, dot, dash or underscore, up to 50 characters")
	}
	seen := map[string]bool{}
	var scopes []string
	for _, sc := range in.Scopes {
		sc = strings.ToLower(strings.TrimSpace(sc))
		if !validScope(sc) {
			return nil, "", fmt.Errorf("unknown scope %q (see: asdl-hub mcp scopes)", sc)
		}
		if !seen[sc] {
			seen[sc] = true
			scopes = append(scopes, sc)
		}
	}
	if len(scopes) == 0 {
		return nil, "", errors.New("give at least one scope (see: asdl-hub mcp scopes)")
	}
	if (seen["maintenance"] || seen["exec"]) && len(in.Apps) > 0 {
		return nil, "", errors.New("maintenance and exec work on whole nodes, so they can't be combined with an app list")
	}
	if seen["exec"] && !in.AckExec {
		return nil, "", errors.New("the exec scope runs any command on your servers (same as root); you must acknowledge that explicitly")
	}
	if in.ExpiresIn < 0 {
		return nil, "", errors.New("expiry must be positive")
	}
	// A revoked token's name is free again: its row only lingers so a client still using it hears "revoked".
	s.purge()
	s.db.Where("name = ? AND revoked_at IS NOT NULL", in.Name).Delete(&models.MCPToken{})
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return nil, "", err
	}
	token := tokenPrefix + hex.EncodeToString(raw)
	row := &models.MCPToken{ID: uuid.NewString(), Name: in.Name, TokenHash: hashToken(token), Scopes: strings.Join(scopes, ","),
		Apps: strings.Join(in.Apps, ","), CreatedBy: in.By}
	if in.ExpiresIn > 0 {
		t := s.now().Add(in.ExpiresIn)
		row.ExpiresAt = &t
	}
	if err := s.db.Create(row).Error; err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "duplicate") || strings.Contains(strings.ToLower(err.Error()), "unique") {
			return nil, "", fmt.Errorf("a token named %q already exists", in.Name)
		}
		return nil, "", err
	}
	return row, token, nil
}

// Check finds the token and says what it allows. It also records the use.
func (s *TokenStore) Check(token string) (*Caller, error) {
	if !strings.HasPrefix(token, tokenPrefix) {
		return nil, ErrTokenUnknown
	}
	var row models.MCPToken
	if err := s.db.First(&row, "token_hash = ?", hashToken(token)).Error; err != nil {
		return nil, ErrTokenUnknown
	}
	if row.RevokedAt != nil {
		return nil, ErrTokenRevoked
	}
	if row.ExpiresAt != nil && !s.now().Before(*row.ExpiresAt) {
		return nil, ErrTokenExpired
	}
	s.db.Model(&models.MCPToken{}).Where("id = ?", row.ID).Updates(map[string]interface{}{"last_used_at": s.now(), "calls": gorm.Expr("calls + 1")})
	c := &Caller{ID: row.ID, Name: row.Name, Scopes: map[string]bool{}}
	for _, sc := range split(row.Scopes) {
		c.Scopes[sc] = true
	}
	if apps := split(row.Apps); len(apps) > 0 {
		c.Apps = map[string]bool{}
		for _, a := range apps {
			c.Apps[strings.ToLower(a)] = true
		}
	}
	return c, nil
}

// RevokedKept is how long a revoked token's row stays, so a client still using it is told it was revoked.
const RevokedKept = 7 * 24 * time.Hour

func (s *TokenStore) purge() {
	s.db.Where("revoked_at IS NOT NULL AND revoked_at < ?", s.now().Add(-RevokedKept)).Delete(&models.MCPToken{})
}

// List is every token that isn't revoked (expired ones included, so they can be removed).
func (s *TokenStore) List() ([]models.MCPToken, error) {
	s.purge()
	var rows []models.MCPToken
	err := s.db.Where("revoked_at IS NULL").Order("created_at").Find(&rows).Error
	return rows, err
}

// Revoke ends a live token at once (it disappears from the list and its name is free again); an expired token is removed.
// False when there is no such token.
func (s *TokenStore) Revoke(nameOrID string) (bool, error) {
	var row models.MCPToken
	if err := s.db.First(&row, "(name = ? OR id = ?) AND revoked_at IS NULL", nameOrID, nameOrID).Error; err != nil {
		return false, nil
	}
	if row.ExpiresAt != nil && !s.now().Before(*row.ExpiresAt) {
		return true, s.db.Delete(&models.MCPToken{}, "id = ?", row.ID).Error
	}
	res := s.db.Model(&models.MCPToken{}).Where("id = ?", row.ID).Update("revoked_at", s.now())
	return res.RowsAffected > 0, res.Error
}

// ---- admin API (signed-in admins only; routes are registered by main) ----

type createBody struct {
	Name        string   `json:"name"`
	Scopes      []string `json:"scopes"`
	Apps        []string `json:"apps"`
	ExpiresDays int      `json:"expires_days"`
	AckExec     bool     `json:"acknowledge_exec"`
}

func (s *TokenStore) HandleCreate(c *gin.Context) {
	var b createBody
	if err := c.ShouldBindJSON(&b); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request"})
		return
	}
	by := ""
	if u, ok := c.Get("user"); ok {
		if user, ok := u.(*models.User); ok {
			by = user.Username
		}
	}
	row, token, err := s.Create(CreateInput{Name: b.Name, Scopes: b.Scopes, Apps: b.Apps, ExpiresIn: time.Duration(b.ExpiresDays) * 24 * time.Hour, By: by, AckExec: b.AckExec})
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusCreated, gin.H{"token": token, "id": row.ID, "name": row.Name, "scopes": split(row.Scopes), "apps": split(row.Apps), "expires_at": row.ExpiresAt})
}

func (s *TokenStore) HandleList(c *gin.Context) {
	rows, err := s.List()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not list tokens"})
		return
	}
	out := make([]gin.H, 0, len(rows))
	for _, r := range rows {
		out = append(out, gin.H{"id": r.ID, "name": r.Name, "scopes": split(r.Scopes), "apps": split(r.Apps), "expires_at": r.ExpiresAt,
			"created_by": r.CreatedBy, "created_at": r.CreatedAt, "last_used_at": r.LastUsedAt, "calls": r.Calls, "revoked_at": r.RevokedAt})
	}
	c.JSON(http.StatusOK, gin.H{"tokens": out, "scopes": Scopes})
}

func (s *TokenStore) HandleRevoke(c *gin.Context) {
	ok, err := s.Revoke(c.Param("id"))
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not revoke"})
		return
	}
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "no such token"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"revoked": true})
}
