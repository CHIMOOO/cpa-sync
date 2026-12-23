package master

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/CHIMOOO/cpa-sync/internal/spend/spendtest"
	"github.com/CHIMOOO/cpa-sync/internal/syncapi"
)

// fakeKeyCPA holds CPA's key list and the plugin's per-key settings.
type fakeKeyCPA struct {
	keys       []string
	puts       int
	groupCalls int
	failGroups bool
	groups     map[string][]string
	labels     map[string]string
	plans      map[string]string
}

func (f *fakeKeyCPA) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Scope    string   `json:"scope"`
		Scopes   []string `json:"scopes"`
		GroupIDs []string `json:"group_ids"`
		Label    string   `json:"label"`
		PlanID   string   `json:"plan_id"`
	}
	reply := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	route := strings.TrimPrefix(r.URL.Path, "/v0/management")
	if r.Method == http.MethodPut && route == "/api-keys" {
		f.puts++
		_ = json.NewDecoder(r.Body).Decode(&f.keys)
		reply(map[string]any{})
		return
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	switch strings.TrimPrefix(route, "/plugins/"+spendtest.PluginID) {
	case "/api-keys":
		reply(map[string]any{"api-keys": f.keys})
	case "/keys":
		reply(map[string]any{"keys": []any{}})
	case "/groups":
		reply(map[string]any{"groups": []map[string]any{
			{"id": "g1", "name": "A", "routing_mode": "exclusive"},
			{"id": "g2", "name": "B", "routing_mode": "exclusive"},
			{"id": "g3", "name": "C", "routing_mode": "ordinary"},
		}})
	case "/plans":
		reply(map[string]any{"plans": []map[string]any{{"id": "p1", "name": "P"}}})
	case "/keys/sync":
		reply(map[string]any{})
	case "/keys/groups":
		f.groupCalls++
		if f.failGroups {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		for _, scope := range body.Scopes {
			f.groups[scope] = body.GroupIDs
		}
		reply(map[string]any{})
	case "/keys/label":
		f.labels[body.Scope] = body.Label
		reply(map[string]any{})
	case "/keys/bind":
		f.plans[body.Scope] = body.PlanID
		reply(map[string]any{})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

type batchResult struct {
	Created  []batchEntry `json:"created"`
	Skipped  []string     `json:"skipped"`
	Warnings []string     `json:"warnings"`
	Error    string       `json:"error"`
}

func postBatch(t *testing.T, f *fakeKeyCPA, body string) (int, batchResult) {
	t.Helper()
	f.groups, f.labels, f.plans = map[string][]string{}, map[string]string{}, map[string]string{}
	server := httptest.NewServer(f)
	defer server.Close()
	m := newMaster(t, t.TempDir(), server.URL, time.Hour)
	rec := httptest.NewRecorder()
	m.adminBatchKeys(rec, httptest.NewRequest(http.MethodPost, "/api/admin/keys/batch", strings.NewReader(body)))
	var result batchResult
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	return rec.Code, result
}

func TestBatchKeys(t *testing.T) {
	f := &fakeKeyCPA{keys: []string{"sk-existing"}}
	code, result := postBatch(t, f, `{"entries":[{"key":" sk-first-key ","label":"one"},{"key":"sk-existing","label":"no"},{"key":"sk-first-key"},{"label":"gen"}],"group_ids":["g1","g3"],"plan_id":"p1"}`)
	if code != http.StatusOK || len(result.Created) != 2 || len(result.Skipped) != 2 || len(result.Warnings) != 0 {
		t.Fatalf("HTTP %d %+v", code, result)
	}
	generated := result.Created[1].Key
	if !strings.HasPrefix(generated, "sk-") || !slices.Equal(f.keys, []string{"sk-existing", "sk-first-key", generated}) {
		t.Fatalf("CPA keys = %v", f.keys)
	}
	if f.puts != 1 || f.groupCalls != 1 {
		t.Fatalf("puts = %d, group calls = %d, want 1 each", f.puts, f.groupCalls)
	}
	for key, label := range map[string]string{"sk-first-key": "one", generated: "gen"} {
		scope := syncapi.CallerScope(key)
		if !slices.Equal(f.groups[scope], []string{"g1", "g3"}) || f.labels[scope] != label || f.plans[scope] != "p1" {
			t.Fatalf("%s: groups %v label %q plan %q", label, f.groups[scope], f.labels[scope], f.plans[scope])
		}
	}
	existing := syncapi.CallerScope("sk-existing")
	if f.groups[existing] != nil || f.labels[existing] != "" || f.plans[existing] != "" {
		t.Fatal("settings of an existing key were changed")
	}
}

func TestBatchKeysRejectsBeforeWriting(t *testing.T) {
	tooMany := `{"entries":[` + strings.TrimSuffix(strings.Repeat("{},", maxBatchKeys+1), ",") + `]}`
	for name, body := range map[string]string{
		"empty":            `{"entries":[]}`,
		"too many":         tooMany,
		"short key":        `{"entries":[{"key":"sk-good-key"},{"key":"short"}]}`,
		"unknown group":    `{"entries":[{}],"group_ids":["gone"]}`,
		"exclusive groups": `{"entries":[{}],"group_ids":["g1","g2"]}`,
		"unknown plan":     `{"entries":[{}],"plan_id":"gone"}`,
	} {
		f := &fakeKeyCPA{}
		if code, result := postBatch(t, f, body); code != http.StatusBadRequest || result.Error == "" || f.puts != 0 {
			t.Errorf("%s: HTTP %d %+v, puts = %d", name, code, result, f.puts)
		}
	}
}

func TestBatchKeysReportsGroupFailure(t *testing.T) {
	f := &fakeKeyCPA{failGroups: true}
	code, result := postBatch(t, f, `{"entries":[{}],"group_ids":["g3"]}`)
	if code != http.StatusOK || len(result.Created) != 1 || len(result.Warnings) != 1 || !strings.Contains(result.Warnings[0], "分组") {
		t.Fatalf("HTTP %d %+v", code, result)
	}
}
