// Package master reads the source CPA, keeps numbered revisions of its
// configuration and hands them to followers.
package master

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/CHIMOOO/cpa-sync/internal/config"
	"github.com/CHIMOOO/cpa-sync/internal/cpa"
	"github.com/CHIMOOO/cpa-sync/internal/panel"
	"github.com/CHIMOOO/cpa-sync/internal/secure"
	"github.com/CHIMOOO/cpa-sync/internal/spend"
	"github.com/CHIMOOO/cpa-sync/internal/state"
	"github.com/CHIMOOO/cpa-sync/internal/syncapi"
	"github.com/CHIMOOO/cpa-sync/internal/web"
	"github.com/CHIMOOO/cpa-sync/internal/yamlx"
)

type Master struct {
	cfg       *config.Config
	cpa       *cpa.Client
	keys      secure.Keys
	revisions *state.Revisions
	events    *state.Events
	version   string
	installer []byte
	// spendBook holds every relay's latest spend; spend tracks this master's
	// own exchange with its plugin.
	spendBook *spend.Book
	spend     *spend.Tracker

	collectMu sync.Mutex

	mu          sync.Mutex
	latest      *syncapi.Snapshot
	changed     chan struct{}
	followers   map[string]*syncapi.FollowerStatus
	lastCollect time.Time
	lastError   string
	plugin      *cpa.PluginInfo
}

func New(cfg *config.Config, version string, installer []byte) (*Master, error) {
	keys, err := secure.Derive(cfg.SyncSecret)
	if err != nil {
		return nil, err
	}
	baseURL, key := cfg.CPAEndpoint()
	m := &Master{
		cfg:       cfg,
		cpa:       cpa.New(baseURL, key, cfg.CPA.PluginID, cfg.CPA.Timeout.D()),
		keys:      keys,
		revisions: state.NewRevisions(cfg.DataDir, cfg.Master.KeepRevisions),
		events:    state.NewEvents(cfg.DataDir, 300),
		version:   version,
		installer: installer,
		changed:   make(chan struct{}),
		followers: map[string]*syncapi.FollowerStatus{},
		spendBook: spend.OpenBook(filepath.Join(cfg.DataDir, "spend.json")),
	}
	m.spend = spend.NewTracker(m.events, cfg.SpendEvery(), false)
	latest, err := m.revisions.Latest()
	if err != nil {
		return nil, fmt.Errorf("read revisions: %w", err)
	}
	m.latest = latest
	if err := state.ReadJSON(m.followersPath(), &m.followers); err != nil {
		return nil, fmt.Errorf("read followers: %w", err)
	}
	if m.followers == nil {
		m.followers = map[string]*syncapi.FollowerStatus{}
	}
	for node, status := range m.followers {
		if status == nil {
			delete(m.followers, node)
		} else if status.Removed {
			// Finish an interrupted removal before accepting reports.
			m.spendBook.Forget(node)
		}
	}
	return m, nil
}

func (m *Master) followersPath() string { return filepath.Join(m.cfg.DataDir, "followers.json") }

