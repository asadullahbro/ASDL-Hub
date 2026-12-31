package hubbackup

import (
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/asdl/hub/internal/models"
	"github.com/asdl/hub/internal/testutil"
)

func newService(t *testing.T) *Service {
	t.Helper()
	db := testutil.NewDB(t, &models.HubBackup{}, &models.HubBackupConfig{}, &models.Node{}, &models.Job{}, &models.Setting{}, &models.NotificationChannel{})
	s := New(db, Config{Dir: t.TempDir(), NodeURL: "http://10.0.0.1:8080", Secret: "s"})
	s.Switch(true)
	for _, n := range []string{"ark", "abdullah"} {
		db.Create(&models.Node{ID: n, Hostname: n, VPNIP: n, Online: true, LastHeartbeat: time.Now()})
	}
	db.Save(&models.HubBackupConfig{ID: 1, Recipient: "r", Proof: "p", Nodes: []string{"ark", "abdullah"}})
	return s
}

func (s *Service) fake(t *testing.T, name string, at time.Time) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(s.Dir, name), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	s.db.Create(&models.HubBackup{Name: name, CreatedAt: at, SHA256: "abc"})
}

func jobs(s *Service, status string) []models.Job {
	var list []models.Job
	s.db.Where("status = ?", status).Order("created_at").Find(&list)
	return list
}

func TestKeep(t *testing.T) {
	var list []models.HubBackup
	start := time.Date(2026, 12, 31, 2, 0, 0, 0, time.UTC)
	for d := range 60 {
		at := start.AddDate(0, 0, -d)
		list = append(list, models.HubBackup{Name: at.Format(time.DateOnly), CreatedAt: at})
	}
	list = append(list, models.HubBackup{Name: "by hand", CreatedAt: start.Add(5 * time.Hour)})
	got := keep(list)
	if len(got) != keepDaily+keepWeekly {
		t.Fatalf("kept %d: %v", len(got), got)
	}
	if !got["by hand"] || got["2026-12-31"] || !got["2026-12-25"] || !got["2026-12-24"] || got["2026-12-23"] || !got["2026-12-20"] {
		t.Fatalf("kept %v", got)
	}
}

func TestDeliver(t *testing.T) {
	s := newService(t)
	now := time.Now()
	s.now = func() time.Time { return now }
	s.fake(t, "hub-1.age", now)
	s.deliver()
	s.deliver() // must not send twice
	sent := jobs(s, models.JobStatusPending)
	if len(sent) != 2 {
		t.Fatalf("%d jobs", len(sent))
	}
	if strings.Contains(sent[0].Command, s.token("hub-1.age")) || !slices.Contains([]string(sent[0].Environment), "ASDL_BACKUP_TOKEN="+s.token("hub-1.age")) {
		t.Error("the token belongs in the job's encrypted environment")
	}
	s.db.Model(&sent[0]).Update("status", models.JobStatusCompleted)
	s.db.Model(&sent[1]).Update("status", models.JobStatusFailed)
	s.deliver()
	if b := s.backups()[0]; b.Copies[0].Status != models.BackupCopyStored || b.Copies[1].Status != models.BackupCopyFailed {
		t.Fatalf("copies %+v", b.Copies)
	}
	if len(jobs(s, models.JobStatusPending)) != 0 {
		t.Fatal("tried again right away")
	}
	now = now.Add(retryAfter)
	s.deliver()
	if again := jobs(s, models.JobStatusPending); len(again) != 1 || again[0].NodeID != sent[1].NodeID {
		t.Fatalf("after an hour: %+v", again)
	}
	// A newer backup replaces one that still waits for its node.
	now = now.Add(24 * time.Hour)
	s.fake(t, "hub-2.age", now)
	s.deliver()
	if p := jobs(s, models.JobStatusPending); len(p) != 2 || !slices.Contains([]string(p[0].Environment), "ASDL_BACKUP_NAME=hub-2.age") {
		t.Fatalf("pending: %d", len(p))
	}
	// Six hours on it is still nowhere.
	now = now.Add(missingFor)
	s.deliver()
	if !s.backups()[0].Alerted {
		t.Error("no alert though no node has it")
	}
}

