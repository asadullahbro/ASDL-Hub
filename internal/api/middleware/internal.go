package middleware

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/asdl/hub/internal/models"
)

// The MCP server runs the Hub's own API on behalf of a token it has already checked. It proves itself with a secret made
// when the Hub starts and kept only in memory, so nothing outside the process can use this way in. Only viewer and
// operator are accepted: an MCP token never acts as an admin.
const (
	internalHeader = "X-Hub-Internal"
	internalRole   = "X-Hub-Internal-Role"
	internalUser   = "X-Hub-Internal-User"
)

var internalSecret = func() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}()

// MarkInternal makes r a request from inside the Hub, acting as the role (viewer or operator) and named user.
func MarkInternal(r *http.Request, role, user string) {
	r.Header.Set(internalHeader, internalSecret)
	r.Header.Set(internalRole, role)
	r.Header.Set(internalUser, user)
}

// internalCaller returns the in-process caller a request claims to be, or nil.
func internalCaller(c *gin.Context) *models.User {
	got := c.GetHeader(internalHeader)
	if got == "" || subtle.ConstantTimeCompare([]byte(got), []byte(internalSecret)) != 1 {
		return nil
	}
	role := c.GetHeader(internalRole)
	if role != models.RoleViewer && role != models.RoleOperator {
		return nil
	}
	return &models.User{ID: "mcp", Username: c.GetHeader(internalUser), Role: role}
}
