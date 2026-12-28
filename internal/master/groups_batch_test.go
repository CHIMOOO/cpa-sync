package master

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/CHIMOOO/cpa-sync/internal/config"
	"github.com/CHIMOOO/cpa-sync/internal/follower"
	"github.com/CHIMOOO/cpa-sync/internal/spend/spendtest"
	"github.com/CHIMOOO/cpa-sync/internal/web"
)

const swapAccounts = `{"group_ids":["one","two"],"changes":[
	{"ref":"a","action":"clear"},{"ref":"connection-b","action":"allow"},
	{"ref":"c","action":"deny"},{"ref":"retired","action":"clear"}]}`

type testGroup struct {
	ID   string `json:"id"`
	Rule struct {
		Allow     []string `json:"credential_ids"`
		Deny      []string `json:"denied_credential_ids"`
		Models    []string `json:"models"`
		Providers []struct {
			Source   string `json:"source"`
			Provider string `json:"provider"`
		} `json:"credential_providers"`
		Extra int `json:"future_field"`
	} `json:"rule"`
}

type groupCPA struct {
	groups  []testGroup
	patches []string
	reject  string
	exports int
}

func groupMaster(t *testing.T) (*Master, *groupCPA) {
	t.Helper()
	c := &groupCPA{}
	if err := json.Unmarshal([]byte(`[
		{"id":"one","rule":{"credential_ids":["a","other","c"],"denied_credential_ids":["connection-b","x","retired"],
		  "models":["gpt-*"],"credential_providers":[{"source":"auth-files","provider":"codex"}],"future_field":7}},
		{"id":"two","rule":{"credential_ids":["retired","connection-b","other"],"denied_credential_ids":["a"]}},
		{"id":"three","rule":{"credential_ids":["a"]}}
	]`), &c.groups); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(c)
	t.Cleanup(server.Close)
	return newMaster(t, t.TempDir(), server.URL, time.Hour), c
}

func (c *groupCPA) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/v0/management")
	path = strings.TrimPrefix(path, "/plugins/"+spendtest.PluginID)
	switch r.Method + " " + path {
	case "GET /groups":
		web.JSON(w, 200, map[string]any{"groups": c.groups})
	case "GET /credentials":
		_, _ = w.Write([]byte(`{"credentials":[{"ref":"a"},{"ref":"b","connection_ref":"connection-b"},{"ref":"c"}]}`))
	case "PATCH /groups":
		var patch testGroup
		decoder := json.NewDecoder(r.Body)
		decoder.DisallowUnknownFields() // No scopes, route IDs, names or other group settings.
		if err := decoder.Decode(&patch); err != nil {
			web.Error(w, 400, err.Error())
			return
		}
		c.patches = append(c.patches, patch.ID)
		if patch.ID == c.reject {
			web.Error(w, 400, "Upstream credential no longer exists")
			return
		}
		for i, group := range c.groups {
			if group.ID == patch.ID {
				c.groups[i] = patch
			}
		}
		web.JSON(w, 200, map[string]any{"group": patch})
	case "GET /config.yaml":
		_, _ = w.Write([]byte("port: 8317\n"))
	case "GET /api-keys", "GET /plugins", "POST /keys/sync":
		_, _ = w.Write([]byte(`{}`))
	case "GET /sync/export":
		c.exports++
		web.JSON(w, 200, map[string]any{"billing": map[string]any{"groups": c.groups}})
	default:
		http.NotFound(w, r)
	}
}

type groupBatchResult struct {
	Updated int               `json:"updated"`
	Failed  map[string]string `json:"failed"`
	Warning string            `json:"warning"`
}

func postGroupBatch(t *testing.T, m *Master, body string, want int) groupBatchResult {
	t.Helper()
	rec := httptest.NewRecorder()
	m.adminBatchGroupAccounts(rec, httptest.NewRequest(http.MethodPost, "/api/admin/plugin/groups/batch", strings.NewReader(body)))
	if rec.Code != want {
		t.Fatalf("HTTP %d, want %d: %s", rec.Code, want, rec.Body.String())
	}
	var result groupBatchResult
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	return result
}

