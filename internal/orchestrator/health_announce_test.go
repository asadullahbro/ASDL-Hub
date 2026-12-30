package orchestrator

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/asdl/hub/internal/notify"

	"github.com/asdl/hub/internal/models"
	"github.com/asdl/hub/internal/testutil"
)

func TestHealth_AnnouncesDownThenBackUp(t *testing.T) {
	srv, got := testutil.CaptureServer(t)
	hs, _, db := newFailoverEnv(t)
	// Alerts are delivered in the background. With one connection their queries wait for the test's instead of failing
	// with "table is locked", which SQLite's shared in-memory mode does to a second connection.
	if conn, err := db.DB(); err == nil {
		conn.SetMaxOpenConns(1)
	}
	db.AutoMigrate(&models.NotificationChannel{})
	notify.NewNotificationService(db, "")
	t.Cleanup(notify.DisableNotifications)
	db.Create(&models.NotificationChannel{ID: "c1", Name: "hook", Type: "webhook", Enabled: true,
		Config: models.SecretEnvVars{{Key: "url", Value: srv.URL}}, Events: []string{notify.EventAppDown, notify.EventAppRecovered}})

	p := loadProject(db)
	hs.handleUnhealthyProject(&p)
	hs.handleUnhealthyProject(&p) // still down: announced once
	testutil.WaitFor(t, func() bool { return len(got()) == 1 })
	var ev notify.Event
	json.Unmarshal(got()[0].Body, &ev)
	if ev.Type != notify.EventAppDown || ev.Project != "api" || !strings.Contains(ev.Message, "moved to good") {
		t.Fatalf("down event: %+v", ev)
	}

	// It answers again (on the node it moved to).
	health := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer health.Close()
	host, port, _ := net.SplitHostPort(strings.TrimPrefix(health.URL, "http://"))
	db.Model(&models.Node{}).Where("id = ?", "good").Update("vpn_ip", host)
	db.Model(&models.Project{}).Where("id = ?", "p1").Updates(map[string]interface{}{"node_id": "good", "status": "running"})
	db.Model(&models.Project{}).Where("id = ?", "p1").Select("ports").Updates(&models.Project{Ports: []string{port + ":8000"}})
	hs.checkAllProjects()
	testutil.WaitFor(t, func() bool { return len(got()) == 2 })
	json.Unmarshal(got()[1].Body, &ev)
	if ev.Type != notify.EventAppRecovered || ev.Node != "good" {
		t.Fatalf("recovered event: %+v", ev)
	}
}

func TestLastLines_SkipsAgentSummary(t *testing.T) {
	logs := "pulling\nLogin Succeeded\n====================================\nCompleted at: 2026-09-27T10:31:27+01:00\nExit Code: 1\nDuration: 1167ms\nSTDOUT:\nLogin Succeeded\nSTDERR:\nError response from daemon: manifest unknown\n"
	if got := lastLines(logs, 2); got != "Login Succeeded\nError response from daemon: manifest unknown" {
		t.Errorf("got %q", got)
	}
}
