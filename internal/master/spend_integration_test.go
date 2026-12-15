package master

import (
	"context"
	"math"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/CHIMOOO/cpa-sync/internal/config"
	"github.com/CHIMOOO/cpa-sync/internal/follower"
	"github.com/CHIMOOO/cpa-sync/internal/spend"
	"github.com/CHIMOOO/cpa-sync/internal/spend/spendtest"
	"github.com/CHIMOOO/cpa-sync/internal/state"
	"github.com/CHIMOOO/cpa-sync/internal/web"
)

const tick = 50 * time.Millisecond

func followerConfig(t *testing.T, node, masterURL, cpaURL string) *config.Config {
	t.Helper()
	interval := config.Duration(tick)
	return &config.Config{
		Mode: config.ModeFollower, NodeName: node, Listen: ":0", DataDir: t.TempDir(),
		AdminPassword: "admin-password", SyncSecret: testSecret, SpendInterval: &interval,
		CPA:      config.CPA{BaseURL: cpaURL, ManagementKey: spendtest.Key, PluginID: spendtest.PluginID, Timeout: config.Duration(5 * time.Second)},
		Follower: config.Follower{MasterURL: masterURL, PollTimeout: config.Duration(time.Second), RecheckInterval: config.Duration(time.Hour), KeepBackups: 3},
	}
}

// eventually polls cond for up to 40 intervals.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(40 * tick)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(tick / 5)
	}
	t.Fatalf("%s did not happen within %s", what, 40*tick)
}

func remoteIs(p *spendtest.Plugin, id string, want float64) func() bool {
	return func() bool {
		got, ok := p.RemoteUSD(id, cycle)
		return ok && math.Abs(got-want) < 1e-9
	}
}

func run(ctx context.Context, wg *sync.WaitGroup, loop func(context.Context)) {
	wg.Add(1)
	go func() {
		defer wg.Done()
		loop(ctx)
	}()
}

func TestSpendExchangeEndToEnd(t *testing.T) {
	masterPlugin := spendtest.New(t, false)
	intranetPlugin := spendtest.New(t, false)
	officePlugin := spendtest.New(t, false)
	masterPlugin.SetUsage(usage("cap_a", 1.25), usage("cap_b", 10))
	intranetPlugin.SetUsage(usage("cap_a", 2.5))
	officePlugin.SetUsage(usage("cap_a", 0.75), usage("cap_b", 1))

	m := newMaster(t, t.TempDir(), masterPlugin.URL, tick)
	server := httptest.NewServer(m.Handler(web.NewAuth(func() string { return "admin-password" })))
	t.Cleanup(server.Close)
	intranet, err := follower.New(followerConfig(t, "intranet", server.URL, intranetPlugin.URL), "test")
	if err != nil {
		t.Fatal(err)
	}
	office, err := follower.New(followerConfig(t, "office", server.URL, officePlugin.URL), "test")
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	t.Cleanup(func() { cancel(); wg.Wait() })
	run(ctx, &wg, m.RunSpend)
	run(ctx, &wg, intranet.RunSpend)
	run(ctx, &wg, office.RunSpend)

	// Each plugin hears the sum of the other relays' local spend.
	eventually(t, "master plugin gets intranet + office for cap_a", remoteIs(masterPlugin, "cap_a", 2.5+0.75))
	eventually(t, "master plugin gets office for cap_b", remoteIs(masterPlugin, "cap_b", 1))
	eventually(t, "intranet plugin gets master + office", remoteIs(intranetPlugin, "cap_a", 1.25+0.75))
	eventually(t, "office plugin gets master + intranet for cap_a", remoteIs(officePlugin, "cap_a", 1.25+2.5))
	eventually(t, "office plugin gets master for cap_b", remoteIs(officePlugin, "cap_b", 10))

	// Spend grows on the intranet; the others follow within a few intervals.
	intranetPlugin.SetUsage(usage("cap_a", 4))
	eventually(t, "master plugin sees the intranet's new spend", remoteIs(masterPlugin, "cap_a", 4+0.75))
	eventually(t, "office plugin sees the intranet's new spend", remoteIs(officePlugin, "cap_a", 1.25+4))

	summary := m.spendView()
	if summary.Supported == nil || !*summary.Supported || summary.LastError != "" || len(summary.Nodes) != 3 {
		t.Fatalf("master spend status = %+v", summary)
	}
	if c := summary.Caps["cap_a"]; c == nil || math.Abs(c.TotalUSD-(1.25+4+0.75)) > 1e-9 {
		t.Fatalf("cap_a summary = %+v", c)
	}
	if n := warnings(m.events, ""); n != 0 {
		t.Fatalf("%d warnings on the master during a healthy exchange: %+v", n, m.events.Recent(20))
	}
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

func TestSpendOldPluginWarnsOnce(t *testing.T) {
	old := spendtest.New(t, true)
	m := newMaster(t, t.TempDir(), old.URL, tick)
	m.spend.Reprobe = 2 * tick
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	run(ctx, &wg, m.RunSpend)
	time.Sleep(12 * tick)
	cancel()
	wg.Wait()

	if n := warnings(m.events, spend.UnsupportedWarning); n != 1 {
		t.Fatalf("%d warnings for an old plugin, want exactly 1: %+v", n, m.events.Recent(20))
	}
	if n := warnings(m.events, ""); n != 1 {
		t.Fatalf("%d warnings in total, want 1: %+v", n, m.events.Recent(20))
	}
	st := m.spend.Status()
	if st.Supported == nil || *st.Supported {
		t.Fatalf("status = %+v, want unsupported", st)
	}
	// Asked again after each re-probe delay, not on every interval.
	if gets := old.Gets(); gets < 2 || gets > 8 {
		t.Fatalf("usage asked %d times in 12 intervals with a 2-interval re-probe", gets)
	}
}
