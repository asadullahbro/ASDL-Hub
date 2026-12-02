package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/asdl/hub/internal/models"
	"github.com/asdl/hub/internal/services"
)

func internalRouter() *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(Auth(&services.AuthService{}))
	r.GET("/read", func(c *gin.Context) { c.String(200, "ok") })
	r.GET("/admin", RequireRole(models.RoleAdmin), func(c *gin.Context) { c.String(200, "ok") })
	return r
}

func TestInternalCaller(t *testing.T) {
	r := internalRouter()
	do := func(path string, mutate func(*http.Request)) int {
		req := httptest.NewRequest("GET", path, nil)
		mutate(req)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w.Code
	}
	if c := do("/read", func(r *http.Request) { MarkInternal(r, models.RoleViewer, "mcp:a") }); c != 200 {
		t.Errorf("viewer: %d", c)
	}
	if c := do("/admin", func(r *http.Request) { MarkInternal(r, models.RoleOperator, "mcp:a") }); c != 403 {
		t.Errorf("operator on admin route: %d", c)
	}
	if c := do("/admin", func(r *http.Request) { MarkInternal(r, models.RoleAdmin, "mcp:a") }); c != 401 {
		t.Errorf("admin role must not be accepted: %d", c)
	}
	if c := do("/read", func(r *http.Request) {
		r.Header.Set(internalHeader, "guess")
		r.Header.Set(internalRole, models.RoleOperator)
	}); c != 401 {
		t.Errorf("wrong secret: %d", c)
	}
	if c := do("/read", func(r *http.Request) {}); c != 401 {
		t.Errorf("no credentials: %d", c)
	}
}