func TestNoJobsForNodesThatAreOffline(t *testing.T) {
	s := newService(t)
	s.db.Model(&models.Node{}).Where("id = ?", "ark").Update("online", false)
	s.fake(t, "hub-1.age", time.Now())
	s.deliver()
	if p := jobs(s, models.JobStatusPending); len(p) != 1 || p[0].NodeID != "abdullah" {
		t.Fatalf("jobs %+v", p)
	}
}

func TestLastRunTime(t *testing.T) {
	for now, want := range map[string]string{"2026-12-31T01:59:00Z": "2026-12-30T02:00:00Z", "2026-12-31T02:00:00Z": "2026-12-31T02:00:00Z", "2026-12-31T05:00:00+05:00": "2026-12-30T02:00:00Z"} {
		at, _ := time.Parse(time.RFC3339, now)
		if got := lastRunTime(at).Format(time.RFC3339); got != want {
			t.Errorf("%s: %s, want %s", now, got, want)
		}
	}
}

func TestKeyCountsOnlyOnceConfirmed(t *testing.T) {
	s := newService(t)
	s.db.Create(&models.NotificationChannel{ID: "c", Name: "c", Type: "webhook", Events: []string{"app.down"}})
	s.db.Model(&models.HubBackupConfig{}).Where("id = 1").Updates(map[string]any{"recipient": ""})
	c, w := testutil.NewContext("POST", "/", "")
	s.NewKey(c)
	recovery, _, _ := strings.Cut(strings.SplitN(w.Body.String(), `"recovery_key":"`, 2)[1], `"`)
	if s.config().Recipient != "" {
		t.Fatal("used before it was confirmed")
	}
	c, w = testutil.NewContext("POST", "/", `{"tail":"WRONG1"}`)
	s.ConfirmKey(c)
	if w.Code != http.StatusUnprocessableEntity || s.config().Recipient != "" {
		t.Fatalf("a wrong ending: %d", w.Code)
	}
	c, w = testutil.NewContext("POST", "/", `{"tail":" `+strings.ToLower(recovery[len(recovery)-tailLength:])+`"}`)
	s.ConfirmKey(c)
	id, _ := parseKey(recovery)
	if want, _ := keyOf(id); w.Code != http.StatusOK || s.config().Recipient != want.Recipient || string(s.config().Proof) != want.Proof {
		t.Fatalf("the right ending: %d %s", w.Code, w.Body)
	}
	if strings.Contains(w.Body.String(), recovery) {
		t.Error("the key was shown again")
	}
	var ch models.NotificationChannel
	s.db.First(&ch)
	if !slices.Contains(ch.Events, "backup.failed") {
		t.Error("existing channels aren't told about failed backups")
	}
	s.making.Lock() // let the first backup, which fails here for want of a PostgreSQL, finish
	s.making.Unlock()
}

func TestNodesNeedTheToken(t *testing.T) {
	s := newService(t)
	s.fake(t, "hub-1.age", time.Now())
	get := func(name, token string) int {
		c, w := testutil.NewContext("GET", "/", "")
		c.Params = gin.Params{{Key: "name", Value: name}}
		c.Request.Header.Set("Authorization", "Bearer "+token)
		s.ForNode(c)
		return w.Code
	}
	if got := get("hub-1.age", s.token("hub-1.age")); got != 200 {
		t.Errorf("the right token: %d", got)
	}
	if got := get("hub-1.age", s.token("hub-2.age")); got != 401 {
		t.Errorf("another backup's token: %d", got)
	}
	os.WriteFile(filepath.Join(s.Dir, "secret"), []byte("x"), 0o600)
	for _, name := range []string{"secret", "../secret", "hub-/../secret.age"} {
		if got := get(name, s.token(name)); got != 404 {
			t.Errorf("%s: %d", name, got)
		}
	}
}
