// Package spendtest provides a fake CPA that serves the plugin's spend cap
// usage and remote routes, for tests.
package spendtest

import (
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/CHIMOOO/cpa-sync/internal/syncapi"
)

const (
	Key      = "management-key"
	PluginID = "cpa-team-manager"
	prefix   = "/v0/management/plugins/" + PluginID
)

// Plugin is one relay's CPA with an in-memory spend cap plugin.
type Plugin struct {
	URL string

	mu      sync.Mutex
	missing bool
	usage   []syncapi.SpendUsage
	remote  []syncapi.SpendRemote
	gets    int
	puts    int
}

// New starts a fake CPA; missing makes every plugin route answer 404 like a
// plugin older than spend caps.
func New(t *testing.T, missing bool) *Plugin {
	t.Helper()
	p := &Plugin{missing: missing}
	server := httptest.NewServer(http.HandlerFunc(p.serve))
	t.Cleanup(server.Close)
	p.URL = server.URL
	return p
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func (p *Plugin) serve(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer "+Key {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid management key"})
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	route := strings.TrimPrefix(r.URL.Path, prefix)
	if route == "/account-spend-caps/usage" {
		p.gets++
	}
	if p.missing || route == r.URL.Path {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "Management route not found"})
		return
	}
	switch {
	case route == "/account-spend-caps/usage" && r.Method == http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]any{"node_time": time.Now().UTC().Truncate(time.Second), "caps": p.usage})
	case route == "/account-spend-caps/remote" && r.Method == http.MethodPut:
		var body struct {
			Caps []syncapi.SpendRemote `json:"caps"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		ignored := []string{}
		applied := 0
		for _, c := range body.Caps {
			if math.IsNaN(c.RemoteUSD) || math.IsInf(c.RemoteUSD, 0) || c.RemoteUSD < 0 {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "remote_usd must be finite and >= 0"})
				return
			}
			if p.known(c.ID, c.CycleStart) {
				applied++
			} else {
				ignored = append(ignored, c.ID)
			}
		}
		p.puts++
		p.remote = body.Caps
		writeJSON(w, http.StatusOK, map[string]any{"applied": applied, "ignored": ignored})
	default:
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "Management route not found"})
	}
}

func (p *Plugin) known(id string, start time.Time) bool {
	for _, c := range p.usage {
		if c.ID == id && c.CycleStart.Equal(start) {
			return true
		}
	}
	return false
}

// SetUsage replaces what GET usage returns.
func (p *Plugin) SetUsage(caps ...syncapi.SpendUsage) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.usage = caps
}

// Remote returns the last PUT remote body and how many PUTs arrived.
func (p *Plugin) Remote() ([]syncapi.SpendRemote, int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]syncapi.SpendRemote(nil), p.remote...), p.puts
}

// Gets is how many times usage was asked for, answered or not.
func (p *Plugin) Gets() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.gets
}

// RemoteUSD is the last remote value given for one cap and cycle, and
// whether there was one.
func (p *Plugin) RemoteUSD(id string, start time.Time) (float64, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range p.remote {
		if c.ID == id && c.CycleStart.Equal(start) {
			return c.RemoteUSD, true
		}
	}
	return 0, false
}
