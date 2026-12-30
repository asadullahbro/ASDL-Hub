package services

import (
	"os"
	"testing"
	"time"

	"github.com/asdl/hub/internal/models"
	"github.com/asdl/hub/internal/testutil"
)

const g int64 = 1 << 30

func codes(a []Advice) map[string]string {
	m := map[string]string{}
	for _, x := range a {
		m[x.Code] = x.Severity
	}
	return m
}

func TestAdviceThrashingNode(t *testing.T) {
	m := Machine{Name: "ark", Online: true, Cores: 2, MemoryTotal: 12 * g, MemoryUsed: 11 * g, DiskTotal: 48 * g, DiskUsed: 30 * g, Load1: 22,
		Resources: &models.NodeResources{SwapTotal: 4 * g, SwapUsed: 4 * g, IOPressure: 85, At: time.Now(),
			TopProcs: []models.ProcessUse{{Name: "chrome", Count: 18, RSS: 3 * g, Swap: 2 * g}}}}
	c := codes(AdviceFor(m, nil))
	for code, sev := range map[string]string{"memory_high": AdviceCritical, "swap_full": AdviceCritical, "io_thrash": AdviceCritical, "load_high": AdviceCritical, "top_process": AdviceInfo} {
		if c[code] != sev {
			t.Errorf("%s = %q, want %q (all: %v)", code, c[code], sev, c)
		}
	}
	if a := AdviceFor(m, nil); a[0].Severity != AdviceCritical {
		t.Errorf("most urgent advice should come first: %v", a[0])
	}
}

func TestAdviceHealthyNodeIsQuiet(t *testing.T) {
	m := Machine{Name: "tower", Online: true, Cores: 12, MemoryTotal: 32 * g, MemoryUsed: 8 * g, DiskTotal: 500 * g, DiskUsed: 300 * g, Load1: 1,
		Resources: &models.NodeResources{SwapTotal: 4 * g, SwapUsed: 0, IOPressure: 0, At: time.Now()}}
	if a := AdviceFor(m, nil); len(a) != 0 {
		t.Errorf("healthy node got advice: %v", a)
	}
}

func TestAdviceOfflineAndRoom(t *testing.T) {
	if c := codes(AdviceFor(Machine{Name: "pc"}, nil)); c["offline"] != AdviceCritical {
		t.Errorf("offline node: %v", c)
	}
	tower := Machine{Name: "tower", Online: true, Cores: 12, MemoryTotal: 32 * g, MemoryUsed: 8 * g, DiskTotal: 500 * g, DiskUsed: 300 * g, Load1: 1}
	ark := Machine{Name: "ark", Online: true, Cores: 2, MemoryTotal: 12 * g, MemoryUsed: 11 * g, DiskTotal: 48 * g, DiskUsed: 10 * g, Load1: 1}
	if c := codes(AdviceFor(tower, []Machine{ark})); c["has_room"] != AdviceInfo {
		t.Errorf("tower should have room while ark is strained: %v", c)
	}
	if c := codes(AdviceFor(tower, []Machine{tower})); c["has_room"] != "" {
		t.Errorf("no room advice when nobody is strained: %v", c)
	}
}

func TestAdviceHubServerSmall(t *testing.T) {
	h := Machine{Name: "Hub server", Online: true, IsHub: true, Cores: 1, MemoryTotal: 952 << 20, MemoryUsed: 820 << 20, DiskTotal: 48 * g, DiskUsed: 20 * g}
	if c := codes(AdviceFor(h, nil)); c["hub_small"] != AdviceWarn || c["memory_high"] == "" {
		t.Errorf("small Hub server: %v", c)
	}
}

func TestParsers(t *testing.T) {
	total, avail, st, sf := parseMeminfo("MemTotal:  1000 kB\nMemAvailable: 400 kB\nSwapTotal: 200 kB\nSwapFree: 50 kB\n")
	if total != 1000*1024 || avail != 400*1024 || st != 200*1024 || sf != 50*1024 {
		t.Errorf("meminfo: %d %d %d %d", total, avail, st, sf)
	}
	psi := "some avg10=20.60 avg60=17.23 avg300=16.11 total=1\nfull avg10=16.91 avg60=15.40 avg300=14.63 total=2\n"
	if parsePSI(psi, "some") != 20.60 || parsePSI(psi, "full") != 16.91 || parsePSI("", "some") != -1 {
		t.Error("psi")
	}
	if a, b, c := parseLoadavg("21.73 23.30 24.52 3/900 1234"); a != 21.73 || b != 23.30 || c != 24.52 {
		t.Error("loadavg")
	}
	if statusKB("Name:\tx\nVmRSS:\t  2048 kB\n", "VmRSS") != 2048*1024 {
		t.Error("statusKB")
	}
	if h := CollectHostStats(); h.MemoryTotal == 0 || h.CPUCores == 0 {
		t.Errorf("CollectHostStats: %+v", h)
	}
}

