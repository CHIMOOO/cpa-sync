// Package syncapi defines what the master and followers exchange.
package syncapi

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"reflect"
	"sort"
	"strings"
	"time"
)

const (
	PathSnapshot = "/api/sync/snapshot"
	PathReport   = "/api/sync/report"
	PathSpend    = "/api/sync/spend"
)

// SpendUsage is one spend cap's cost on one relay in its current cycle, as
// the plugin's GET /account-spend-caps/usage reports it.
type SpendUsage struct {
	ID            string    `json:"id"`
	CycleStart    time.Time `json:"cycle_start"`
	LocalUSD      float64   `json:"local_usd"`
	LocalRequests int64     `json:"local_requests"`
}

// SpendReport is what a follower posts to PathSpend: its own plugin's usage.
// Supported is false when that plugin has no spend cap routes.
type SpendReport struct {
	Node      string       `json:"node"`
	At        time.Time    `json:"at"`
	Supported bool         `json:"supported"`
	Caps      []SpendUsage `json:"caps"`
}

// SpendRemote is the other relays' spend for one cap and cycle, in the shape
// of the plugin's PUT /account-spend-caps/remote.
type SpendRemote struct {
	ID         string    `json:"id"`
	CycleStart time.Time `json:"cycle_start"`
	RemoteUSD  float64   `json:"remote_usd"`
	AsOf       time.Time `json:"as_of"`
}

// SpendReply is the master's sealed answer to a SpendReport.
type SpendReply struct {
	At   time.Time     `json:"at"`
	Caps []SpendRemote `json:"caps"`
}

// Snapshot is one revision of the master's configuration.
type Snapshot struct {
	Revision  int64     `json:"revision"`
	CreatedAt time.Time `json:"created_at"`
	Master    string    `json:"master"`
	// CPAConfig is the master's config.yaml without its node-local settings.
	CPAConfig  string `json:"cpa_config"`
	ConfigHash string `json:"config_hash"`
	// Plugin is the plugin's /sync/export document; empty when unavailable.
	Plugin        json.RawMessage `json:"plugin,omitempty"`
	PluginHash    string          `json:"plugin_hash,omitempty"`
	PluginVersion string          `json:"plugin_version,omitempty"`
	PluginNote    string          `json:"plugin_note,omitempty"`
	APIKeyCount   int             `json:"api_key_count"`
	Changes       Changes         `json:"changes"`
}

// Changes describes how a revision differs from the one before it.
type Changes struct {
	First          bool     `json:"first,omitempty"`
	ConfigPaths    []string `json:"config_paths,omitempty"`
	PluginSections []string `json:"plugin_sections,omitempty"`
	KeysAdded      []string `json:"keys_added,omitempty"`
	KeysRemoved    []string `json:"keys_removed,omitempty"`
}

// Summary is a snapshot without its content, for lists.
type Summary struct {
	Revision      int64     `json:"revision"`
	CreatedAt     time.Time `json:"created_at"`
	APIKeyCount   int       `json:"api_key_count"`
	PluginVersion string    `json:"plugin_version,omitempty"`
	PluginNote    string    `json:"plugin_note,omitempty"`
	Changes       Changes   `json:"changes"`
}

func (s *Snapshot) Summary() Summary {
	return Summary{Revision: s.Revision, CreatedAt: s.CreatedAt, APIKeyCount: s.APIKeyCount,
		PluginVersion: s.PluginVersion, PluginNote: s.PluginNote, Changes: s.Changes}
}

// Report is what a follower tells the master after each attempt.
type Report struct {
	Node            string    `json:"node"`
	SyncVersion     string    `json:"sync_version"`
	AppliedRevision int64     `json:"applied_revision"`
	SeenRevision    int64     `json:"seen_revision"`
	Status          string    `json:"status"`
	Message         string    `json:"message,omitempty"`
	Warnings        []string  `json:"warnings,omitempty"`
	ConfigChanged   bool      `json:"config_changed,omitempty"`
	PluginApplied   []string  `json:"plugin_applied,omitempty"`
	PluginVersion   string    `json:"plugin_version,omitempty"`
	DryRun          bool      `json:"dry_run,omitempty"`
	AttemptAt       time.Time `json:"attempt_at"`
	AppliedAt       time.Time `json:"applied_at,omitzero"`
}

