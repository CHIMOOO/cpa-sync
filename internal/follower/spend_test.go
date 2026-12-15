package follower

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/CHIMOOO/cpa-sync/internal/config"
	"github.com/CHIMOOO/cpa-sync/internal/secure"
	"github.com/CHIMOOO/cpa-sync/internal/spend"
	"github.com/CHIMOOO/cpa-sync/internal/spend/spendtest"
	"github.com/CHIMOOO/cpa-sync/internal/state"
	"github.com/CHIMOOO/cpa-sync/internal/syncapi"
)

const (
	testSecret = "a-shared-secret-long-enough-for-tests"
	tick       = 50 * time.Millisecond
)

var cycle = time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)

// fakeMaster checks signatures like the real master and answers every cap
// with a fixed remote value; old makes it answer 404 like an older cpa-sync.
type fakeMaster struct {
	keys secure.Keys
	old  bool

	mu      sync.Mutex
	reports []syncapi.SpendReport
}

func (fm *fakeMaster) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if fm.old || r.URL.Path != syncapi.PathSpend {
		http.NotFound(w, r)
		return
	}
	body, _ := io.ReadAll(r.Body)
	node := r.Header.Get(secure.HeaderNode)
	if err := fm.keys.Verify(r.Method, r.URL.RequestURI(), node, r.Header.Get(secure.HeaderTimestamp), r.Header.Get(secure.HeaderSignature), body, time.Now()); err != nil {
		http.Error(w, err.Error(), http.StatusUnauthorized)
		return
	}
	var report syncapi.SpendReport
	_ = json.Unmarshal(body, &report)
	fm.mu.Lock()
	fm.reports = append(fm.reports, report)
	fm.mu.Unlock()
	reply := syncapi.SpendReply{At: time.Now().UTC().Truncate(time.Second), Caps: []syncapi.SpendRemote{}}
	for _, c := range report.Caps {
		reply.Caps = append(reply.Caps, syncapi.SpendRemote{ID: c.ID, CycleStart: c.CycleStart, RemoteUSD: 9.5, AsOf: reply.At})
	}
	raw, _ := json.Marshal(reply)
	sealed, _ := fm.keys.Seal(raw)
	_, _ = w.Write(sealed)
}

func (fm *fakeMaster) received() []syncapi.SpendReport {
	fm.mu.Lock()
	defer fm.mu.Unlock()
	return append([]syncapi.SpendReport(nil), fm.reports...)
}

func newFollower(t *testing.T, masterURL, cpaURL string, dryRun bool) *Follower {
	t.Helper()
	interval := config.Duration(tick)
	f, err := New(&config.Config{
		Mode: config.ModeFollower, NodeName: "intranet", DataDir: t.TempDir(),
		AdminPassword: "admin-password", SyncSecret: testSecret, SpendInterval: &interval,
		CPA:      config.CPA{BaseURL: cpaURL, ManagementKey: spendtest.Key, PluginID: spendtest.PluginID, Timeout: config.Duration(5 * time.Second)},
		Follower: config.Follower{MasterURL: masterURL, DryRun: dryRun, KeepBackups: 3},
	}, "test")
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func startMaster(t *testing.T, old bool) (*fakeMaster, string) {
	t.Helper()
	keys, err := secure.Derive(testSecret)
	if err != nil {
		t.Fatal(err)
	}
	fm := &fakeMaster{keys: keys, old: old}
	server := httptest.NewServer(fm)
	t.Cleanup(server.Close)
	return fm, server.URL
}

// runFor runs the spend loop for n intervals.
func runFor(f *Follower, n int) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		f.RunSpend(ctx)
		close(done)
	}()
	time.Sleep(time.Duration(n) * tick)
	cancel()
	<-done
}

func warnings(events *state.Events, part string) int {
	n := 0
	for _, e := range events.Recent(1000) {
		if e.Level == "warn" && strings.Contains(e.Message, part) {
			n++
		}
	}
	return n
}

func TestSpendOldLocalPluginWarnsOnceAndTellsMaster(t *testing.T) {
	plugin := spendtest.New(t, true)
	fm, url := startMaster(t, false)
	f := newFollower(t, url, plugin.URL, false)
	f.spend.Reprobe = 2 * tick
	runFor(f, 12)

	if n := warnings(f.events, spend.UnsupportedWarning); n != 1 {
		t.Fatalf("%d warnings for an old plugin, want 1: %+v", n, f.events.Recent(20))
	}
	reports := fm.received()
	if len(reports) == 0 {
		t.Fatal("the master was not told that this plugin is too old")
	}
	for _, r := range reports {
		if r.Supported || len(r.Caps) != 0 || r.Node != "intranet" {
			t.Fatalf("report = %+v, want unsupported and empty", r)
		}
	}
	if _, puts := plugin.Remote(); puts != 0 {
		t.Fatalf("%d remote writes to a plugin without the route", puts)
	}
}

func TestSpendOldMasterWarnsOnce(t *testing.T) {
	plugin := spendtest.New(t, false)
	plugin.SetUsage(syncapi.SpendUsage{ID: "cap_a", CycleStart: cycle, LocalUSD: 1})
	_, url := startMaster(t, true)
	f := newFollower(t, url, plugin.URL, false)
	f.spend.Reprobe = 2 * tick
	runFor(f, 12)

	if n := warnings(f.events, spend.MasterUnsupportedWarning); n != 1 {
		t.Fatalf("%d warnings for an old master, want 1: %+v", n, f.events.Recent(20))
	}
	if n := warnings(f.events, ""); n != 1 {
		t.Fatalf("%d warnings in total, want 1: %+v", n, f.events.Recent(20))
	}
	st := f.spend.Status()
	if st.MasterSupported == nil || *st.MasterSupported || st.Supported == nil || !*st.Supported {
		t.Fatalf("status = %+v", st)
	}
}

func TestSpendDryRunExchangesButDoesNotWrite(t *testing.T) {
	plugin := spendtest.New(t, false)
	plugin.SetUsage(syncapi.SpendUsage{ID: "cap_a", CycleStart: cycle, LocalUSD: 1.5, LocalRequests: 4})
	fm, url := startMaster(t, false)
	f := newFollower(t, url, plugin.URL, true)
	runFor(f, 4)

	reports := fm.received()
	if len(reports) == 0 || !reports[0].Supported || len(reports[0].Caps) != 1 || reports[0].Caps[0].LocalUSD != 1.5 {
		t.Fatalf("reports = %+v", reports)
	}
	if _, puts := plugin.Remote(); puts != 0 {
		t.Fatalf("dry run wrote to the plugin %d times", puts)
	}
	st := f.spend.Status()
	if !st.DryRun || st.Applied || len(st.Remote) != 1 || st.Remote[0].RemoteUSD != 9.5 || st.LastOK.IsZero() {
		t.Fatalf("status = %+v", st)
	}
}

func TestSpendAppliesMasterReply(t *testing.T) {
	plugin := spendtest.New(t, false)
	plugin.SetUsage(syncapi.SpendUsage{ID: "cap_a", CycleStart: cycle, LocalUSD: 1.5})
	_, url := startMaster(t, false)
	f := newFollower(t, url, plugin.URL, false)
	runFor(f, 3)
	if got, ok := plugin.RemoteUSD("cap_a", cycle); !ok || got != 9.5 {
		t.Fatalf("plugin remote = %v %v, want 9.5", got, ok)
	}
	if st := f.spend.Status(); !st.Applied || st.LastError != "" {
		t.Fatalf("status = %+v", st)
	}
}
