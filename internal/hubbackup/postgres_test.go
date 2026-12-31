package hubbackup_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/asdl/hub/internal/db"
	"github.com/asdl/hub/internal/embeddedpg"
	"github.com/asdl/hub/internal/hubbackup"
	"github.com/asdl/hub/internal/models"
)

// fingerprint is every table's columns, indexes, constraints and rows, as text.
func fingerprint(t *testing.T, g *gorm.DB) map[string]string {
	t.Helper()
	out := map[string]string{}
	var tables []string
	g.Raw("SELECT tablename FROM pg_tables WHERE schemaname = 'public' ORDER BY 1").Scan(&tables)
	for _, table := range tables {
		var parts []string
		for _, q := range []string{
			"SELECT string_agg(column_name||' '||data_type||' '||is_nullable||' '||coalesce(column_default,''), E'\\n' ORDER BY ordinal_position) FROM information_schema.columns WHERE table_name = '" + table + "'",
			"SELECT string_agg(indexdef, E'\\n' ORDER BY indexname) FROM pg_indexes WHERE schemaname = 'public' AND tablename = '" + table + "'",
			"SELECT string_agg(conname||' '||pg_get_constraintdef(oid), E'\\n' ORDER BY conname) FROM pg_constraint WHERE contype <> 'n' AND conrelid = 'public.\"" + table + "\"'::regclass",
			"SELECT md5(string_agg(r::text, E'\\n' ORDER BY r::text)) FROM public.\"" + table + "\" r",
		} {
			var s *string
			if err := g.Raw(q).Scan(&s).Error; err != nil {
				t.Fatal(err)
			}
			if s != nil {
				parts = append(parts, *s)
			}
		}
		out[table] = strings.Join(parts, "\n--\n")
	}
	return out
}

// A whole Hub's database goes into a backup and comes out the same in another, already used, Hub.
func TestRoundTrip(t *testing.T) {
	if os.Getenv("ASDL_TEST_EMBEDDED_PG") != "1" {
		t.Skip("set ASDL_TEST_EMBEDDED_PG=1 to run against a real embedded PostgreSQL")
	}
	models.SetSecretsKey("test")
	open := func(port uint32) (string, *gorm.DB) {
		pg, err := embeddedpg.Start(embeddedpg.Config{Dir: t.TempDir(), Port: port, User: "asdl", Password: "testpw", Database: "asdl_hub"})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { pg.Stop() })
		dsn := fmt.Sprintf("host=127.0.0.1 port=%d user=asdl password=testpw dbname=asdl_hub sslmode=disable", port)
		g, err := db.Init(dsn)
		if err != nil {
			t.Fatal(err)
		}
		return dsn, g
	}
	fromDSN, from := open(54396)
	toDSN, to := open(54397)

	now := time.Now()
	odd := "tab\t newline\n backslash \\ quote ' \x01 emoji 🗄️"
	from.Create(&models.Node{ID: "ark", Hostname: odd, VPNIP: "10.0.0.2", Online: true, LastHeartbeat: now})
	from.Create(&models.Project{ID: "p1", Name: "shop", NodeID: "ark", Status: "running", EnvVars: models.SecretEnvVars{{Key: "PASSWORD", Value: "hunter2"}}})
	noise := make([]byte, 8<<20) // doesn't compress, so the file is long enough to be cut off halfway
	rand.Read(noise)
	from.Create(&models.PluginSnapshot{ID: "s", ProjectID: "p1", PluginID: "redis", Trigger: "manual", Data: noise})
	for i := range 3000 {
		from.Create(&models.Heartbeat{NodeID: fmt.Sprint("n", i)})
	}
	from.Exec("ALTER TABLE projects ADD COLUMN from_an_old_version numeric(10,2) DEFAULT 1.5")
	from.Exec("CREATE SEQUENCE odd START 5; SELECT nextval('odd'); SELECT nextval('odd')")
	to.Create(&models.Node{ID: "leftover", Hostname: "leftover", VPNIP: "10.0.0.9"})
	to.Exec("CREATE TABLE leftover (id int)")
	want := fingerprint(t, from)
	if len(want) < 20 {
		t.Fatalf("only %d tables", len(want))
	}

	recovery, key, _ := hubbackup.NewKey()
	var file bytes.Buffer
	if err := hubbackup.Write(context.Background(), &file, fromDSN, key, hubbackup.Header{CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	t.Logf("%d KB", file.Len()>>10)

	// A backup cut off halfway changes nothing.
	before := fingerprint(t, to)
	cut, err := hubbackup.Open(bytes.NewReader(file.Bytes()[:file.Len()-20]), recovery)
	if err != nil {
		t.Fatal(err)
	}
	if err := cut.Restore(context.Background(), toDSN, 1, now); err == nil {
		t.Fatal("restored a backup that was cut off")
	}
	if got := fingerprint(t, to); fmt.Sprint(got) != fmt.Sprint(before) {
		t.Fatal("a failed restore changed the database")
	}

	a, err := hubbackup.Open(&file, recovery)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Restore(context.Background(), toDSN, 1, now); err != nil {
		t.Fatal(err)
	}
	got := fingerprint(t, to)
	for table := range want {
		if table != "settings" && table != "hub_backups" && got[table] != want[table] {
			t.Errorf("%s differs:\n%s\n=== want\n%s", table, got[table], want[table])
		}
	}
	if len(got) != len(want) {
		t.Errorf("%d tables, want %d", len(got), len(want))
	}
	var listed models.HubBackup
	if to.First(&listed).Error != nil || listed.Name != hubbackup.FileName(now) || listed.KeyID != key.ID() {
		t.Errorf("the backup it was restored from isn't listed, so nodes would delete it: %+v", listed)
	}
	var next int
	to.Raw("SELECT nextval('odd')").Scan(&next)
	if next != 7 {
		t.Errorf("the sequence goes on at %d", next)
	}
	// The Hub starts on it, and can write to it.
	again, err := db.Init(toDSN)
	if err != nil {
		t.Fatal(err)
	}
	var p models.Project
	if err := again.First(&p, "id = ?", "p1").Error; err != nil || p.EnvVars[0].Value != "hunter2" {
		t.Fatalf("project %+v, err %v", p, err)
	}
	if err := again.Create(&models.Heartbeat{NodeID: "new"}).Error; err != nil {
		t.Errorf("writing after the restore: %v", err)
	}
}

// What a backup can't hold must stop it, not go missing.
func TestRefusesWhatItCannotHold(t *testing.T) {
	if os.Getenv("ASDL_TEST_EMBEDDED_PG") != "1" {
		t.Skip("set ASDL_TEST_EMBEDDED_PG=1 to run against a real embedded PostgreSQL")
	}
	models.SetSecretsKey("test")
	pg, err := embeddedpg.Start(embeddedpg.Config{Dir: t.TempDir(), Port: 54395, User: "asdl", Password: "testpw", Database: "asdl_hub"})
	if err != nil {
		t.Fatal(err)
	}
	defer pg.Stop()
	dsn := "host=127.0.0.1 port=54395 user=asdl password=testpw dbname=asdl_hub sslmode=disable"
	g, err := db.Init(dsn)
	if err != nil {
		t.Fatal(err)
	}
	g.Exec("CREATE VIEW busy AS SELECT 1")
	_, key, _ := hubbackup.NewKey()
	if err := hubbackup.Write(context.Background(), &bytes.Buffer{}, dsn, key, hubbackup.Header{}); err == nil || !strings.Contains(err.Error(), "busy") {
		t.Fatalf("err %v", err)
	}
}
