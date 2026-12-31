package nodes

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/asdl/hub/internal/api/middleware"
	"github.com/asdl/hub/internal/models"
	"github.com/asdl/hub/internal/testutil"
)

type removal struct {
	Uninstalled *bool    `json:"uninstalled"`
	Note        string   `json:"uninstall_note"`
	Error       string   `json:"error"`
	Apps        []string `json:"apps"`
}

// removalEnv is a Hub with one node, box, and the route as main.go sets it up, on a server with a short write timeout.
func removalEnv(t *testing.T, online bool) (*NodeService, *gorm.DB, func(query, role string) (int, removal)) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	db := testutil.NewDB(t, &models.Node{}, &models.RemovedNode{}, &models.Project{}, &models.WireGuardPeer{}, &models.NodeSSHKey{}, &models.NodeOutage{},
		&models.NodeSample{}, &models.Heartbeat{}, &models.Job{}, &models.Setting{}, &models.EnrollmentToken{}, &models.Container{}, &models.Deployment{})
	sqlDB, _ := db.DB()
	sqlDB.SetMaxOpenConns(1) // SQLite's shared memory refuses to read while another connection writes
	db.Create(&models.Node{ID: "box", Hostname: "box", VPNIP: "10.0.0.3", Online: online, LastHeartbeat: time.Now()})
	db.Create(&models.NodeSSHKey{ID: "k1", NodeID: "box", PublicKey: "ssh-rsa AAA hub\n", PrivateKey: "enc", SSHUser: "pi"})

	s := NewNodeService(db)
	s.uninstallWait, s.uninstallPoll, s.uninstallSettle = 5*time.Second, 10*time.Millisecond, 10*time.Millisecond

	r := gin.New()
	r.DELETE("/nodes/:id", func(c *gin.Context) {
		c.Set("user", &models.User{Role: c.GetHeader("Role")})
	}, middleware.RequireRole(models.RoleAdmin), func(c *gin.Context) {
		s.Remove(c, func(string, string) error { return nil })
	})
	srv := httptest.NewUnstartedServer(r)
	srv.Config.WriteTimeout = 200 * time.Millisecond
	srv.Start()
	t.Cleanup(srv.Close)

	return s, db, func(query, role string) (int, removal) {
		req, _ := http.NewRequest(http.MethodDelete, srv.URL+"/nodes/box"+query, nil)
		req.Header.Set("Role", role)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("no answer: %v", err)
		}
		defer resp.Body.Close()
		var out removal
		json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}
}

