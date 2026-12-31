package hubbackup

import (
	"context"
	"crypto/hmac"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/asdl/hub/internal/models"
	"github.com/asdl/hub/internal/notify"
	"github.com/asdl/hub/internal/pluginsdk"
)

// tailLength is how much of a new recovery key has to be typed back, to show that it was saved.
const tailLength = 6

// Info is what the plugin's card says.
func (s *Service) Info() pluginsdk.Info {
	c := s.config()
	if c.Recipient == "" || len(c.Nodes) == 0 {
		return pluginsdk.Info{Status: "Open it to choose nodes and get your recovery key."}
	}
	if c.LastError != "" {
		return pluginsdk.Info{Ready: true, Status: "The last backup failed: " + c.LastError}
	}
	list := s.backups()
	if len(list) == 0 {
		return pluginsdk.Info{Ready: true, Status: "The first backup is being made."}
	}
	stored := 0
	for _, cp := range list[0].Copies {
		if cp.Status == models.BackupCopyStored {
			stored++
		}
	}
	return pluginsdk.Info{Ready: true, Status: fmt.Sprintf("Last backup %s, on %d of %d nodes.", list[0].CreatedAt.UTC().Format("2 Jan 15:04 UTC"), stored, len(c.Nodes))}
}

type nodeView struct {
	ID       string `json:"id"`
	Hostname string `json:"hostname"`
	Online   bool   `json:"online"`
	Chosen   bool   `json:"chosen"`
	// Waiting: not heard from since this Hub was restored.
	Waiting bool `json:"waiting"`
}

func (s *Service) state() gin.H {
	c := s.config()
	var nodes []models.Node
	s.db.Order("hostname").Find(&nodes)
	var restored *time.Time
	var set models.Setting
	if s.db.Limit(1).Find(&set, "key = ?", RestoredAtKey).RowsAffected > 0 {
		if t, err := time.Parse(time.RFC3339, set.Value); err == nil {
			restored = &t
		}
	}
	views := make([]nodeView, len(nodes))
	for i, n := range nodes {
		views[i] = nodeView{ID: n.ID, Hostname: n.Hostname, Online: n.Online, Chosen: slices.Contains(c.Nodes, n.ID),
			Waiting: restored != nil && n.LastHeartbeat.Before(*restored)}
	}
	res := gin.H{"on": s.on.Load(), "nodes": views, "backups": s.backups(), "error": c.LastError, "folder": NodeDir,
		"keep_daily": keepDaily, "keep_weekly": keepWeekly, "run_hour": runHour, "restored_at": restored}
	if c.Recipient != "" {
		res["key_id"], res["key_at"] = Key{Recipient: c.Recipient}.ID(), c.KeyAt
	}
	s.mu.Lock()
	res["running"] = s.running
	s.mu.Unlock()
	if files, _ := filepath.Glob(filepath.Join(s.Dir, filePattern)); len(files) > 0 {
		res["local"] = filepath.Base(files[len(files)-1])
	}
	return res
}

// Get handles GET /hub-backups.
func (s *Service) Get(c *gin.Context) { c.JSON(http.StatusOK, s.state()) }

func (s *Service) needOn(c *gin.Context) bool {
	if !s.on.Load() {
		c.JSON(http.StatusConflict, gin.H{"error": "Hub backup is turned off on the Plugins page"})
		return false
	}
	return true
}

func fail(c *gin.Context, status int, text string) { c.JSON(status, gin.H{"error": text}) }

