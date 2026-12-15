package spend

import (
	"sync"
	"time"

	"github.com/CHIMOOO/cpa-sync/internal/state"
	"github.com/CHIMOOO/cpa-sync/internal/syncapi"
)

const (
	// DefaultReprobe is how long a relay waits before asking a plugin (or a
	// master) that lacked spend sharing again.
	DefaultReprobe = 10 * time.Minute
	// DefaultWarnEvery limits warnings about other failures.
	DefaultWarnEvery = 10 * time.Minute
)

// Status is what a relay's page shows about the spend exchange.
type Status struct {
	Enabled  bool   `json:"enabled"`
	Interval string `json:"interval"`
	// Supported is whether the local plugin has the spend routes; nil until
	// it was asked.
	Supported *bool `json:"supported"`
	// MasterSupported is the same for the master, on a follower only.
	MasterSupported *bool     `json:"master_supported,omitempty"`
	DryRun          bool      `json:"dry_run,omitempty"`
	LastOK          time.Time `json:"last_ok,omitzero"`
	LastError       string    `json:"last_error,omitempty"`
	LastErrorAt     time.Time `json:"last_error_at,omitzero"`
	// Local is this relay's own usage as last read from its plugin.
	Local []syncapi.SpendUsage `json:"local"`
	// Remote is the other relays' spend last handed (or, in dry run, that
	// would have been handed) to the local plugin.
	Remote []syncapi.SpendRemote `json:"remote"`
	// Applied is false when Remote was not written to the plugin (dry run).
	Applied bool     `json:"applied"`
	Ignored []string `json:"ignored,omitempty"`
}

type gate struct {
	known, ok bool
	probedAt  time.Time
}

func (g gate) due(now time.Time, reprobe time.Duration) bool {
	return !g.known || g.ok || now.Sub(g.probedAt) >= reprobe
}

func (g gate) value() *bool {
	if !g.known {
		return nil
	}
	ok := g.ok
	return &ok
}

// Tracker remembers whether the local plugin (and, on a follower, the master)
// supports spend sharing, keeps failure warnings rare and holds the latest
// exchange for the page. A missing route is warned about once and asked
// again every Reprobe; other failures are warned about at most once every
// WarnEvery while the loop keeps trying on every interval.
type Tracker struct {
	Reprobe   time.Duration
	WarnEvery time.Duration

	events   *state.Events
	interval time.Duration
	dryRun   bool

	mu       sync.Mutex
	plugin   gate
	master   gate
	warnedAt time.Time
	warned   bool
	st       Status
}

func NewTracker(events *state.Events, interval time.Duration, dryRun bool) *Tracker {
	return &Tracker{Reprobe: DefaultReprobe, WarnEvery: DefaultWarnEvery, events: events, interval: interval, dryRun: dryRun}
}

// Due reports whether an exchange should be tried now.
func (t *Tracker) Due(now time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.plugin.due(now, t.Reprobe) && t.master.due(now, t.Reprobe)
}

func (t *Tracker) setGate(g *gate, ok bool, now time.Time, warning, recovered string) {
	t.mu.Lock()
	wasOK, known := g.ok, g.known
	*g = gate{known: true, ok: ok, probedAt: now}
	if !ok {
		t.st.LastError, t.st.LastErrorAt = warning, now
	}
	t.mu.Unlock()
	switch {
	case !ok && (!known || wasOK):
		t.events.Add("warn", "%s", warning)
	case ok && known && !wasOK:
		t.events.Add("info", "%s", recovered)
	}
}

// PluginUnsupported records that the local plugin answered 404.
func (t *Tracker) PluginUnsupported(now time.Time) {
	t.setGate(&t.plugin, false, now, UnsupportedWarning, "")
}

// PluginSupported records that the local plugin answered.
func (t *Tracker) PluginSupported(now time.Time) {
	t.setGate(&t.plugin, true, now, "", "本机插件已支持消费上限共享")
}

// MasterUnsupported records that the master does not take spend reports.
func (t *Tracker) MasterUnsupported(now time.Time) {
	t.setGate(&t.master, false, now, MasterUnsupportedWarning, "")
}

// MasterSupported records that the master answered a spend report.
func (t *Tracker) MasterSupported(now time.Time) {
	t.setGate(&t.master, true, now, "", "主端已支持消费上限共享")
}

// Fail records a failed exchange.
func (t *Tracker) Fail(now time.Time, err error) {
	t.mu.Lock()
	t.st.LastError, t.st.LastErrorAt = err.Error(), now
	warn := t.warnedAt.IsZero() || now.Sub(t.warnedAt) >= t.WarnEvery
	if warn {
		t.warnedAt, t.warned = now, true
	}
	t.mu.Unlock()
	if warn {
		t.events.Add("warn", "消费上限共享失败：%v", err)
	}
}

// Done records a successful exchange.
func (t *Tracker) Done(now time.Time, local []syncapi.SpendUsage, remote []syncapi.SpendRemote, applied bool, ignored []string) {
	t.mu.Lock()
	recovered := t.warned
	t.warned = false
	t.st.LastOK, t.st.LastError, t.st.LastErrorAt = now, "", time.Time{}
	t.st.Local, t.st.Remote, t.st.Applied, t.st.Ignored = local, remote, applied, ignored
	t.mu.Unlock()
	if recovered {
		t.events.Add("info", "消费上限共享已恢复")
	}
}

// Status returns a copy for the page.
func (t *Tracker) Status() Status {
	t.mu.Lock()
	defer t.mu.Unlock()
	st := t.st
	st.Enabled = t.interval > 0
	st.Interval = t.interval.String()
	st.DryRun = t.dryRun
	st.Supported = t.plugin.value()
	st.MasterSupported = t.master.value()
	if st.Local == nil {
		st.Local = []syncapi.SpendUsage{}
	}
	if st.Remote == nil {
		st.Remote = []syncapi.SpendRemote{}
	}
	return st
}