// agent waits for the uninstall job, runs during (if set), and reports the job as it ends. It returns the job.
func agent(db *gorm.DB, status, logs string, during func()) <-chan models.Job {
	got := make(chan models.Job, 1)
	go func() {
		for i := 0; i < 400; i++ {
			var job models.Job
			if db.Limit(1).Find(&job, "type = ?", models.JobTypeAgentUninstall).RowsAffected > 0 {
				if during != nil {
					during()
				}
				db.Model(&models.Job{}).Where("id = ?", job.ID).Updates(map[string]any{"status": status, "logs": logs})
				got <- job
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		close(got)
	}()
	return got
}

func count(db *gorm.DB, model any) (n int64) {
	db.Unscoped().Model(model).Count(&n)
	return n
}

func TestRemove_UninstallsTheAgent(t *testing.T) {
	s, db, remove := removalEnv(t, true)
	var during models.Node
	got := agent(db, models.JobStatusCompleted, "", func() {
		// The node goes quiet while it uninstalls: that is not an outage.
		db.Model(&models.Node{}).Where("id = ?", "box").Update("last_heartbeat", time.Now().Add(-time.Hour))
		s.sweepOffline(time.Now(), time.Now().Add(-time.Hour))
		db.First(&during, "id = ?", "box")
		time.Sleep(300 * time.Millisecond) // past the server's write timeout
	})
	code, res := remove("?uninstall=true", models.RoleAdmin)
	if code != http.StatusOK || res.Uninstalled == nil || !*res.Uninstalled || res.Note != "" {
		t.Fatalf("got %d %+v", code, res)
	}
	job := <-got
	want := []string{"ASDL_SSH_PUBLIC_KEY=ssh-rsa AAA hub", "ASDL_SSH_USER=pi"}
	if job.NodeID != "box" || !slices.Equal(job.Environment, want) || job.Command != AgentUninstallCommand {
		t.Errorf("job: %+v", job)
	}
	if !during.Online || !during.Maintenance || count(db, &models.NodeOutage{}) != 0 {
		t.Errorf("while waiting: online %v, maintenance %v, outages %d", during.Online, during.Maintenance, count(db, &models.NodeOutage{}))
	}
	if count(db, &models.Node{}) != 0 || count(db, &models.RemovedNode{}) != 1 {
		t.Error("the node is still there, or not remembered")
	}
}

func TestRemove_OldAgentCannotUninstall(t *testing.T) {
	_, db, remove := removalEnv(t, true)
	agent(db, models.JobStatusFailed, "STDOUT:\n"+uninstallTooOld+"\n", nil)
	code, res := remove("?uninstall=true", models.RoleAdmin)
	if code != http.StatusOK || *res.Uninstalled || !strings.Contains(res.Note, "too old") || !strings.Contains(res.Note, "sudo asdl-agent uninstall") {
		t.Fatalf("got %d %+v", code, res)
	}
	if count(db, &models.Node{}) != 0 {
		t.Error("the node is still there")
	}
}

func TestRemove_AgentDoesNotAnswer(t *testing.T) {
	s, db, remove := removalEnv(t, true)
	s.uninstallWait = 50 * time.Millisecond
	code, res := remove("?uninstall=true", models.RoleAdmin)
	if code != http.StatusOK || *res.Uninstalled || !strings.Contains(res.Note, "didn't answer") {
		t.Fatalf("got %d %+v", code, res)
	}
	if count(db, &models.Node{}) != 0 || count(db, &models.RemovedNode{}) != 1 {
		t.Error("the node is still there, or not remembered")
	}
}

// The job is cancelled on its own account, not only deleted with the node: a refused removal keeps the node.
func TestUninstallAgent_TimeoutCancelsTheJob(t *testing.T) {
	s, db, _ := removalEnv(t, true)
	s.uninstallWait = 0
	if done, _ := s.uninstallAgent(&models.Node{ID: "box"}); done {
		t.Fatal("reported as uninstalled")
	}
	var job models.Job
	db.First(&job)
	if job.Status != models.JobStatusCancelled {
		t.Errorf("job is %s", job.Status)
	}
}

func TestRemove_OfflineNodeIsNotAsked(t *testing.T) {
	s, db, remove := removalEnv(t, false)
	s.uninstallWait = time.Hour
	code, res := remove("?uninstall=true", models.RoleAdmin)
	if code != http.StatusOK || *res.Uninstalled || !strings.Contains(res.Note, "offline") || count(db, &models.Node{}) != 0 {
		t.Fatalf("got %d %+v", code, res)
	}
}

func TestRemove_WithoutUninstall(t *testing.T) {
	for _, query := range []string{"", "?uninstall=false"} {
		s, db, remove := removalEnv(t, true)
		s.uninstallWait = time.Hour
		code, res := remove(query, models.RoleAdmin)
		if code != http.StatusOK || *res.Uninstalled || !strings.Contains(res.Note, "still on the machine") || count(db, &models.Node{}) != 0 {
			t.Fatalf("%q: got %d %+v", query, code, res)
		}
	}
}

func TestRemove_RefusedBeforeTheAgentIsAsked(t *testing.T) {
	for name, tc := range map[string]struct {
		role string
		code int
		prep func(db *gorm.DB)
	}{
		"an app runs there": {models.RoleAdmin, http.StatusConflict, func(db *gorm.DB) {
			db.Create(&models.Project{ID: "p1", Name: "api", NodeID: "box"})
		}},
		"an app is on its way": {models.RoleAdmin, http.StatusConflict, func(db *gorm.DB) {
			db.Create(&models.Project{ID: "p1", Name: "api", NodeID: "n2"})
			db.Create(&models.Job{ID: "d1", NodeID: "box", Type: models.JobTypeDeploy, Status: models.JobStatusRunning})
			db.Create(&models.Deployment{ID: "dep1", ProjectID: "p1", JobID: "d1", NodeID: "box"})
		}},
		"not an admin": {models.RoleOperator, http.StatusForbidden, func(*gorm.DB) {}},
	} {
		t.Run(name, func(t *testing.T) {
			_, db, remove := removalEnv(t, true)
			tc.prep(db)
			code, res := remove("?uninstall=true", tc.role)
			if code != tc.code {
				t.Fatalf("got %d %+v", code, res)
			}
			var asked int64
			db.Model(&models.Job{}).Where("type = ?", models.JobTypeAgentUninstall).Count(&asked)
			var node models.Node
			db.First(&node, "id = ?", "box")
			if asked != 0 || node.ID == "" || node.Maintenance {
				t.Errorf("uninstall jobs %d, node %q, maintenance %v", asked, node.ID, node.Maintenance)
			}
		})
	}
}

// An app that lands on the node while its agent is asked keeps the node, and the node takes apps again.
func TestRemove_AppArrivesWhileWaiting(t *testing.T) {
	_, db, remove := removalEnv(t, true)
	agent(db, models.JobStatusFailed, "", func() { db.Create(&models.Project{ID: "p1", Name: "api", NodeID: "box"}) })
	code, res := remove("?uninstall=true", models.RoleAdmin)
	var node models.Node
	db.First(&node, "id = ?", "box")
	if code != http.StatusConflict || !slices.Equal(res.Apps, []string{"api"}) || node.ID == "" || node.Maintenance {
		t.Fatalf("got %d %+v, node %q, maintenance %v", code, res, node.ID, node.Maintenance)
	}
}

func TestRemove_OnlyOnceAtATime(t *testing.T) {
	s, _, remove := removalEnv(t, true)
	s.removing.Store("box", true)
	if code, res := remove("", models.RoleAdmin); code != http.StatusConflict || !strings.Contains(res.Error, "already being removed") {
		t.Fatalf("got %d %+v", code, res)
	}
}

// Heartbeats keep coming while the agent is asked; one must not take the node out of maintenance.
func TestHeartbeat_LeavesMaintenanceAlone(t *testing.T) {
	s, db, _ := removalEnv(t, true)
	// Maintenance starts between the heartbeat's read of the node and its write.
	db.Callback().Update().Before("gorm:update").Register("test:maintenance", func(tx *gorm.DB) {
		db.Callback().Update().Remove("test:maintenance")
		tx.Session(&gorm.Session{NewDB: true}).Exec("UPDATE nodes SET maintenance = true")
	})
	c, w := testutil.NewContext(http.MethodPost, "/", `{"uptime":7}`)
	c.Set("vpn_ip", "10.0.0.3")
	s.Heartbeat(c)
	var node models.Node
	db.First(&node, "id = ?", "box")
	if w.Code != http.StatusOK || !node.Maintenance || node.Uptime != 7 {
		t.Errorf("%d, maintenance %v, uptime %d", w.Code, node.Maintenance, node.Uptime)
	}
}

func TestAgentUninstallCommand_FailsOnOldAgents(t *testing.T) {
	out, err := exec.Command("sh", "-c", AgentUninstallCommand).Output()
	if err == nil || strings.TrimSpace(string(out)) != uninstallTooOld {
		t.Errorf("printed %q, error %v", out, err)
	}
}
