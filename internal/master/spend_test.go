package master

import (
	"bytes"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/CHIMOOO/cpa-sync/internal/config"
	"github.com/CHIMOOO/cpa-sync/internal/secure"
	"github.com/CHIMOOO/cpa-sync/internal/spend/spendtest"
	"github.com/CHIMOOO/cpa-sync/internal/syncapi"
)

const testSecret = "a-shared-secret-long-enough-for-tests"

var cycle = time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)

func testConfig(t *testing.T, dataDir, cpaURL string, every time.Duration) *config.Config {
	t.Helper()
	interval := config.Duration(every)
	return &config.Config{
		Mode: config.ModeMaster, NodeName: "us", Listen: ":0", DataDir: dataDir,
		AdminPassword: "admin-password", SyncSecret: testSecret, SpendInterval: &interval,
		CPA:    config.CPA{BaseURL: cpaURL, ManagementKey: spendtest.Key, PluginID: spendtest.PluginID, Timeout: config.Duration(5 * time.Second)},
		Master: config.Master{CollectInterval: config.Duration(time.Hour), KeepRevisions: 10},
	}
}

func newMaster(t *testing.T, dataDir, cpaURL string, every time.Duration) *Master {
	t.Helper()
	m, err := New(testConfig(t, dataDir, cpaURL, every), "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func usage(id string, usd float64) syncapi.SpendUsage {
	return syncapi.SpendUsage{ID: id, CycleStart: cycle, LocalUSD: usd, LocalRequests: 3}
}

// signedSpend builds a follower's spend request signed with keys.
func signedSpend(t *testing.T, keys secure.Keys, node string, ts time.Time, body []byte) *http.Request {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, syncapi.PathSpend, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(secure.HeaderNode, node)
	req.Header.Set(secure.HeaderTimestamp, strconv.FormatInt(ts.Unix(), 10))
	req.Header.Set(secure.HeaderSignature, keys.Sign(http.MethodPost, syncapi.PathSpend, node, ts.Unix(), body))
	return req
}

func reportBody(t *testing.T, node string, caps ...syncapi.SpendUsage) []byte {
	t.Helper()
	raw, err := json.Marshal(syncapi.SpendReport{Node: node, At: time.Now().UTC().Truncate(time.Second), Supported: true, Caps: caps})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func openReply(t *testing.T, keys secure.Keys, rec *httptest.ResponseRecorder) syncapi.SpendReply {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	if json.Valid(rec.Body.Bytes()) {
		t.Fatalf("reply is plain JSON, not sealed: %s", rec.Body.String())
	}
	plain, err := keys.Open(rec.Body.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	var reply syncapi.SpendReply
	if err := json.Unmarshal(plain, &reply); err != nil {
		t.Fatal(err)
	}
	return reply
}

func TestReceiveSpendRejectsUnsignedAndBadRequests(t *testing.T) {
	m := newMaster(t, t.TempDir(), "http://127.0.0.1:1", 10*time.Second)
	keys, _ := secure.Derive(testSecret)
	other, _ := secure.Derive("another-secret-that-is-long-enough")
	body := reportBody(t, "intranet", usage("cap_a", 1))
	now := time.Now()

	cases := map[string]struct {
		req  *http.Request
		want int
	}{
		"unsigned":      {httptest.NewRequest(http.MethodPost, syncapi.PathSpend, bytes.NewReader(body)), http.StatusUnauthorized},
		"wrong secret":  {signedSpend(t, other, "intranet", now, body), http.StatusUnauthorized},
		"stale":         {signedSpend(t, keys, "intranet", now.Add(-10*time.Minute), body), http.StatusUnauthorized},
		"GET":           {httptest.NewRequest(http.MethodGet, syncapi.PathSpend, nil), http.StatusMethodNotAllowed},
		"node mismatch": {signedSpend(t, keys, "office", now, body), http.StatusBadRequest},
		"negative":      {signedSpend(t, keys, "intranet", now, reportBody(t, "intranet", usage("cap_a", -1))), http.StatusBadRequest},
		"bad node":      {signedSpend(t, keys, "intra\x7fnet", now, reportBody(t, "", usage("cap_a", 1))), http.StatusBadRequest},
		"too large":     {signedSpend(t, keys, "intranet", now, append(body, bytes.Repeat([]byte(" "), maxSpendBody)...)), http.StatusRequestEntityTooLarge},
	}
	// A body changed after signing.
	tampered := signedSpend(t, keys, "intranet", now, body)
	tampered.Body = httptest.NewRequest(http.MethodPost, syncapi.PathSpend, bytes.NewReader(reportBody(t, "intranet", usage("cap_a", 0)))).Body
	cases["tampered"] = struct {
		req  *http.Request
		want int
	}{tampered, http.StatusUnauthorized}
	// Infinity cannot be written in JSON, but a huge number must not pass either.
	huge := []byte(`{"node":"intranet","supported":true,"caps":[{"id":"cap_a","cycle_start":"2026-12-01T08:00:00Z","local_usd":1e999}]}`)
	cases["overflow"] = struct {
		req  *http.Request
		want int
	}{signedSpend(t, keys, "intranet", now, huge), http.StatusBadRequest}

	for name, c := range cases {
		rec := httptest.NewRecorder()
		m.receiveSpend(rec, c.req)
		if rec.Code != c.want {
			t.Errorf("%s: status %d, want %d (%s)", name, rec.Code, c.want, rec.Body.String())
		}
	}
	if got := m.spendBook.Summary(); len(got.Nodes) != 0 {
		t.Fatalf("rejected requests were recorded: %+v", got.Nodes)
	}
}

func TestReceiveSpendSealedRoundTrip(t *testing.T) {
	dataDir := t.TempDir()
	m := newMaster(t, dataDir, "http://127.0.0.1:1", 10*time.Second)
	at := time.Now().UTC().Truncate(time.Second)
	m.spendBook.SetSelf("us", at.Add(-20*time.Second), []syncapi.SpendUsage{usage("cap_a", 1.25)})
	keys, _ := secure.Derive(testSecret)

	rec := httptest.NewRecorder()
	m.receiveSpend(rec, signedSpend(t, keys, "office", time.Now(), reportBody(t, "office", usage("cap_a", 0.5))))
	reply := openReply(t, keys, rec)
	if len(reply.Caps) != 1 || reply.Caps[0].RemoteUSD != 1.25 || !reply.Caps[0].AsOf.Equal(at.Add(-20*time.Second)) {
		t.Fatalf("office reply = %+v", reply)
	}

	rec = httptest.NewRecorder()
	m.receiveSpend(rec, signedSpend(t, keys, "intranet", time.Now(), reportBody(t, "intranet", usage("cap_a", 2), usage("cap_b", 1))))
	reply = openReply(t, keys, rec)
	if len(reply.Caps) != 2 {
		t.Fatalf("intranet reply = %+v", reply)
	}
	for _, c := range reply.Caps {
		want := map[string]float64{"cap_a": 1.75, "cap_b": 0}[c.ID]
		if math.Abs(c.RemoteUSD-want) > 1e-9 || !c.CycleStart.Equal(cycle) {
			t.Fatalf("intranet %s = %+v, want %v", c.ID, c, want)
		}
	}
	if _, err := (secure.Keys{}).Open(rec.Body.Bytes()); err == nil {
		t.Fatal("reply opened without the shared keys")
	}

	// The reports survive a restart, and forgetting a follower drops its spend.
	restarted := newMaster(t, dataDir, "http://127.0.0.1:1", 10*time.Second)
	if r := restarted.spendBook.RemoteForSelf([]syncapi.SpendUsage{usage("cap_a", 0)}, at); math.Abs(r[0].RemoteUSD-2.5) > 1e-9 {
		t.Fatalf("after restart master remote = %+v, want 0.5 + 2", r)
	}
	forget := httptest.NewRequest(http.MethodPost, "/api/admin/followers/forget", strings.NewReader(`{"node":"intranet"}`))
	restarted.adminForgetFollower(httptest.NewRecorder(), forget)
	again := newMaster(t, dataDir, "http://127.0.0.1:1", 10*time.Second)
	if r := again.spendBook.RemoteForSelf([]syncapi.SpendUsage{usage("cap_a", 0)}, at); math.Abs(r[0].RemoteUSD-0.5) > 1e-9 {
		t.Fatalf("after forgetting intranet master remote = %+v, want 0.5", r)
	}
}

func TestReceiveSpendWhenDisabled(t *testing.T) {
	m := newMaster(t, t.TempDir(), "http://127.0.0.1:1", 0)
	keys, _ := secure.Derive(testSecret)
	rec := httptest.NewRecorder()
	m.receiveSpend(rec, signedSpend(t, keys, "intranet", time.Now(), reportBody(t, "intranet", usage("cap_a", 1))))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status %d, want 404 while spend_interval is 0", rec.Code)
	}
}
