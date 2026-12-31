package nodes

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"

	"github.com/asdl/hub/internal/embeddedpg"
	"github.com/asdl/hub/internal/models"
	"github.com/asdl/hub/internal/testutil"
)

// historyRouter uses PostgreSQL when ASDL_TEST_EMBEDDED_PG=1: replacing an ID inside a list is plain SQL.
func historyRouter(t *testing.T) (*gorm.DB, func(method, path, body string) *httptest.ResponseRecorder) {
	gin.SetMode(gin.TestMode)
	all := []any{&models.Node{}, &models.RemovedNode{}, &models.WireGuardPeer{}, &models.NodeSSHKey{}, &models.Heartbeat{},
		&models.Setting{}, &models.EnrollmentToken{}, &models.Container{}}
	for _, h := range historyOf {
		all = append(all, h.model)
	}
	db := testutil.NewDB(t, all...)
	if os.Getenv("ASDL_TEST_EMBEDDED_PG") == "1" {
		srv, err := embeddedpg.Start(embeddedpg.Config{Dir: t.TempDir(), Port: 54396, User: "asdl", Password: "testpw", Database: "asdl_hub"})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { srv.Stop() })
		if db, err = gorm.Open(postgres.Open("host=127.0.0.1 port=54396 user=asdl password=testpw dbname=asdl_hub sslmode=disable"), &gorm.Config{}); err != nil {
			t.Fatal(err)
		}
		if err := db.AutoMigrate(all...); err != nil {
			t.Fatal(err)
		}
	}
	s := NewNodeService(db)
	r := gin.New()
	r.GET("/nodes/removed", s.ListRemoved)
	r.DELETE("/nodes/:id", func(c *gin.Context) { s.Remove(c, nil) })
	r.DELETE("/nodes/removed/:id", s.ForgetRemoved)
	r.POST("/nodes/:id/restore-history", s.RestoreHistory)
	return db, func(method, path, body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
		return w
	}
}

func TestHistoryOfANodeAddedAgain(t *testing.T) {
	db, do := historyRouter(t)
	added := time.Now().Add(-240 * time.Hour).UTC().Truncate(time.Second)
	db.Create(&models.Node{ID: "old-id", Hostname: "ark", VPNIP: "10.0.0.6", CreatedAt: added})
	db.Create(&models.Node{ID: "other", Hostname: "tower", VPNIP: "10.0.0.5", CreatedAt: added})
	for _, id := range []string{"old-id", "other"} {
		db.Create(&models.Job{ID: "done-" + id, NodeID: id, Status: models.JobStatusCompleted})
		db.Create(&models.Job{ID: "waiting-" + id, NodeID: id, Status: models.JobStatusPending})
		db.Create(&models.NodeOutage{NodeID: id, StartedAt: added})
		db.Create(&models.NodeSample{NodeID: id, At: added})
		db.Create(&models.Deployment{ID: "d-" + id, NodeID: id})
		db.Create(&models.Move{ID: "m-" + id, SourceNodeID: id, TargetNodeID: "other"})
	}
	db.Create(&models.HubBackupConfig{ID: 1, Nodes: []string{"other", "old-id"}})
	db.Create(&models.Project{ID: "p", Name: "p", NodeID: "other", IncompatibleNodes: []string{"old-id"}})

	if w := do("DELETE", "/nodes/old-id", ""); w.Code != http.StatusOK {
		t.Fatalf("remove: %d %s", w.Code, w.Body)
	}
	if w := do("GET", "/nodes/removed", ""); !strings.Contains(w.Body.String(), `"jobs":1,"outages":1}`) {
		t.Errorf("before it is back: %s", w.Body)
	}
	if w := do("POST", "/nodes/other/restore-history", `{"removed_id":"old-id"}`); w.Code != http.StatusConflict {
		t.Errorf("a node that was there all along took the history: %d", w.Code)
	}

	db.Create(&models.Node{ID: "new-id", Hostname: "Ark", VPNIP: "10.0.0.6", CreatedAt: time.Now().Add(time.Second)})
	if w := do("GET", "/nodes/removed", ""); !strings.Contains(w.Body.String(), `"node_id":"new-id"`) {
		t.Errorf("not recognised: %s", w.Body)
	}
	if w := do("POST", "/nodes/new-id/restore-history", `{"removed_id":"old-id"}`); w.Code != http.StatusOK {
		t.Fatalf("restore: %d %s", w.Code, w.Body)
	}
	for _, h := range historyOf {
		var left int64
		db.Unscoped().Model(h.model).Where(h.column+" LIKE ?", "%old-id%").Count(&left)
		if left != 0 {
			t.Errorf("%T.%s still has the old ID", h.model, h.column)
		}
	}
	var jobs, others int64
	db.Model(&models.Job{}).Where("node_id = ?", "new-id").Count(&jobs)
	db.Model(&models.Job{}).Where("node_id = ?", "other").Count(&others)
	if jobs != 1 || others != 2 {
		t.Errorf("%d jobs restored, want 1; the other node has %d, want 2", jobs, others)
	}
	var conf models.HubBackupConfig
	db.First(&conf)
	if strings.Join(conf.Nodes, ",") != "other,new-id" {
		t.Errorf("backups go to %v", conf.Nodes)
	}
	var n models.Node
	db.First(&n, "id = ?", "new-id")
	if !n.CreatedAt.Equal(added) {
		t.Errorf("added %s, want %s", n.CreatedAt, added)
	}
	if w := do("GET", "/nodes/removed", ""); w.Body.String() != "[]" {
		t.Errorf("still offered: %s", w.Body)
	}
	if w := do("POST", "/nodes/new-id/restore-history", `{"removed_id":"old-id"}`); w.Code != http.StatusNotFound {
		t.Errorf("restored twice: %d", w.Code)
	}
}

func TestForgetRemovedNode(t *testing.T) {
	db, do := historyRouter(t)
	db.Create(&models.RemovedNode{ID: "gone", Hostname: "gone"})
	db.Create(&models.Node{ID: "here", Hostname: "here", VPNIP: "10.0.0.2"})
	for _, id := range []string{"gone", "here"} {
		db.Create(&models.Job{ID: id, NodeID: id, Status: models.JobStatusCompleted})
		db.Create(&models.NodeOutage{NodeID: id})
		db.Create(&models.NodeSample{NodeID: id})
	}
	if w := do("DELETE", "/nodes/removed/here", ""); w.Code != http.StatusNotFound {
		t.Errorf("deleted the history of a node that is not removed: %d", w.Code)
	}
	if w := do("DELETE", "/nodes/removed/gone", ""); w.Code != http.StatusOK {
		t.Fatalf("forget: %d %s", w.Code, w.Body)
	}
	for _, m := range []any{&models.Job{}, &models.NodeOutage{}, &models.NodeSample{}} {
		var ids []string
		db.Unscoped().Model(m).Pluck("node_id", &ids)
		if len(ids) != 1 || ids[0] != "here" {
			t.Errorf("%T left for %v", m, ids)
		}
	}
}