// Run collects on an interval, and exchanges spend on another, until ctx ends.
func (m *Master) Run(ctx context.Context) {
	var spendDone sync.WaitGroup
	spendDone.Add(1)
	go func() {
		defer spendDone.Done()
		m.RunSpend(ctx)
	}()
	defer spendDone.Wait()
	baseURL, _ := m.cpa.Endpoint()
	if m.cpa.Configured() {
		m.events.Add("info", "主端启动，监听 %s，读取本机 CPA %s", m.cfg.Listen, baseURL)
	} else {
		m.events.Add("warn", "主端启动，监听 %s；还没有填写本机 CPA 的管理密钥，请登录页面后在「设置」里填写", m.cfg.Listen)
	}
	ticker := time.NewTicker(m.cfg.Master.CollectInterval.D())
	defer ticker.Stop()
	for {
		if _, err := m.Collect(ctx, "定时"); err != nil && ctx.Err() == nil {
			// Collect records the error itself.
			_ = err
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Collect reads the local CPA and stores a new revision when anything changed.
func (m *Master) Collect(ctx context.Context, reason string) (bool, error) {
	m.collectMu.Lock()
	defer m.collectMu.Unlock()
	return m.collectLocked(ctx, reason)
}

func (m *Master) collectLocked(ctx context.Context, reason string) (bool, error) {
	changed, err := m.collect(ctx, reason)
	m.mu.Lock()
	m.lastCollect = time.Now()
	previous := m.lastError
	if err != nil {
		m.lastError = err.Error()
	} else {
		m.lastError = ""
	}
	m.mu.Unlock()
	if err != nil && err.Error() != previous {
		m.events.Add("error", "读取本机 CPA 失败：%v", err)
	} else if err == nil && previous != "" {
		m.events.Add("info", "已恢复读取本机 CPA")
	}
	return changed, err
}

func (m *Master) collect(ctx context.Context, reason string) (bool, error) {
	raw, err := m.cpa.ConfigYAML(ctx)
	if err != nil {
		return false, err
	}
	prepared, err := yamlx.PrepareMaster(raw, m.cfg.StripRules(), m.cfg.CPA.PluginID)
	if err != nil {
		return false, fmt.Errorf("config.yaml: %w", err)
	}
	configHash, err := yamlx.Hash(prepared)
	if err != nil {
		return false, err
	}
	keys, err := m.cpa.APIKeys(ctx)
	if err != nil {
		return false, err
	}

	var document json.RawMessage
	note := ""
	info, errInfo := m.cpa.Plugin(ctx)
	m.mu.Lock()
	m.plugin = info
	m.mu.Unlock()
	if errInfo != nil {
		info = nil
	}
	// The plugin learns which keys CPA holds from whoever reads CPA's
	// configuration; normally its own page does this. Doing it here keeps
	// the exported key settings complete even if nobody opens that page.
	if errSync := m.cpa.PluginSyncKeys(ctx, keys); errSync != nil {
		var httpErr *cpa.HTTPError
		if !errors.As(errSync, &httpErr) || httpErr.Status != http.StatusNotFound {
			return false, fmt.Errorf("tell the plugin about CPA's API keys: %w", errSync)
		}
	}
	document, err = m.cpa.PluginExport(ctx)
	switch {
	case errors.Is(err, cpa.ErrPluginSyncUnsupported):
		document, note = nil, "主端插件不支持配置同步（未安装、未启用或版本过旧），本版本只同步 CPA 配置"
	case err != nil:
		return false, err
	}
	pluginHash, err := syncapi.PluginHash(document)
	if err != nil {
		return false, fmt.Errorf("plugin export: %w", err)
	}

	m.mu.Lock()
	latest := m.latest
	m.mu.Unlock()
	if latest != nil && latest.ConfigHash == configHash && latest.PluginHash == pluginHash && latest.PluginNote == note {
		return false, nil
	}

	snapshot := &syncapi.Snapshot{
		Revision:   1,
		CreatedAt:  time.Now().UTC(),
		Master:     m.cfg.NodeName,
		CPAConfig:  string(prepared),
		ConfigHash: configHash,
		Plugin:     document,
		PluginHash: pluginHash,
		PluginNote: note,
	}
	newKeys, _ := yamlx.APIKeys(prepared)
	snapshot.APIKeyCount = len(newKeys)
	if len(document) > 0 {
		var head struct {
			PluginVersion string `json:"plugin_version"`
		}
		_ = json.Unmarshal(document, &head)
		snapshot.PluginVersion = head.PluginVersion
	}
	if latest == nil {
		snapshot.Changes.First = true
	} else {
		snapshot.Revision = latest.Revision + 1
		snapshot.Changes.ConfigPaths, _ = yamlx.ChangedPaths([]byte(latest.CPAConfig), prepared)
		snapshot.Changes.PluginSections = syncapi.ChangedSections(latest.Plugin, document)
		oldKeys, _ := yamlx.APIKeys([]byte(latest.CPAConfig))
		snapshot.Changes.KeysAdded, snapshot.Changes.KeysRemoved = syncapi.KeyDiff(oldKeys, newKeys)
	}
	if err := m.revisions.Save(snapshot); err != nil {
		return false, fmt.Errorf("save revision: %w", err)
	}
	m.mu.Lock()
	m.latest = snapshot
	close(m.changed)
	m.changed = make(chan struct{})
	m.mu.Unlock()
	m.events.Add("info", "生成版本 #%d（%s）：%s", snapshot.Revision, reason, describeChanges(snapshot))
	return true, nil
}

func describeChanges(s *syncapi.Snapshot) string {
	if s.Changes.First {
		return fmt.Sprintf("首个版本，%d 个 API Key", s.APIKeyCount)
	}
	var parts []string
	if n := len(s.Changes.KeysAdded); n > 0 {
		parts = append(parts, fmt.Sprintf("新增 %d 个 Key", n))
	}
	if n := len(s.Changes.KeysRemoved); n > 0 {
		parts = append(parts, fmt.Sprintf("删除 %d 个 Key", n))
	}
	var other []string
	for _, path := range s.Changes.ConfigPaths {
		if path != "access.api-keys" && path != "api-keys" {
			other = append(other, path)
		}
	}
	if len(other) > 0 {
		parts = append(parts, "CPA 配置 "+strings.Join(other, "、"))
	}
	if len(s.Changes.PluginSections) > 0 {
		parts = append(parts, "插件 "+strings.Join(s.Changes.PluginSections, "、"))
	}
	if s.PluginNote != "" {
		parts = append(parts, s.PluginNote)
	}
	if len(parts) == 0 {
		return "内容变化"
	}
	return strings.Join(parts, "；")
}

// Handler mounts the sync API, the admin API, the page and the installer.
func (m *Master) Handler(auth *web.Auth) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", web.Page)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { web.JSON(w, 200, map[string]string{"status": "ok"}) })
	mux.HandleFunc("/install.sh", m.serveInstaller)
	mux.HandleFunc("/download/cpa-sync", m.serveBinary)
	mux.HandleFunc(syncapi.PathSnapshot, m.serveSnapshot)
	mux.HandleFunc(syncapi.PathReport, m.receiveReport)
	mux.HandleFunc(syncapi.PathSpend, m.receiveSpend)

	mux.HandleFunc("/api/admin/login", auth.Login)
	mux.HandleFunc("/api/admin/logout", auth.Logout)
	mux.HandleFunc("/api/admin/status", auth.Require(m.adminStatus))
	mux.HandleFunc("/api/admin/collect", auth.Require(m.adminCollect))
	mux.HandleFunc("/api/admin/followers/forget", auth.Require(m.adminForgetFollower))
	mux.HandleFunc("/api/admin/followers/restore", auth.Require(m.adminRestoreFollower))
	mux.HandleFunc("/api/admin/keys", auth.Require(m.adminKeys))
	mux.HandleFunc("/api/admin/keys/batch", auth.Require(m.adminBatchKeys))
	mux.HandleFunc("/api/admin/keys/reveal", auth.Require(m.adminRevealKey))
	mux.HandleFunc("/api/admin/plugin/groups/batch", auth.Require(m.adminBatchGroupAccounts))
	settings := &panel.Settings{Cfg: m.cfg, CPA: m.cpa, Events: m.events, Changed: func() {
		_, _ = m.Collect(context.Background(), "修改 CPA 连接")
	}}
	mux.HandleFunc("/api/admin/settings", auth.Require(settings.Handle))
	for path, route := range pluginRoutes {
		mux.HandleFunc("/api/admin/plugin"+path, auth.Require(m.pluginRoute(route)))
	}
	return mux
}

// verify checks a follower's signature and returns its node name.
func (m *Master) verify(r *http.Request, body []byte) (string, error) {
	node := strings.TrimSpace(r.Header.Get(secure.HeaderNode))
	if node == "" || len(node) > 64 {
		return "", errors.New("缺少节点名")
	}
	err := m.keys.Verify(r.Method, r.URL.RequestURI(), node, r.Header.Get(secure.HeaderTimestamp), r.Header.Get(secure.HeaderSignature), body, time.Now())
	return node, err
}

func (m *Master) serveSnapshot(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		web.Error(w, http.StatusMethodNotAllowed, "GET only")
		return
	}
	node, err := m.verify(r, nil)
	if err != nil {
		web.Error(w, http.StatusUnauthorized, err.Error())
		return
	}
	after, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
	wait, _ := strconv.Atoi(r.URL.Query().Get("wait"))
	wait = max(0, min(wait, 60))
	deadline := time.NewTimer(time.Duration(wait) * time.Second)
	defer deadline.Stop()
	for {
		m.mu.Lock()
		if !m.touchFollowerLocked(node, r) {
			m.mu.Unlock()
			web.Error(w, http.StatusForbidden, followerRemoved)
			return
		}
		latest, changed := m.latest, m.changed
		m.mu.Unlock()
		if latest == nil && wait == 0 {
			web.Error(w, http.StatusServiceUnavailable, "主端还没有读到 CPA 配置")
			return
		}
		if latest != nil && latest.Revision != after {
			raw, err := json.Marshal(latest)
			if err != nil {
				web.Error(w, http.StatusInternalServerError, err.Error())
				return
			}
			sealed, err := m.keys.Seal(raw)
			if err != nil {
				web.Error(w, http.StatusInternalServerError, err.Error())
				return
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("X-Sync-Revision", strconv.FormatInt(latest.Revision, 10))
			_, _ = w.Write(sealed)
			return
		}
		select {
		case <-changed:
		case <-deadline.C:
			w.Header().Set("X-Sync-Revision", strconv.FormatInt(revisionOf(latest), 10))
			w.WriteHeader(http.StatusNoContent)
			return
		case <-r.Context().Done():
			return
		}
	}
}

func revisionOf(s *syncapi.Snapshot) int64 {
	if s == nil {
		return 0
	}
	return s.Revision
}

const followerRemoved = "本节点已被移除，请在主端「概览」中取消移除"

func (m *Master) touchFollowerLocked(node string, r *http.Request) bool {
	status := m.followers[node]
	if status == nil {
		status = &syncapi.FollowerStatus{Report: syncapi.Report{Node: node, Status: syncapi.StatusWaiting}}
		m.followers[node] = status
	}
	if status.Removed {
		return false
	}
	status.LastSeen = time.Now().UTC()
	status.RemoteAddr = r.RemoteAddr
	return true
}

func (m *Master) receiveReport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		web.Error(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		web.Error(w, http.StatusBadRequest, err.Error())
		return
	}
	node, err := m.verify(r, body)
	if err != nil {
		web.Error(w, http.StatusUnauthorized, err.Error())
		return
	}
	var report syncapi.Report
	if err := json.Unmarshal(body, &report); err != nil {
		web.Error(w, http.StatusBadRequest, err.Error())
		return
	}
	report.Node = node
	m.mu.Lock()
	previous := m.followers[node]
	if previous != nil && previous.Removed {
		m.mu.Unlock()
		web.Error(w, http.StatusForbidden, followerRemoved)
		return
	}
	m.followers[node] = &syncapi.FollowerStatus{Report: report, RemoteAddr: r.RemoteAddr, LastSeen: time.Now().UTC()}
	// Serialize writes with removal so an older report cannot undo it on disk.
	err = state.WriteJSON(m.followersPath(), m.followers)
	m.mu.Unlock()
	if err != nil {
		web.Error(w, http.StatusInternalServerError, "保存节点状态失败")
		return
	}
	if previous == nil || previous.Status != report.Status || previous.AppliedRevision != report.AppliedRevision || previous.Message != report.Message {
		level := "info"
		if report.Status == syncapi.StatusError {
			level = "error"
		}
		message := report.Message
		if message == "" {
			message = "无变化"
		}
		m.events.Add(level, "节点 %s：版本 #%d，%s", node, report.AppliedRevision, message)
	}
	web.JSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (m *Master) serveInstaller(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(m.installer)
}

// serveBinary hands followers this very executable when the platform matches,
// so an intranet server that cannot reach GitHub can still be installed.
func (m *Master) serveBinary(w http.ResponseWriter, r *http.Request) {
	goos, goarch := r.URL.Query().Get("os"), r.URL.Query().Get("arch")
	if goos != runtime.GOOS || goarch != runtime.GOARCH {
		web.Error(w, http.StatusNotFound, fmt.Sprintf("主端是 %s/%s，没有 %s/%s 的程序", runtime.GOOS, runtime.GOARCH, goos, goarch))
		return
	}
	path, err := os.Executable()
	if err != nil {
		web.Error(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", `attachment; filename="cpa-sync"`)
	http.ServeFile(w, r, path)
}

type followerRow struct {
	*syncapi.FollowerStatus
	Online bool `json:"online"`
	Behind bool `json:"behind"`
}

func (m *Master) adminStatus(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	latest := m.latest
	rows := make([]followerRow, 0, len(m.followers))
	removed := []string{}
	for _, status := range m.followers {
		if status.Removed {
			removed = append(removed, status.Node)
			continue
		}
		copied := *status
		rows = append(rows, followerRow{
			FollowerStatus: &copied,
			Online:         time.Since(status.LastSeen) < 3*time.Minute,
			Behind:         latest != nil && status.AppliedRevision != latest.Revision,
		})
	}
	lastCollect, lastError, plugin := m.lastCollect, m.lastError, m.plugin
	m.mu.Unlock()
	sort.Slice(rows, func(i, j int) bool { return rows[i].Node < rows[j].Node })
	sort.Strings(removed)

	var latestSummary *syncapi.Summary
	if latest != nil {
		summary := latest.Summary()
		latestSummary = &summary
	}
	cpaURL, _ := m.cpa.Endpoint()
	publicURL := strings.TrimRight(m.cfg.Master.PublicURL, "/")
	if publicURL == "" {
		scheme := "http"
		if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
			scheme = "https"
		}
		publicURL = scheme + "://" + r.Host
	}
	web.JSON(w, http.StatusOK, map[string]any{
		"mode":              config.ModeMaster,
		"node":              m.cfg.NodeName,
		"version":           m.version,
		"cpa_url":           cpaURL,
		"cpa_configured":    m.cpa.Configured(),
		"share":             m.cfg.ShareSettings(),
		"plugin_id":         m.cfg.CPA.PluginID,
		"plugin":            plugin,
		"latest":            latestSummary,
		"last_collect":      lastCollect,
		"last_error":        lastError,
		"interval":          m.cfg.Master.CollectInterval.D().String(),
		"followers":         rows,
		"removed_followers": removed,
		"revisions":         m.revisions.Summaries(30),
		"events":            m.events.Recent(60),
		"public_url":        publicURL,
		"install_master":    installCommand(publicURL, "master", ""),
		"install_command":   installCommand(publicURL, "follower", m.cfg.SyncSecret),
		"strip":             m.cfg.Master.Strip,
		"spend":             m.spendView(),
	})
}

func installCommand(publicURL, mode, secret string) string {
	if mode != "follower" {
		return ""
	}
	return fmt.Sprintf("curl -fsSL %s/install.sh | sudo bash -s -- follower --master %s --secret '%s' --name intranet",
		publicURL, publicURL, secret)
}

func (m *Master) adminCollect(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		web.Error(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	changed, err := m.Collect(r.Context(), "手动")
	if err != nil {
		web.Error(w, http.StatusBadGateway, err.Error())
		return
	}
	web.JSON(w, http.StatusOK, map[string]bool{"changed": changed})
}

func (m *Master) adminForgetFollower(w http.ResponseWriter, r *http.Request) {
	m.setFollowerRemoved(w, r, true)
}

func (m *Master) adminRestoreFollower(w http.ResponseWriter, r *http.Request) {
	m.setFollowerRemoved(w, r, false)
}

func (m *Master) setFollowerRemoved(w http.ResponseWriter, r *http.Request, removed bool) {
	if r.Method != http.MethodPost {
		web.Error(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	var body struct {
		Node string `json:"node"`
	}
	if err := web.ReadJSON(r, &body); err != nil || !validNodeName(body.Node) {
		web.Error(w, http.StatusBadRequest, "node is required")
		return
	}
	m.mu.Lock()
	previous := m.followers[body.Node]
	if !removed && (previous == nil || !previous.Removed) {
		m.mu.Unlock()
		web.Error(w, http.StatusNotFound, "该节点不在已移除列表中")
		return
	}
	status := syncapi.FollowerStatus{Report: syncapi.Report{Node: body.Node, Status: syncapi.StatusWaiting}}
	if previous != nil {
		status = *previous
	}
	status.Removed = removed
	status.LastSeen = time.Time{}
	m.followers[body.Node] = &status
	if err := state.WriteJSON(m.followersPath(), m.followers); err != nil {
		if previous == nil {
			delete(m.followers, body.Node)
		} else {
			m.followers[body.Node] = previous
		}
		m.mu.Unlock()
		web.Error(w, http.StatusInternalServerError, "保存节点状态失败："+err.Error())
		return
	}
	action := "取消移除"
	if removed {
		action = "移除"
		m.spendBook.Forget(body.Node)
		// Wake pending snapshot polls to recheck the node before serving data.
		close(m.changed)
		m.changed = make(chan struct{})
	}
	m.mu.Unlock()
	m.events.Add("info", "管理页%s内网节点 %s", action, body.Node)
	web.JSON(w, http.StatusOK, map[string]bool{"ok": true})
}
