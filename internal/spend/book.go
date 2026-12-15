package spend

import (
	"sort"
	"sync"
	"time"

	"github.com/CHIMOOO/cpa-sync/internal/state"
	"github.com/CHIMOOO/cpa-sync/internal/syncapi"
)

// saveEvery bounds how long a report that only refreshed its timestamps waits
// before it is written to disk; changed numbers are written at once.
const saveEvery = time.Minute

// Entry is one relay's latest spend report as the master keeps it.
type Entry struct {
	syncapi.SpendReport
	// Seen is when the master last heard from the relay, also when the relay
	// had no numbers to give.
	Seen time.Time `json:"seen"`
}

type bookFile struct {
	Self      *Entry            `json:"self,omitempty"`
	Followers map[string]*Entry `json:"followers"`
}

// Book is the master's record of every relay's latest spend, kept in
// <data_dir>/spend.json so a restart does not forget what other relays spent.
// The master's own entry is kept apart from the followers', so a follower
// that happens to share the master's node name cannot replace it.
type Book struct {
	path string

	mu      sync.Mutex
	data    bookFile
	savedAt time.Time
}

// OpenBook loads path; a missing or unreadable file starts an empty book.
func OpenBook(path string) *Book {
	b := &Book{path: path}
	if err := state.ReadJSON(path, &b.data); err != nil {
		b.data = bookFile{}
	}
	if b.data.Followers == nil {
		b.data.Followers = map[string]*Entry{}
	}
	return b
}

func (b *Book) saveLocked(force bool, now time.Time) {
	if !force && now.Sub(b.savedAt) < saveEvery {
		return
	}
	if err := state.WriteJSON(b.path, b.data); err == nil {
		b.savedAt = now
	}
}

// SetSelf records the master's own usage.
func (b *Book) SetSelf(node string, at time.Time, caps []syncapi.SpendUsage) {
	b.mu.Lock()
	defer b.mu.Unlock()
	changed := b.data.Self == nil || !sameUsage(b.data.Self.Caps, caps) || b.data.Self.Node != node
	b.data.Self = &Entry{SpendReport: syncapi.SpendReport{Node: node, At: at, Supported: true, Caps: caps}, Seen: at}
	b.saveLocked(changed, at)
}

// Report records a follower's report. A report from a relay whose plugin has
// no spend caps keeps the numbers that relay gave before.
func (b *Book) Report(report syncapi.SpendReport, now time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	previous := b.data.Followers[report.Node]
	entry := &Entry{SpendReport: report, Seen: now}
	if entry.Caps == nil {
		entry.Caps = []syncapi.SpendUsage{}
	}
	if !report.Supported && previous != nil {
		entry.At, entry.Caps = previous.At, previous.Caps
	}
	changed := previous == nil || previous.Supported != entry.Supported || !sameUsage(previous.Caps, entry.Caps)
	b.data.Followers[report.Node] = entry
	b.saveLocked(changed, now)
}

// Forget removes a follower and its spend.
func (b *Book) Forget(node string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.data.Followers[node]; !ok {
		return
	}
	delete(b.data.Followers, node)
	b.saveLocked(true, time.Now())
}

// RemoteForSelf sums every follower's spend for the master's own caps.
func (b *Book) RemoteForSelf(caps []syncapi.SpendUsage, now time.Time) []syncapi.SpendRemote {
	b.mu.Lock()
	others := make([]syncapi.SpendReport, 0, len(b.data.Followers))
	for _, entry := range b.data.Followers {
		others = append(others, entry.SpendReport)
	}
	b.mu.Unlock()
	return Remote(caps, others, now)
}

// RemoteFor sums the master's and every other follower's spend for one
// follower's caps.
func (b *Book) RemoteFor(node string, caps []syncapi.SpendUsage, now time.Time) []syncapi.SpendRemote {
	b.mu.Lock()
	others := make([]syncapi.SpendReport, 0, len(b.data.Followers))
	if b.data.Self != nil {
		others = append(others, b.data.Self.SpendReport)
	}
	for name, entry := range b.data.Followers {
		if name != node {
			others = append(others, entry.SpendReport)
		}
	}
	b.mu.Unlock()
	return Remote(caps, others, now)
}

// NodeSummary is one relay in the page's overview.
type NodeSummary struct {
	Node      string    `json:"node"`
	Self      bool      `json:"self,omitempty"`
	Supported bool      `json:"supported"`
	At        time.Time `json:"at,omitzero"`
	Seen      time.Time `json:"seen,omitzero"`
}

// CapNode is one relay's spend on one cap.
type CapNode struct {
	Node          string    `json:"node"`
	Self          bool      `json:"self,omitempty"`
	LocalUSD      float64   `json:"local_usd"`
	LocalRequests int64     `json:"local_requests"`
	CycleStart    time.Time `json:"cycle_start"`
	At            time.Time `json:"at"`
	// Counted is false for a relay whose last report is from an older cycle.
	Counted bool `json:"counted"`
}

// CapSummary adds up one cap across relays for its newest cycle.
type CapSummary struct {
	CycleStart    time.Time `json:"cycle_start"`
	TotalUSD      float64   `json:"total_usd"`
	TotalRequests int64     `json:"total_requests"`
	Nodes         []CapNode `json:"nodes"`
}

// Summary is the book as the master's page shows it.
type Summary struct {
	Caps  map[string]*CapSummary `json:"caps"`
	Nodes []NodeSummary          `json:"nodes"`
}

// Summary lists the master first and then the followers by name.
func (b *Book) Summary() Summary {
	b.mu.Lock()
	var entries []Entry
	if b.data.Self != nil {
		entries = append(entries, *b.data.Self)
	}
	followers := make([]Entry, 0, len(b.data.Followers))
	for _, entry := range b.data.Followers {
		followers = append(followers, *entry)
	}
	b.mu.Unlock()
	sort.Slice(followers, func(i, j int) bool { return followers[i].Node < followers[j].Node })
	selfCount := len(entries)
	entries = append(entries, followers...)

	summary := Summary{Caps: map[string]*CapSummary{}, Nodes: make([]NodeSummary, 0, len(entries))}
	for i, entry := range entries {
		self := i < selfCount
		summary.Nodes = append(summary.Nodes, NodeSummary{Node: entry.Node, Self: self, Supported: entry.Supported, At: entry.At, Seen: entry.Seen})
		for _, c := range entry.Caps {
			capSummary := summary.Caps[c.ID]
			if capSummary == nil {
				capSummary = &CapSummary{Nodes: []CapNode{}}
				summary.Caps[c.ID] = capSummary
			}
			if c.CycleStart.After(capSummary.CycleStart) {
				capSummary.CycleStart = c.CycleStart
			}
			capSummary.Nodes = append(capSummary.Nodes, CapNode{Node: entry.Node, Self: self, LocalUSD: c.LocalUSD,
				LocalRequests: c.LocalRequests, CycleStart: c.CycleStart, At: entry.At})
		}
	}
	for _, capSummary := range summary.Caps {
		for i := range capSummary.Nodes {
			node := &capSummary.Nodes[i]
			if node.CycleStart.Equal(capSummary.CycleStart) {
				node.Counted = true
				capSummary.TotalUSD += node.LocalUSD
				capSummary.TotalRequests += node.LocalRequests
			}
		}
	}
	return summary
}
