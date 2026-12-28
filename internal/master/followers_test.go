package master

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/CHIMOOO/cpa-sync/internal/secure"
	"github.com/CHIMOOO/cpa-sync/internal/syncapi"
	"github.com/CHIMOOO/cpa-sync/internal/web"
)

func followerRequest(m *Master, node, method, path string, body []byte) *http.Request {
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	ts := time.Now().Unix()
	req.Header.Set(secure.HeaderNode, node)
	req.Header.Set(secure.HeaderTimestamp, strconv.FormatInt(ts, 10))
	req.Header.Set(secure.HeaderSignature, m.keys.Sign(method, path, node, ts, body))
	return req
}

func changeIntranet(t *testing.T, handler http.HandlerFunc, want int) {
	t.Helper()
	rec := httptest.NewRecorder()
	handler(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"node":"intranet"}`)))
	if rec.Code != want {
		t.Fatalf("HTTP %d, want %d: %s", rec.Code, want, rec.Body.String())
	}
}

func TestRemoveAndRestoreFollower(t *testing.T) {
	dir := t.TempDir()
	start := func() *Master { return newMaster(t, dir, "http://127.0.0.1:1", time.Minute) }
	m := start()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req := followerRequest(m, "intranet", "GET", syncapi.PathSnapshot+"?wait=60", nil)
	done := make(chan int, 1)
	go func() {
		rec := httptest.NewRecorder()
		m.serveSnapshot(rec, req.WithContext(ctx))
		done <- rec.Code
	}()
	eventually(t, "waiting poll", func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.followers["intranet"] != nil
	})
	changeIntranet(t, m.adminForgetFollower, 200)
	select {
	case code := <-done:
		if code != http.StatusForbidden {
			t.Fatalf("pending poll: HTTP %d", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("removal did not interrupt pending poll")
	}

	snapshot := &syncapi.Snapshot{Revision: 1}
	if err := m.revisions.Save(snapshot); err != nil {
		t.Fatal(err)
	}
	spendBody := reportBody(t, "intranet", usage("cap_a", 2))
	check := func(m *Master, want int) {
		t.Helper()
		handler := m.Handler(web.NewAuth(m.cfg.Password))
		for _, request := range []*http.Request{
			followerRequest(m, "intranet", "GET", syncapi.PathSnapshot, nil),
			followerRequest(m, "intranet", "POST", syncapi.PathReport, []byte(`{"status":"ok"}`)),
			followerRequest(m, "intranet", "POST", syncapi.PathSpend, spendBody),
		} {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, request)
			if rec.Code != want {
				t.Errorf("%s: HTTP %d, want %d", request.URL, rec.Code, want)
			}
		}
	}
	restarted := start()
	check(restarted, http.StatusForbidden)
	rec := httptest.NewRecorder()
	restarted.receiveReport(rec, followerRequest(restarted, "office", "POST", syncapi.PathReport, []byte(`{"status":"ok"}`)))
	if rec.Code != 200 || len(restarted.spendBook.Summary().Nodes) != 0 {
		t.Fatal("another node was denied or the removed node's spend was accepted")
	}
	rec = httptest.NewRecorder()
	restarted.adminStatus(rec, httptest.NewRequest("GET", "/api/admin/status", nil))
	var status struct {
		Followers []followerRow
		Removed   []string `json:"removed_followers"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil || len(status.Followers) != 1 ||
		status.Followers[0].Node != "office" || !slices.Equal(status.Removed, []string{"intranet"}) {
		t.Fatalf("status = %+v, err = %v", status, err)
	}
	changeIntranet(t, restarted.adminRestoreFollower, 200)
	restored := start()
	check(restored, http.StatusOK)
	if len(restored.spendBook.Summary().Nodes) != 1 || restored.followers["intranet"].Status != "ok" {
		t.Fatal("restored node did not resume reporting")
	}
}

func TestFollowerRemovalWriteFailure(t *testing.T) {
	m := newMaster(t, t.TempDir(), "http://127.0.0.1:1", time.Minute)
	if err := os.Mkdir(m.followersPath(), 0o700); err != nil {
		t.Fatal(err)
	}
	changeIntranet(t, m.adminForgetFollower, http.StatusInternalServerError)
	if m.followers["intranet"] != nil {
		t.Fatal("failed removal changed the in-memory state")
	}
}