const (
	StatusOK      = "ok"
	StatusError   = "error"
	StatusDryRun  = "dry_run"
	StatusWaiting = "waiting"
)

// FollowerStatus is the master's record of one follower.
type FollowerStatus struct {
	Report
	RemoteAddr string    `json:"remote_addr"`
	LastSeen   time.Time `json:"last_seen"`
	Removed    bool      `json:"removed,omitempty"`
}

// PluginSections splits a plugin document into its sections, leaving out the
// format marker and the plugin version, which are not configuration.
func PluginSections(document json.RawMessage) (map[string]json.RawMessage, error) {
	sections := map[string]json.RawMessage{}
	if len(document) == 0 {
		return sections, nil
	}
	if err := json.Unmarshal(document, &sections); err != nil {
		return nil, err
	}
	delete(sections, "format")
	delete(sections, "plugin_version")
	return sections, nil
}

// FilterPlugin keeps only the named sections; an empty list keeps everything.
func FilterPlugin(document json.RawMessage, keep []string) (json.RawMessage, error) {
	if len(document) == 0 {
		return nil, nil
	}
	var all map[string]json.RawMessage
	if err := json.Unmarshal(document, &all); err != nil {
		return nil, err
	}
	if len(keep) == 0 {
		return document, nil
	}
	wanted := map[string]bool{"format": true, "plugin_version": true}
	for _, name := range keep {
		wanted[strings.TrimSpace(name)] = true
	}
	for name := range all {
		if !wanted[name] {
			delete(all, name)
		}
	}
	return json.Marshal(all)
}

// PluginHash digests the configuration sections of a plugin document.
func PluginHash(document json.RawMessage) (string, error) {
	sections, err := PluginSections(document)
	if err != nil {
		return "", err
	}
	if len(sections) == 0 {
		return "", nil
	}
	canonical := map[string]any{}
	for name, raw := range sections {
		var value any
		if err := json.Unmarshal(raw, &value); err != nil {
			return "", err
		}
		canonical[name] = value
	}
	raw, err := json.Marshal(canonical)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// ChangedSections lists plugin sections whose content differs.
func ChangedSections(before, after json.RawMessage) []string {
	a, errA := PluginSections(before)
	b, errB := PluginSections(after)
	if errA != nil || errB != nil {
		return []string{"(unreadable)"}
	}
	names := map[string]struct{}{}
	for name := range a {
		names[name] = struct{}{}
	}
	for name := range b {
		names[name] = struct{}{}
	}
	var changed []string
	for name := range names {
		var va, vb any
		_ = json.Unmarshal(a[name], &va)
		_ = json.Unmarshal(b[name], &vb)
		if !reflect.DeepEqual(va, vb) {
			changed = append(changed, name)
		}
	}
	sort.Strings(changed)
	return changed
}

// PreviewKey masks a key the way the plugin does: a few characters from each
// end, never more than a quarter of the key from either side.
func PreviewKey(key string) string {
	characters := []rune(strings.TrimSpace(key))
	if len(characters) < 4 {
		return strings.Repeat("*", len(characters))
	}
	edge := min(8, len(characters)/4)
	return string(characters[:edge]) + "…" + string(characters[len(characters)-edge:])
}

// CallerScope is the plugin's identifier for a client API key.
func CallerScope(key string) string {
	key = strings.TrimSpace(key)
	if key == "" {
		return ""
	}
	sum := sha256.Sum256([]byte("cli-proxy-api:caller-scope:v1\x00" + key))
	return hex.EncodeToString(sum[:])
}

// KeyDiff returns the masked previews of keys added and removed.
func KeyDiff(before, after []string) (added, removed []string) {
	old := map[string]bool{}
	for _, key := range before {
		old[key] = true
	}
	now := map[string]bool{}
	for _, key := range after {
		now[key] = true
		if !old[key] {
			added = append(added, PreviewKey(key))
		}
	}
	for _, key := range before {
		if !now[key] {
			removed = append(removed, PreviewKey(key))
		}
	}
	return added, removed
}
