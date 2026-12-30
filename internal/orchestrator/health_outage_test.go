package orchestrator

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/asdl/hub/internal/status"

	"gorm.io/gorm"

	"github.com/asdl/hub/internal/models"
)

// healthyApp serves /health and returns a project on it, for the health checker to find answering.
func healthyApp(t *testing.T) (*HealthService, *gorm.DB) {
	t.Helper()
	hs, _, db := newFailoverEnv(t)
	if err := db.AutoMigrate(&models.AppOutage{}); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }))
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	db.Model(&models.Node{}).Where("id = ?", "good").Update("vpn_ip", "127.0.0.1")
	db.Model(&models.Project{}).Where("id = ?", "p1").Updates(map[string]interface{}{"node_id": "good", "status": "running", "health_status": "unhealthy"})
	db.Exec("UPDATE projects SET ports = ? WHERE id = ?", `["`+u.Port()+`:8000"]`, "p1")
	return hs, db
}

func openOutagesOf(db *gorm.DB) (open, closed int64) {
	db.Model(&models.AppOutage{}).Where("ended_at IS NULL").Count(&open)
	db.Model(&models.AppOutage{}).Where("ended_at IS NOT NULL").Count(&closed)
	return
}

func TestHealth_RecordsAnAppOutageFromDownToBackUp(t *testing.T) {
	hs, db := healthyApp(t)
	p := loadProject(db)
	hs.announceDown(&p, "and it is being moved.")
	if open, _ := openOutagesOf(db); open != 1 {
		t.Fatalf("announcing an app down should open an outage, got %d open", open)
	}
	hs.announceDown(&p, "again") // announced once per outage
	if open, closed := openOutagesOf(db); open != 1 || closed != 0 {
		t.Fatalf("still one open outage, got open=%d closed=%d", open, closed)
	}

	hs.checkAllProjects() // the app answers again
	if open, closed := openOutagesOf(db); open != 0 || closed != 1 {
		t.Fatalf("recovery should close it, got open=%d closed=%d", open, closed)
	}
}

func TestHealth_ClosesAnOutageThatWasOpenBeforeTheHubRestarted(t *testing.T) {
	hs, db := healthyApp(t)
	status.OpenAppOutage(db, "p1", time.Now().Add(-time.Hour)) // recorded by the Hub's previous run
	if len(hs.down) != 0 {
		t.Fatal("a fresh health service knows of no outage yet")
	}

	hs.checkAllProjects()
	if open, closed := openOutagesOf(db); open != 0 || closed != 1 {
		t.Fatalf("the outage from before the restart should be closed, got open=%d closed=%d", open, closed)
	}
}
