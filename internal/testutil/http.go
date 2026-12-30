package testutil

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

// NewContext returns a gin context for a JSON request, and the recorder its answer lands in.
func NewContext(method, url, body string) (*gin.Context, *httptest.ResponseRecorder) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	req := httptest.NewRequest(method, url, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	c.Request = req
	return c, w
}

// Captured is a request CaptureServer got.
type Captured struct {
	Path   string
	Header http.Header
	Body   []byte
}

// CaptureServer records every request it gets.
func CaptureServer(t *testing.T) (*httptest.Server, func() []Captured) {
	t.Helper()
	var mu sync.Mutex
	var got []Captured
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		got = append(got, Captured{r.URL.Path, r.Header.Clone(), b})
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	return srv, func() []Captured {
		mu.Lock()
		defer mu.Unlock()
		return append([]Captured(nil), got...)
	}
}

// WaitFor waits up to two seconds for ok to become true.
func WaitFor(t *testing.T, ok func() bool) {
	t.Helper()
	for i := 0; i < 100; i++ {
		if ok() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("timed out")
}