func TestAdviceReport_HeartbeatResourcesReachTheReport(t *testing.T) {
	db := testutil.NewDB(t, &models.Node{}, &models.Setting{})
	db.Create(&models.Node{ID: "adv-ark", Hostname: "ark", VPNIP: "10.100.0.31", Online: true, CPU: 2,
		MemoryTotal: 12 * g, MemoryUsed: 11 * g, DiskTotal: 48 * g, DiskUsed: 20 * g,
		Resources: &models.NodeResources{SwapTotal: 4 * g, SwapUsed: 4 * g, IOPressure: 85, At: time.Now(),
			TopProcs: []models.ProcessUse{{Name: "chrome", Count: 18, RSS: 3 * g, Swap: 2 * g}}}})
	db.Create(&models.Node{ID: "adv-pc", Hostname: "pc", VPNIP: "10.100.0.32", Online: false})
	hub, nodes := NewAdviceService(db).Report()
	if hub.Stats.MemoryTotal == 0 || hub.Advice == nil {
		t.Errorf("the Hub server should report itself: %+v", hub.Stats)
	}
	byName := map[string]MachineAdvice{}
	for _, n := range nodes {
		byName[n.Name] = n
	}
	if c := codes(byName["ark"].Advice); c["swap_full"] != AdviceCritical || c["io_thrash"] != AdviceCritical {
		t.Errorf("ark: %v", c)
	}
	if byName["ark"].Resources == nil || byName["ark"].Resources.TopProcs[0].Name != "chrome" {
		t.Errorf("resources should survive the database round trip: %+v", byName["ark"].Resources)
	}
	if c := codes(byName["pc"].Advice); c["offline"] != AdviceCritical {
		t.Errorf("pc: %v", c)
	}
}

func TestAdviceWatch_AnnouncesOnlyPersistentProblemsOnce(t *testing.T) {
	w := newAdviceWatch()
	a := map[string]Advice{"ark/swap_full": {Code: "swap_full", Severity: AdviceCritical}}
	if got := w.observe(a); len(got) != 0 {
		t.Fatalf("one check is a spike, not an alert: %v", got)
	}
	if got := w.observe(a); len(got) != 1 {
		t.Fatalf("two in a row should announce: %v", got)
	}
	if got := w.observe(a); len(got) != 0 {
		t.Fatalf("already announced: %v", got)
	}
	w.observe(map[string]Advice{})
	w.observe(a)
	if got := w.observe(a); len(got) != 1 {
		t.Fatalf("after it clears, a new episode is announced again: %v", got)
	}
	spike := map[string]Advice{"x/io_thrash": {Code: "io_thrash", Severity: AdviceCritical}}
	w.observe(spike)
	w.observe(map[string]Advice{})
	if got := w.observe(spike); len(got) != 0 {
		t.Fatalf("a spike that cleared in between restarts the count: %v", got)
	}
}

func TestTopProcesses_UsesPrivateMemoryNotSharedPages(t *testing.T) {
	dir := t.TempDir()
	write := func(pid, status string) {
		if err := os.MkdirAll(dir+"/"+pid, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dir+"/"+pid+"/status", []byte(status), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Two browser processes each map 1 GB of the same shared pages but own 100 MB each.
	write("10", "Name:\tchrome\nVmRSS:\t1048576 kB\nRssAnon:\t102400 kB\nVmSwap:\t0 kB\n")
	write("11", "Name:\tchrome\nVmRSS:\t1048576 kB\nRssAnon:\t102400 kB\nVmSwap:\t0 kB\n")
	write("12", "Name:\told\nVmRSS:\t204800 kB\nVmSwap:\t0 kB\n") // no RssAnon: falls back to VmRSS
	got := topProcesses(dir, 5)
	if len(got) != 2 || got[0].Name != "old" && got[0].Name != "chrome" {
		t.Fatalf("unexpected: %+v", got)
	}
	for _, p := range got {
		if p.Name == "chrome" && p.RSS != 2*102400*1024 {
			t.Errorf("chrome should count private memory only (200 MB), got %d", p.RSS)
		}
		if p.Name == "old" && p.RSS != 204800*1024 {
			t.Errorf("fallback to VmRSS, got %d", p.RSS)
		}
	}
}