// SetNodes handles PUT /hub-backups/nodes {"nodes": [id]}.
func (s *Service) SetNodes(c *gin.Context) {
	var req struct {
		Nodes []string `json:"nodes"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || len(req.Nodes) == 0 {
		fail(c, http.StatusBadRequest, "choose at least one node")
		return
	}
	slices.Sort(req.Nodes)
	req.Nodes = slices.Compact(req.Nodes)
	var n int64
	s.db.Model(&models.Node{}).Where("id IN ?", req.Nodes).Count(&n)
	if int(n) != len(req.Nodes) {
		fail(c, http.StatusBadRequest, "no such node")
		return
	}
	cfg := s.config()
	cfg.Nodes = req.Nodes
	if err := s.db.Save(cfg).Error; err != nil {
		fail(c, http.StatusInternalServerError, err.Error())
		return
	}
	go s.tick()
	c.JSON(http.StatusOK, s.state())
}

// NewKey handles POST /hub-backups/key. The key in the answer is never shown again, and only counts once Confirm is
// called with its last characters: a key nobody saved would make backups nobody can open.
func (s *Service) NewKey(c *gin.Context) {
	if !s.needOn(c) {
		return
	}
	recovery, key, err := NewKey()
	if err != nil {
		fail(c, http.StatusInternalServerError, err.Error())
		return
	}
	s.mu.Lock()
	s.pending = &pendingKey{key: key, tail: recovery[len(recovery)-tailLength:]}
	s.mu.Unlock()
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, gin.H{"recovery_key": recovery, "key_id": key.ID()})
}

// ConfirmKey handles POST /hub-backups/key/confirm {"tail": "..."}.
func (s *Service) ConfirmKey(c *gin.Context) {
	var req struct {
		Tail string `json:"tail"`
	}
	if !s.needOn(c) {
		return
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		fail(c, http.StatusBadRequest, err.Error())
		return
	}
	s.mu.Lock()
	p := s.pending
	s.mu.Unlock()
	if p == nil {
		fail(c, http.StatusConflict, "the Hub restarted since it showed that key; make a new one")
		return
	}
	if strings.ToUpper(strings.TrimSpace(req.Tail)) != p.tail {
		fail(c, http.StatusUnprocessableEntity, "those are not the last characters of the key")
		return
	}
	cfg := s.config()
	first := cfg.Recipient == ""
	cfg.Recipient, cfg.Proof, cfg.KeyAt = p.key.Recipient, models.EncryptedString(p.key.Proof), s.now()
	if err := s.db.Save(cfg).Error; err != nil {
		fail(c, http.StatusInternalServerError, err.Error())
		return
	}
	s.mu.Lock()
	s.pending = nil
	s.mu.Unlock()
	if first {
		s.subscribe()
	}
	log.Printf("🗄️ Hub backups now use recovery key %s", p.key.ID())
	s.runNow()
	c.JSON(http.StatusOK, s.state())
}

// subscribe adds failed backups to the notification channels made before there were any.
func (s *Service) subscribe() {
	var channels []models.NotificationChannel
	s.db.Find(&channels)
	for i := range channels {
		if ch := &channels[i]; !slices.Contains(ch.Events, notify.EventBackupFailed) {
			ch.Events = append(ch.Events, notify.EventBackupFailed)
			s.db.Model(ch).Select("events").Updates(ch)
		}
	}
}

func (s *Service) runNow() {
	s.mu.Lock()
	s.running = true // the page asks right away
	s.mu.Unlock()
	go func() {
		if s.Make(context.Background()) == nil {
			s.deliver()
		}
	}()
}

// Run handles POST /hub-backups/run.
func (s *Service) Run(c *gin.Context) {
	if !s.needOn(c) {
		return
	}
	cfg := s.config()
	if cfg.Recipient == "" || len(cfg.Nodes) == 0 {
		fail(c, http.StatusConflict, "choose nodes and make a recovery key first")
		return
	}
	s.mu.Lock()
	busy := s.running
	s.mu.Unlock()
	if busy {
		fail(c, http.StatusConflict, "a backup is already being made")
		return
	}
	s.runNow()
	c.JSON(http.StatusAccepted, s.state())
}

// StopWaiting handles POST /hub-backups/stop-waiting: nodes that never came back after a restore count as down again.
func (s *Service) StopWaiting(c *gin.Context) {
	s.db.Delete(&models.Setting{}, "key = ?", RestoredAtKey)
	c.JSON(http.StatusOK, s.state())
}

func (s *Service) serve(c *gin.Context) {
	name := c.Param("name")
	if ok, _ := filepath.Match(filePattern, name); !ok || name != filepath.Base(name) {
		fail(c, http.StatusNotFound, "no such backup")
		return
	}
	f, err := os.Open(filepath.Join(s.Dir, name))
	if err != nil {
		fail(c, http.StatusNotFound, "the Hub only has the newest backup; the nodes have the others")
		return
	}
	defer f.Close()
	// The Hub's server gives every response 15 seconds; a slow line needs longer.
	_ = http.NewResponseController(c.Writer).SetWriteDeadline(time.Now().Add(jobTimeout * time.Second))
	c.Header("Content-Disposition", `attachment; filename="`+name+`"`)
	c.Header("Content-Type", "application/octet-stream")
	http.ServeContent(c.Writer, c.Request, "", time.Time{}, f)
}

// Download handles GET /hub-backups/:name/download.
func (s *Service) Download(c *gin.Context) { s.serve(c) }

// ForNode handles GET /hub-backup-files/:name, on the private network only.
func (s *Service) ForNode(c *gin.Context) {
	given := strings.TrimPrefix(c.GetHeader("Authorization"), "Bearer ")
	if !hmac.Equal([]byte(given), []byte(s.token(c.Param("name")))) {
		fail(c, http.StatusUnauthorized, "bad token")
		return
	}
	s.serve(c)
}
