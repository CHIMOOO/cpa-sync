package spend

import (
	"errors"
	"math"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/CHIMOOO/cpa-sync/internal/state"
	"github.com/CHIMOOO/cpa-sync/internal/syncapi"
)

var (
	cycle     = time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	lastCycle = time.Date(2026, 11, 1, 7, 0, 0, 0, time.UTC)
	now       = time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
)

func usage(id string, start time.Time, usd float64) syncapi.SpendUsage {
	return syncapi.SpendUsage{ID: id, CycleStart: start, LocalUSD: usd, LocalRequests: int64(usd * 10)}
}

func remoteOf(t *testing.T, list []syncapi.SpendRemote, id string, start time.Time) syncapi.SpendRemote {
	t.Helper()
	for _, r := range list {
		if r.ID == id && r.CycleStart.Equal(start) {
			return r
		}
	}
	t.Fatalf("no remote for %s %s in %+v", id, start, list)
	return syncapi.SpendRemote{}
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestRemoteSumsOtherRelaysByCapAndCycle(t *testing.T) {
	book := OpenBook(filepath.Join(t.TempDir(), "spend.json"))
	book.SetSelf("us", now, []syncapi.SpendUsage{usage("cap_a", cycle, 1.25), usage("cap_b", cycle, 4)})
	// intranet reported long ago and then went quiet: it still counts.
	book.Report(syncapi.SpendReport{Node: "intranet", At: now.Add(-3 * time.Hour), Supported: true,
		Caps: []syncapi.SpendUsage{usage("cap_a", cycle, 2.5), usage("cap_b", lastCycle, 50)}}, now.Add(-3*time.Hour))
	// office is still on the old cycle for cap_a.
	book.Report(syncapi.SpendReport{Node: "office", At: now.Add(-5 * time.Second), Supported: true,
		Caps: []syncapi.SpendUsage{usage("cap_a", lastCycle, 30), usage("cap_b", cycle, 0.5)}}, now)

	self := book.RemoteForSelf([]syncapi.SpendUsage{usage("cap_a", cycle, 1.25), usage("cap_b", cycle, 4)}, now)
	if r := remoteOf(t, self, "cap_a", cycle); !near(r.RemoteUSD, 2.5) || !r.AsOf.Equal(now.Add(-3*time.Hour)) {
		t.Fatalf("master cap_a = %+v, want 2.5 from intranet as of 3h ago", r)
	}
	if r := remoteOf(t, self, "cap_b", cycle); !near(r.RemoteUSD, 0.5) || !r.AsOf.Equal(now.Add(-5*time.Second)) {
		t.Fatalf("master cap_b = %+v, want 0.5 from office only (intranet is on the old cycle)", r)
	}

	intranet := book.RemoteFor("intranet", []syncapi.SpendUsage{usage("cap_a", cycle, 2.5)}, now)
	if r := remoteOf(t, intranet, "cap_a", cycle); !near(r.RemoteUSD, 1.25) || !r.AsOf.Equal(now) {
		t.Fatalf("intranet cap_a = %+v, want the master's 1.25", r)
	}
	office := book.RemoteFor("office", []syncapi.SpendUsage{usage("cap_a", lastCycle, 30), usage("cap_b", cycle, 0.5)}, now)
	if r := remoteOf(t, office, "cap_a", lastCycle); r.RemoteUSD != 0 || !r.AsOf.Equal(now) {
		t.Fatalf("office old-cycle cap_a = %+v, want 0 as of now (nobody else is on that cycle)", r)
	}
	if r := remoteOf(t, office, "cap_b", cycle); !near(r.RemoteUSD, 4) || !r.AsOf.Equal(now) {
		t.Fatalf("office cap_b = %+v, want master's 4 (intranet's old cycle excluded)", r)
	}

	// Forgetting a follower drops its spend from everyone's remote.
	book.Forget("intranet")
	self = book.RemoteForSelf([]syncapi.SpendUsage{usage("cap_a", cycle, 1.25)}, now)
	if r := remoteOf(t, self, "cap_a", cycle); r.RemoteUSD != 0 {
		t.Fatalf("after forgetting intranet cap_a = %+v, want 0", r)
	}
}

func TestRemoteAsOfIsOldestContributor(t *testing.T) {
	others := []syncapi.SpendReport{
		{Node: "a", At: now.Add(-10 * time.Second), Caps: []syncapi.SpendUsage{usage("cap_x", cycle, 1)}},
		{Node: "b", At: now.Add(-40 * time.Second), Caps: []syncapi.SpendUsage{usage("cap_x", cycle, 2)}},
		{Node: "c", At: now.Add(-time.Hour), Caps: []syncapi.SpendUsage{usage("cap_y", cycle, 7)}},
	}
	got := Remote([]syncapi.SpendUsage{usage("cap_x", cycle.In(time.FixedZone("PST", -8*3600)), 0)}, others, now)
	if len(got) != 1 || !near(got[0].RemoteUSD, 3) || !got[0].AsOf.Equal(now.Add(-40*time.Second)) {
		t.Fatalf("Remote = %+v", got)
	}
	if got[0].CycleStart.Location() != time.UTC {
		t.Fatalf("cycle_start not in UTC: %v", got[0].CycleStart)
	}
}

func TestBookPersistsAndReloads(t *testing.T) {
	path := filepath.Join(t.TempDir(), "spend.json")
	book := OpenBook(path)
	book.SetSelf("us", now, []syncapi.SpendUsage{usage("cap_a", cycle, 1)})
	book.Report(syncapi.SpendReport{Node: "intranet", At: now, Supported: true, Caps: []syncapi.SpendUsage{usage("cap_a", cycle, 2)}}, now)
	book.Report(syncapi.SpendReport{Node: "office", At: now, Supported: true, Caps: []syncapi.SpendUsage{usage("cap_a", cycle, 3)}}, now)

	reloaded := OpenBook(path)
	if r := reloaded.RemoteFor("intranet", []syncapi.SpendUsage{usage("cap_a", cycle, 2)}, now); !near(r[0].RemoteUSD, 4) {
		t.Fatalf("reloaded remote for intranet = %+v, want 1 + 3", r)
	}
	summary := reloaded.Summary()
	if len(summary.Nodes) != 3 || !summary.Nodes[0].Self || summary.Nodes[1].Node != "intranet" || summary.Nodes[2].Node != "office" {
		t.Fatalf("nodes = %+v", summary.Nodes)
	}
	if c := summary.Caps["cap_a"]; c == nil || !near(c.TotalUSD, 6) || c.TotalRequests != 60 || len(c.Nodes) != 3 {
		t.Fatalf("cap_a summary = %+v", c)
	}

	reloaded.Forget("office")
	again := OpenBook(path)
	if c := again.Summary().Caps["cap_a"]; c == nil || !near(c.TotalUSD, 3) || len(c.Nodes) != 2 {
		t.Fatalf("after forget and reload cap_a = %+v", c)
	}
}

func TestBookKeepsSpendOfRelayWhosePluginWentAway(t *testing.T) {
	book := OpenBook(filepath.Join(t.TempDir(), "spend.json"))
	book.Report(syncapi.SpendReport{Node: "intranet", At: now.Add(-time.Minute), Supported: true, Caps: []syncapi.SpendUsage{usage("cap_a", cycle, 2)}}, now.Add(-time.Minute))
	book.Report(syncapi.SpendReport{Node: "intranet", At: now, Supported: false, Caps: []syncapi.SpendUsage{}}, now)
	if r := book.RemoteForSelf([]syncapi.SpendUsage{usage("cap_a", cycle, 0)}, now); !near(r[0].RemoteUSD, 2) {
		t.Fatalf("remote = %+v, want the earlier 2", r)
	}
	if n := book.Summary().Nodes[0]; n.Supported || !n.Seen.Equal(now) {
		t.Fatalf("node = %+v, want unsupported and seen now", n)
	}
}

func TestSummaryCountsOnlyNewestCycle(t *testing.T) {
	book := OpenBook(filepath.Join(t.TempDir(), "spend.json"))
	book.SetSelf("us", now, []syncapi.SpendUsage{usage("cap_a", cycle, 1)})
	book.Report(syncapi.SpendReport{Node: "intranet", At: now, Supported: true, Caps: []syncapi.SpendUsage{usage("cap_a", lastCycle, 80)}}, now)
	c := book.Summary().Caps["cap_a"]
	if !c.CycleStart.Equal(cycle) || !near(c.TotalUSD, 1) || c.Nodes[1].Counted || !c.Nodes[0].Counted {
		t.Fatalf("summary = %+v", c)
	}
}

func TestValidation(t *testing.T) {
	good := usage("cap_0123456789ab", cycle, 1)
	if err := ValidUsage([]syncapi.SpendUsage{good}); err != nil {
		t.Fatal(err)
	}
	bad := map[string]syncapi.SpendUsage{
		"negative":     {ID: "cap_a", CycleStart: cycle, LocalUSD: -1},
		"nan":          {ID: "cap_a", CycleStart: cycle, LocalUSD: math.NaN()},
		"inf":          {ID: "cap_a", CycleStart: cycle, LocalUSD: math.Inf(1)},
		"no cycle":     {ID: "cap_a", LocalUSD: 1},
		"empty id":     {CycleStart: cycle},
		"odd id":       {ID: "cap a/../", CycleStart: cycle},
		"neg requests": {ID: "cap_a", CycleStart: cycle, LocalRequests: -2},
	}
	for name, value := range bad {
		if err := ValidUsage([]syncapi.SpendUsage{value}); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if err := ValidUsage([]syncapi.SpendUsage{good, good}); err == nil {
		t.Error("duplicate cap and cycle accepted")
	}
	if err := ValidRemote([]syncapi.SpendRemote{{ID: "cap_a", CycleStart: cycle, RemoteUSD: math.Inf(-1)}}); err == nil {
		t.Error("infinite remote accepted")
	}
	if err := ValidRemote([]syncapi.SpendRemote{{ID: "cap_a", CycleStart: cycle, RemoteUSD: 0}}); err != nil {
		t.Error(err)
	}
}

func countEvents(events *state.Events, level, part string) int {
	n := 0
	for _, e := range events.Recent(1000) {
		if e.Level == level && strings.Contains(e.Message, part) {
			n++
		}
	}
	return n
}

func TestTrackerWarnsOnceAndReprobes(t *testing.T) {
	events := state.NewEvents(t.TempDir(), 100)
	tracker := NewTracker(events, 10*time.Second, false)
	start := now
	if !tracker.Due(start) {
		t.Fatal("not due at start")
	}
	tracker.PluginUnsupported(start)
	if tracker.Due(start.Add(9 * time.Minute)) {
		t.Fatal("due again before the re-probe")
	}
	if !tracker.Due(start.Add(10 * time.Minute)) {
		t.Fatal("not due after 10 minutes")
	}
	tracker.PluginUnsupported(start.Add(10 * time.Minute))
	tracker.PluginUnsupported(start.Add(20 * time.Minute))
	if n := countEvents(events, "warn", UnsupportedWarning); n != 1 {
		t.Fatalf("%d unsupported warnings, want 1", n)
	}
	if st := tracker.Status(); st.Supported == nil || *st.Supported || st.LastError != UnsupportedWarning {
		t.Fatalf("status = %+v", st)
	}
	tracker.PluginSupported(start.Add(30 * time.Minute))
	if countEvents(events, "info", "已支持") != 1 || !tracker.Due(start.Add(30*time.Minute)) {
		t.Fatal("upgrade not noticed")
	}

	// Other failures: at most one warning per 10 minutes, retried every time.
	boom := errors.New("connection refused")
	for i := range 30 {
		at := start.Add(time.Hour + time.Duration(i)*10*time.Second)
		if !tracker.Due(at) {
			t.Fatal("failure stopped the retries")
		}
		tracker.Fail(at, boom)
	}
	if n := countEvents(events, "warn", "connection refused"); n != 1 {
		t.Fatalf("%d failure warnings in 5 minutes, want 1", n)
	}
	tracker.Fail(start.Add(time.Hour+10*time.Minute), boom)
	if n := countEvents(events, "warn", "connection refused"); n != 2 {
		t.Fatalf("%d failure warnings after 10 minutes, want 2", n)
	}
	tracker.Done(start.Add(2*time.Hour), []syncapi.SpendUsage{usage("cap_a", cycle, 1)}, nil, true, nil)
	if countEvents(events, "info", "已恢复") != 1 {
		t.Fatal("recovery not logged")
	}
	if st := tracker.Status(); st.LastError != "" || len(st.Local) != 1 || st.Remote == nil || !st.Enabled || st.Interval != "10s" {
		t.Fatalf("status after success = %+v", st)
	}
}
