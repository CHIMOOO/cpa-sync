// Package state keeps cpa-sync's files under its data directory. Every file
// may contain API keys or upstream credentials, so all of them are private.
package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/CHIMOOO/cpa-sync/internal/syncapi"
)

// WriteFile writes data atomically with owner-only permissions.
func WriteFile(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if err := tmp.Chmod(0o600); err != nil && !errors.Is(err, os.ErrPermission) {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(name, path)
}

func WriteJSON(path string, value any) error {
	raw, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	return WriteFile(path, raw)
}

// ReadJSON fills value from path; a missing file leaves value untouched.
func ReadJSON(path string, value any) error {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, value)
}

// Revisions stores the master's snapshots, one file per revision.
type Revisions struct {
	dir  string
	keep int
	mu   sync.Mutex
}

func NewRevisions(dataDir string, keep int) *Revisions {
	return &Revisions{dir: filepath.Join(dataDir, "revisions"), keep: keep}
}

func (r *Revisions) file(revision int64) string {
	return filepath.Join(r.dir, fmt.Sprintf("%010d.json", revision))
}

func (r *Revisions) Save(snapshot *syncapi.Snapshot) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := WriteJSON(r.file(snapshot.Revision), snapshot); err != nil {
		return err
	}
	revisions, err := r.listLocked()
	if err != nil {
		return err
	}
	for len(revisions) > r.keep && r.keep > 0 {
		_ = os.Remove(r.file(revisions[0]))
		revisions = revisions[1:]
	}
	return nil
}

func (r *Revisions) Load(revision int64) (*syncapi.Snapshot, error) {
	var snapshot syncapi.Snapshot
	raw, err := os.ReadFile(r.file(revision))
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, &snapshot); err != nil {
		return nil, err
	}
	return &snapshot, nil
}

func (r *Revisions) Latest() (*syncapi.Snapshot, error) {
	r.mu.Lock()
	revisions, err := r.listLocked()
	r.mu.Unlock()
	if err != nil || len(revisions) == 0 {
		return nil, err
	}
	return r.Load(revisions[len(revisions)-1])
}

// Summaries lists the newest revisions first.
func (r *Revisions) Summaries(limit int) []syncapi.Summary {
	r.mu.Lock()
	revisions, _ := r.listLocked()
	r.mu.Unlock()
	var out []syncapi.Summary
	for i := len(revisions) - 1; i >= 0 && len(out) < limit; i-- {
		if snapshot, err := r.Load(revisions[i]); err == nil {
			out = append(out, snapshot.Summary())
		}
	}
	return out
}

func (r *Revisions) listLocked() ([]int64, error) {
	entries, err := os.ReadDir(r.dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var revisions []int64
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".json") {
			continue
		}
		if value, err := strconv.ParseInt(strings.TrimSuffix(name, ".json"), 10, 64); err == nil {
			revisions = append(revisions, value)
		}
	}
	sort.Slice(revisions, func(i, j int) bool { return revisions[i] < revisions[j] })
	return revisions, nil
}

// Backups keeps the follower's copies of what it replaced.
type Backups struct {
	dir  string
	keep int
}

func NewBackups(dataDir string, keep int) *Backups {
	return &Backups{dir: filepath.Join(dataDir, "backups"), keep: keep}
}

func (b *Backups) Save(kind, ext string, data []byte, at time.Time) (string, error) {
	name := fmt.Sprintf("%s-%s.%s", at.UTC().Format("20060102T150405.000Z"), kind, ext)
	path := filepath.Join(b.dir, name)
	if err := WriteFile(path, data); err != nil {
		return "", err
	}
	b.prune(kind)
	return path, nil
}

func (b *Backups) prune(kind string) {
	entries, err := os.ReadDir(b.dir)
	if err != nil {
		return
	}
	var names []string
	for _, entry := range entries {
		if strings.Contains(entry.Name(), "-"+kind+".") {
			names = append(names, entry.Name())
		}
	}
	sort.Strings(names)
	for len(names) > b.keep && b.keep > 0 {
		_ = os.Remove(filepath.Join(b.dir, names[0]))
		names = names[1:]
	}
}

// List returns backup file names, newest first.
func (b *Backups) List() []string {
	entries, err := os.ReadDir(b.dir)
	if err != nil {
		return nil
	}
	var names []string
	for _, entry := range entries {
		if !entry.IsDir() && !strings.HasPrefix(entry.Name(), ".") {
			names = append(names, entry.Name())
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(names)))
	return names
}

// Events is a small rolling log shown on the web page.
type Events struct {
	path  string
	limit int
	mu    sync.Mutex
	items []Event
}

type Event struct {
	At      time.Time `json:"at"`
	Level   string    `json:"level"`
	Message string    `json:"message"`
}

func NewEvents(dataDir string, limit int) *Events {
	e := &Events{path: filepath.Join(dataDir, "events.json"), limit: limit}
	_ = ReadJSON(e.path, &e.items)
	return e
}

func (e *Events) Add(level, format string, args ...any) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.items = append(e.items, Event{At: time.Now(), Level: level, Message: fmt.Sprintf(format, args...)})
	if len(e.items) > e.limit {
		e.items = e.items[len(e.items)-e.limit:]
	}
	_ = WriteJSON(e.path, e.items)
}

// Recent returns events newest first.
func (e *Events) Recent(limit int) []Event {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]Event, 0, min(limit, len(e.items)))
	for i := len(e.items) - 1; i >= 0 && len(out) < limit; i-- {
		out = append(out, e.items[i])
	}
	return out
}
