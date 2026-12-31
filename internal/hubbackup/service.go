package hubbackup

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/joho/godotenv"
	"gorm.io/gorm"

	"github.com/asdl/hub/internal/models"
	"github.com/asdl/hub/internal/notify"
)

const (
	// NodeDir is where nodes keep backups.
	NodeDir = "/var/lib/asdl/hub-backups"

	runHour     = 2 // UTC
	retryAfter  = time.Hour
	missingFor  = 6 * time.Hour // a copy still missing after this long is worth an alert
	keepDaily   = 7
	keepWeekly  = 4
	jobScope    = "hub-backup"
	jobTimeout  = 1800
	filePattern = "hub-*.age"
)

type Config struct {
	DSN     string
	Dir     string // where the newest backup waits for the nodes
	EnvFile string
	Version string
	// NodeURL is how nodes reach the Hub over the private network; empty if they can't.
	NodeURL string
	Secret  string // signs the addresses nodes download from
}

// Service makes a backup every night and gets it onto the chosen nodes.
type Service struct {
	Config
	db  *gorm.DB
	on  atomic.Bool
	now func() time.Time
	// network returns the private network's configuration; replaced in tests.
	network func(iface string) (string, error)

	making  sync.Mutex // one backup at a time
	mu      sync.Mutex // guards the fields below, and changes to the records
	running bool
	tried   time.Time
	pending *pendingKey
}

// pendingKey is a recovery key that was shown but not yet confirmed as saved.
type pendingKey struct {
	key  Key
	tail string
}

func New(db *gorm.DB, c Config) *Service {
	return &Service{Config: c, db: db, now: time.Now, network: readNetwork}
}

// Switch turns nightly backups on or off.
func (s *Service) Switch(on bool) { s.on.Store(on) }

func (s *Service) Start() {
	go func() {
		for range time.Tick(time.Minute) {
			s.tick()
		}
	}()
}

func (s *Service) config() *models.HubBackupConfig {
	var c models.HubBackupConfig
	if s.db.Limit(1).Find(&c).RowsAffected == 0 {
		return &models.HubBackupConfig{ID: 1}
	}
	return &c
}

func (s *Service) backups() []models.HubBackup {
	var list []models.HubBackup
	s.db.Order("created_at DESC").Find(&list)
	return list
}

// lastRunTime is the latest moment a backup should have been made.
func lastRunTime(now time.Time) time.Time {
	now = now.UTC()
	t := time.Date(now.Year(), now.Month(), now.Day(), runHour, 0, 0, 0, time.UTC)
	if t.After(now) {
		t = t.AddDate(0, 0, -1)
	}
	return t
}

func (s *Service) tick() {
	if !s.on.Load() {
		return
	}
	c := s.config()
	if c.Recipient == "" || len(c.Nodes) == 0 {
		return
	}
	now := s.now()
	list := s.backups()
	s.mu.Lock()
	due := (len(list) == 0 || list[0].CreatedAt.Before(lastRunTime(now))) && now.Sub(s.tried) >= retryAfter
	s.mu.Unlock()
	if due {
		if err := s.Make(context.Background()); err != nil {
			s.complain(c, err)
		}
	}
	s.deliver()
}

// complain sends an alert that no backup could be made, once a day.
func (s *Service) complain(c *models.HubBackupConfig, err error) {
	if s.now().Sub(c.AlertedAt) < 20*time.Hour {
		return
	}
	s.db.Model(&models.HubBackupConfig{}).Where("id = ?", c.ID).Update("alerted_at", s.now())
	notify.Send(notify.Event{Type: notify.EventBackupFailed, Level: notify.LevelError, Title: "The Hub could not be backed up",
		Message: err.Error() + ". It is tried again every hour.", URL: notify.Link("/backups")})
}

// Make makes a backup now.
func (s *Service) Make(ctx context.Context) error {
	if !s.making.TryLock() {
		return errors.New("a backup is already being made")
	}
	defer s.making.Unlock()
	s.mu.Lock()
	s.running, s.tried = true, s.now()
	s.mu.Unlock()
	err := s.make(ctx)
	s.mu.Lock()
	s.running = false
	s.mu.Unlock()
	text := ""
	if err != nil {
		text = err.Error()
		log.Printf("⚠️ Backing up the Hub failed: %v", err)
	}
	s.db.Model(&models.HubBackupConfig{}).Where("id = ?", 1).Update("last_error", text)
	return err
}