func TestBatchGroupAccounts(t *testing.T) {
	m, c := groupMaster(t)
	want := slices.Clone(c.groups)
	want[0].Rule.Allow, want[0].Rule.Deny = []string{"other", "connection-b"}, []string{"x", "c"}
	want[1].Rule.Allow, want[1].Rule.Deny = []string{"connection-b", "other"}, []string{"c"}
	result := postGroupBatch(t, m, swapAccounts, 200)
	if result.Updated != 2 || len(result.Failed) != 0 || result.Warning != "" || !reflect.DeepEqual(c.groups, want) {
		t.Fatalf("result = %+v, groups = %+v", result, c.groups)
	}
	if result = postGroupBatch(t, m, swapAccounts, 200); result.Updated != 0 ||
		!slices.Equal(c.patches, []string{"one", "two"}) || c.exports != 1 {
		t.Fatalf("retry = %+v, patches = %v, exports = %d", result, c.patches, c.exports)
	}
}

func TestBatchGroupAccountsPreflight(t *testing.T) {
	m, c := groupMaster(t)
	for _, body := range []string{
		`{}`, `{"group_ids":["one"],"changes":[]}`,
		strings.Replace(swapAccounts, `"two"`, `"one"`, 1),
		strings.Replace(swapAccounts, `"two"`, `"missing"`, 1),
		strings.Replace(swapAccounts, `"a"`, `"c"`, 1),
		strings.Replace(swapAccounts, `"allow"`, `"unknown"`, 1),
		strings.Replace(swapAccounts, `"connection-b"`, `"missing"`, 1),
	} {
		postGroupBatch(t, m, body, 400)
	}
	if len(c.patches) != 0 || c.exports != 0 {
		t.Fatalf("invalid batches wrote %v, exported %d times", c.patches, c.exports)
	}
}

func TestBatchGroupAccountsPartialFailure(t *testing.T) {
	m, c := groupMaster(t)
	c.reject = "one"
	result := postGroupBatch(t, m, swapAccounts, 200)
	if result.Updated != 1 || len(result.Failed) != 1 || !strings.Contains(result.Failed["one"], "不存在") ||
		c.exports != 1 || !slices.Contains(c.groups[0].Rule.Allow, "a") || slices.Contains(c.groups[1].Rule.Deny, "a") {
		t.Fatalf("partial batch = %+v, groups = %+v", result, c.groups)
	}
	c.reject = ""
	result = postGroupBatch(t, m, swapAccounts, 200)
	if result.Updated != 1 || !slices.Equal(c.patches, []string{"one", "two", "one"}) {
		t.Fatalf("retry = %+v, patches = %v", result, c.patches)
	}
}

func TestBatchRemovalReachesFollower(t *testing.T) {
	m, c := groupMaster(t)
	if _, err := m.Collect(context.Background(), "initial"); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(m.Handler(web.NewAuth(m.cfg.Password)))
	t.Cleanup(server.Close)
	imports := make(chan []testGroup, 3)
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/sync/import"):
			var doc struct{ Billing struct{ Groups []testGroup } }
			if err := json.NewDecoder(r.Body).Decode(&doc); err != nil {
				t.Error(err)
			}
			imports <- doc.Billing.Groups
			_, _ = w.Write([]byte(`{"applied":["billing"]}`))
		case strings.HasSuffix(r.URL.Path, "/sync/export"):
			_, _ = w.Write([]byte(`{"billing":{"groups":[]}}`))
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	t.Cleanup(local.Close)
	cfg := followerConfig(t, "intranet", server.URL, local.URL)
	cfg.SpendInterval, cfg.Follower.SyncCPAConfig = new(config.Duration), new(bool)
	f, err := follower.New(cfg, "test")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	t.Cleanup(func() { cancel(); wg.Wait() })
	run(ctx, &wg, f.Run)
	checkImport := func() {
		t.Helper()
		select {
		case got := <-imports:
			if !reflect.DeepEqual(got, c.groups) {
				t.Fatalf("follower got %+v, want %+v", got, c.groups)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("no plugin import on follower")
		}
	}
	checkImport()
	postGroupBatch(t, m, swapAccounts, 200)
	checkImport()
	postGroupBatch(t, m, `{"group_ids":["three"],"changes":[{"ref":"a","action":"clear"}]}`, 200)
	checkImport()
	if c.groups[2].Rule.Allow == nil || len(c.groups[2].Rule.Allow) != 0 {
		t.Fatal("clearing the last account must send an explicit empty list")
	}
}