func (s *Service) make(ctx context.Context) error {
	c := s.config()
	if c.Recipient == "" {
		return errors.New("backups are not set up yet")
	}
	if c.Proof == "" {
		return errors.New("the saved key can't be read; make a new recovery key")
	}
	key := Key{Recipient: c.Recipient, Proof: string(c.Proof)}
	h := Header{HubVersion: s.Version, CreatedAt: s.now().UTC()}
	var err error
	if h.Env, err = readEnv(s.EnvFile); err != nil {
		return err
	}
	if os.Getenv("WG_HUB_PUBKEY") != "" {
		h.Interface = os.Getenv("WG_INTERFACE")
		if h.Interface == "" {
			h.Interface = "asdl0"
		}
		if h.WireGuard, err = s.network(h.Interface); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(s.Dir, ".new-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	sum := sha256.New()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	if err := Write(ctx, io.MultiWriter(tmp, sum), s.DSN, key, h); err != nil {
		return err
	}
	info, err := tmp.Stat()
	if err == nil {
		err = tmp.Sync()
	}
	if err != nil {
		return err
	}
	b := models.HubBackup{Name: FileName(h.CreatedAt), CreatedAt: h.CreatedAt, SizeBytes: info.Size(),
		SHA256: hex.EncodeToString(sum.Sum(nil)), KeyID: key.ID(), HubVersion: s.Version, Copies: []models.BackupCopy{}}
	if err := os.Rename(tmp.Name(), filepath.Join(s.Dir, b.Name)); err != nil {
		return err
	}
	if err := s.db.Create(&b).Error; err != nil {
		return err
	}
	// The Hub keeps only the newest; the nodes have the rest.
	files, _ := filepath.Glob(filepath.Join(s.Dir, filePattern))
	for _, f := range files {
		if filepath.Base(f) != b.Name {
			os.Remove(f)
		}
	}
	log.Printf("🗄️ Backed up the Hub: %s (%d KB)", b.Name, b.SizeBytes>>10)
	s.prune()
	return nil
}

// readEnv returns the .env file, with the two keys that make stored secrets readable even if they were set elsewhere.
func readEnv(file string) (string, error) {
	b, err := os.ReadFile(file)
	if err != nil && !os.IsNotExist(err) {
		return "", err
	}
	text := string(b)
	for _, k := range []string{"JWT_SECRET", "SECRETS_KEY"} {
		if v := os.Getenv(k); v != "" && EnvValue(text, k) == "" {
			text = strings.TrimRight(text, "\n") + "\n" + k + "=" + v + "\n"
		}
	}
	return text, nil
}

// EnvValue reads one setting from the text of a .env file.
func EnvValue(text, key string) string {
	values, _ := godotenv.Unmarshal(text)
	return values[key]
}

// readNetwork asks WireGuard for its running configuration, which has the private key. The Hub may already manage
// WireGuard, so this needs no access it doesn't have.
func readNetwork(iface string) (string, error) {
	out, err := exec.Command("wg", "showconf", iface).Output()
	if err != nil || !strings.Contains(string(out), "PrivateKey") {
		out, err = exec.Command("sudo", "-n", "wg", "showconf", iface).Output()
	}
	if err != nil || !strings.Contains(string(out), "PrivateKey") {
		return "", errors.New("could not read the private network's key, and without it every node would have to be added again")
	}
	ip, network := os.Getenv("WG_HUB_IP"), os.Getenv("WG_CIDR")
	_, bits, ok := strings.Cut(network, "/")
	if ip == "" || !ok {
		return "", errors.New("WG_HUB_IP and WG_CIDR must be set")
	}
	// showconf leaves out what only wg-quick knows.
	return strings.Replace(string(out), "[Interface]\n", "[Interface]\nAddress = "+ip+"/"+bits+"\n", 1), nil
}

// keep says which backups to keep: the newest of each of the last days that have one, then of each of the weeks before.
func keep(list []models.HubBackup) map[string]bool {
	list = slices.Clone(list)
	slices.SortFunc(list, func(a, b models.HubBackup) int { return b.CreatedAt.Compare(a.CreatedAt) })
	kept, days, weeks := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, b := range list {
		at := b.CreatedAt.UTC()
		day := at.Format(time.DateOnly)
		if days[day] {
			continue
		}
		if len(days) < keepDaily {
			days[day], kept[b.Name] = true, true
			continue
		}
		y, w := at.ISOWeek()
		week := fmt.Sprint(y, "-", w)
		if !weeks[week] && len(weeks) < keepWeekly {
			weeks[week], kept[b.Name] = true, true
		}
	}
	return kept
}

func (s *Service) prune() {
	list := s.backups()
	kept := keep(list)
	for _, b := range list {
		if !kept[b.Name] {
			s.db.Delete(&models.HubBackup{}, "name = ?", b.Name)
		}
	}
}

// ---------- getting it onto the nodes ----------

func (s *Service) token(name string) string {
	m := hmac.New(sha256.New, []byte(s.Secret))
	m.Write([]byte("asdl-hub/backup/v1\x00" + name))
	return hex.EncodeToString(m.Sum(nil))
}

// storeScript runs on a node. The older backups go only once the new one is there and right.
const storeScript = `set -eu
umask 077
DIR=` + NodeDir + `
mkdir -p "$DIR"
rm -f "$DIR"/.new-*
TMP="$DIR/.new-$$"
trap 'rm -f "$TMP"' EXIT
curl -fsS --max-time 1700 -H "Authorization: Bearer $ASDL_BACKUP_TOKEN" -o "$TMP" "$ASDL_BACKUP_URL"
GOT=$( (sha256sum "$TMP" 2>/dev/null || shasum -a 256 "$TMP") | cut -d' ' -f1)
[ "$GOT" = "$ASDL_BACKUP_SHA256" ] || { echo "the copy doesn't match its checksum"; exit 1; }
mv "$TMP" "$DIR/$ASDL_BACKUP_NAME"
for f in "$DIR"/` + filePattern + `; do
  case " $ASDL_BACKUP_KEEP " in *" ${f##*/} "*) ;; *) rm -f "$f" ;; esac
done
echo "stored $ASDL_BACKUP_NAME in $DIR"
`

func (s *Service) send(b *models.HubBackup, nodeID string, kept string) (string, error) {
	job := &models.Job{ID: uuid.New().String(), NodeID: nodeID, Type: models.JobTypeCommand, Status: models.JobStatusPending,
		Command: storeScript, Timeout: jobTimeout, CreatedAt: s.now(), Scope: jobScope,
		Environment: []string{"ASDL_BACKUP_TOKEN=" + s.token(b.Name), "ASDL_BACKUP_URL=" + s.NodeURL + "/api/v1/hub-backup-files/" + b.Name,
			"ASDL_BACKUP_SHA256=" + b.SHA256, "ASDL_BACKUP_NAME=" + b.Name, "ASDL_BACKUP_KEEP=" + kept},
	}
	return job.ID, s.db.Create(job).Error
}

// deliver sees how the copies are doing, and sends the newest backup to chosen nodes that don't have it.
func (s *Service) deliver() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.running {
		return // a newer one is on its way
	}
	list := s.backups()
	for i := range list {
		if s.follow(&list[i], i == 0) {
			s.db.Model(&list[i]).Select("copies").Updates(&list[i])
		}
	}
	if len(list) == 0 {
		return
	}
	newest := &list[0]
	if _, err := os.Stat(filepath.Join(s.Dir, newest.Name)); err != nil {
		return // restored on a new server, or deleted by hand: tonight's will do
	}
	names := []string{}
	for _, b := range list {
		names = append(names, b.Name)
	}
	c := s.config()
	var missing []string
	stored := 0
	for _, id := range c.Nodes {
		var node models.Node
		if s.db.Limit(1).Find(&node, "id = ?", id).RowsAffected == 0 {
			missing = append(missing, "a node that was removed")
			continue
		}
		at := slices.IndexFunc(newest.Copies, func(cp models.BackupCopy) bool { return cp.NodeID == id })
		if at >= 0 && newest.Copies[at].Status == models.BackupCopyStored {
			stored++
			continue
		}
		missing = append(missing, node.Hostname)
		if !node.Online || at >= 0 && (newest.Copies[at].Status == models.BackupCopySending || s.now().Sub(newest.Copies[at].At) < retryAfter) {
			continue
		}
		job, err := s.send(newest, id, strings.Join(names, " "))
		if err != nil {
			log.Printf("⚠️ Could not send the Hub's backup to %s: %v", node.Hostname, err)
			continue
		}
		cp := models.BackupCopy{NodeID: id, JobID: job, Status: models.BackupCopySending, At: s.now()}
		if at >= 0 {
			newest.Copies[at] = cp
		} else {
			newest.Copies = append(newest.Copies, cp)
		}
		s.db.Model(newest).Select("copies").Updates(newest)
	}
	if len(missing) == 0 || newest.Alerted || s.now().Sub(newest.CreatedAt) < missingFor {
		return
	}
	newest.Alerted = true
	s.db.Model(newest).Select("alerted").Updates(newest)
	ev := notify.Event{Type: notify.EventBackupFailed, Level: notify.LevelWarning, Title: "A backup of the Hub is missing on " + strings.Join(missing, " and "),
		Message: "It is sent as soon as the node can take it.", URL: notify.Link("/backups")}
	if stored == 0 {
		ev.Level, ev.Title = notify.LevelError, "The Hub's latest backup is only on the Hub itself"
		ev.Message = "None of the chosen nodes has it: " + strings.Join(missing, ", ") + ". If this server fails now, you lose what changed since the backup before."
	}
	notify.Send(ev)
}

// follow updates the copies being sent from their jobs, and reports whether any changed.
func (s *Service) follow(b *models.HubBackup, newest bool) (changed bool) {
	for i := range b.Copies {
		cp := &b.Copies[i]
		if cp.Status != models.BackupCopySending {
			continue
		}
		var job models.Job
		found := s.db.Limit(1).Find(&job, "id = ?", cp.JobID).RowsAffected > 0
		switch {
		case found && job.Status == models.JobStatusCompleted:
			cp.Status, cp.At = models.BackupCopyStored, s.now()
		case found && job.Status == models.JobStatusPending && !newest:
			// Its node was away all day; the file is gone and a newer one is waiting.
			s.db.Model(&models.Job{}).Where("id = ? AND status = ?", job.ID, models.JobStatusPending).Update("status", models.JobStatusCancelled)
			cp.Status, cp.Error, cp.At = models.BackupCopyFailed, "The node was offline.", s.now()
		case found && (job.Status == models.JobStatusPending || job.Status == models.JobStatusRunning):
			continue
		default:
			cp.Status, cp.Error, cp.At = models.BackupCopyFailed, "The node could not store it; see its job.", s.now()
		}
		changed = true
	}
	return changed
}
