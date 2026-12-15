// Package follower copies the master's revisions into the local CPA.
//
// The follower always connects out to the master and waits on a long poll,
// so a server behind NAT needs no inbound port.
package follower

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"slices"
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

type Follower struct {
	cfg     *config.Config
	cpa     *cpa.Client
	keys    secure.Keys
	http    *http.Client
	events  *state.Events
	backups *state.Backups
	version string
	// spend tracks the exchange of spend cap usage with the master.
	spend *spend.Tracker

	applyMu sync.Mutex

	mu       sync.Mutex
	st       persisted
	latest   *syncapi.Snapshot
	lastPoll time.Time
	pollErr  string
	preview  *Outcome
}

// persisted survives restarts in data/follower.json.
type persisted struct {
	AppliedRevision int64     `json:"applied_revision"`
	AppliedAt       time.Time `json:"applied_at,omitzero"`
	// PluginHash is the master's plugin configuration last imported here, and
	// LocalPluginHash is what this CPA exported right after that import. A
	// later export that differs means someone edited this CPA's plugin.
	PluginHash      string    `json:"plugin_hash,omitempty"`
	LocalPluginHash string    `json:"local_plugin_hash,omitempty"`
	LastCheck       time.Time `json:"last_check,omitzero"`
	Last            *Outcome  `json:"last,omitempty"`
}

// Outcome is the result of one apply.
type Outcome struct {
	Revision       int64     `json:"revision"`
	Reason         string    `json:"reason"`
	Status         string    `json:"status"`
	Message        string    `json:"message"`
	Warnings       []string  `json:"warnings,omitempty"`
	ConfigChanged  bool      `json:"config_changed"`
	ConfigPaths    []string  `json:"config_paths,omitempty"`
	PluginSections []string  `json:"plugin_sections,omitempty"`
	PluginApplied  []string  `json:"plugin_applied,omitempty"`
	PluginVersion  string    `json:"plugin_version,omitempty"`
	DryRun         bool      `json:"dry_run,omitempty"`
	At             time.Time `json:"at"`
}

func New(cfg *config.Config, version string) (*Follower, error) {
	keys, err := secure.Derive(cfg.SyncSecret)
	if err != nil {
		return nil, err
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if cfg.Follower.InsecureSkipTLSVerify {
		transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // operator's explicit choice
	}
	baseURL, key := cfg.CPAEndpoint()
	f := &Follower{
		cfg:     cfg,
		cpa:     cpa.New(baseURL, key, cfg.CPA.PluginID, cfg.CPA.Timeout.D()),
		keys:    keys,
		http:    &http.Client{Transport: transport},
		events:  state.NewEvents(cfg.DataDir, 300),
		backups: state.NewBackups(cfg.DataDir, cfg.Follower.KeepBackups),
		version: version,
	}
	f.spend = spend.NewTracker(f.events, cfg.SpendEvery(), cfg.Follower.DryRun)
	_ = state.ReadJSON(f.statePath(), &f.st)
	var cached syncapi.Snapshot
	if err := state.ReadJSON(f.latestPath(), &cached); err == nil && cached.Revision > 0 {
		f.latest = &cached
	}
	return f, nil
}

func (f *Follower) statePath() string  { return filepath.Join(f.cfg.DataDir, "follower.json") }
func (f *Follower) latestPath() string { return filepath.Join(f.cfg.DataDir, "latest-snapshot.json") }

func (f *Follower) saveState() {
	f.mu.Lock()
	st := f.st
	f.mu.Unlock()
	_ = state.WriteJSON(f.statePath(), st)
}

// Run polls the master and applies revisions, and exchanges spend on its own
// interval, until ctx ends.
func (f *Follower) Run(ctx context.Context) {
	var spendDone sync.WaitGroup
	spendDone.Add(1)
	go func() {
		defer spendDone.Done()
		f.RunSpend(ctx)
	}()
	defer spendDone.Wait()
	baseURL, _ := f.cpa.Endpoint()
	f.events.Add("info", "被同步端启动，主端 %s，本机 CPA %s%s", f.cfg.Follower.MasterURL, baseURL, dryRunNote(f.cfg.Follower.DryRun))
	if !f.cpa.Configured() {
		f.events.Add("warn", "还没有填写本机 CPA 的管理密钥，收到主端版本后先不改写本机 CPA；请登录页面后在「设置」里填写")
	}
	recheck := f.cfg.Follower.RecheckInterval.D()
	backoff := 5 * time.Second
	retry := 30 * time.Second
	// nextCheck is when the current revision is applied again: after the
	// recheck interval normally, sooner (growing) after a failure.
	nextCheck := time.Now()
	schedule := func(outcome *Outcome) {
		if outcome.Status == syncapi.StatusError {
			nextCheck = time.Now().Add(retry)
			retry = min(retry*2, recheck)
			return
		}
		retry = 30 * time.Second
		nextCheck = time.Now().Add(recheck)
	}
	for ctx.Err() == nil {
		f.mu.Lock()
		after := int64(0)
		if f.latest != nil {
			after = f.latest.Revision
		}
		f.mu.Unlock()

		if after > 0 && !time.Now().Before(nextCheck) {
			schedule(f.Apply(ctx, "定时校验", false))
		}
		wait := min(f.cfg.Follower.PollTimeout.D(), max(time.Until(nextCheck), time.Second))
		snapshot, err := f.poll(ctx, after, wait)
		f.notePoll(err)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			if !sleep(ctx, backoff) {
				return
			}
			backoff = min(backoff*2, time.Minute)
			continue
		}
		backoff = 5 * time.Second
		if snapshot != nil {
			f.mu.Lock()
			f.latest = snapshot
			f.mu.Unlock()
			_ = state.WriteJSON(f.latestPath(), snapshot)
			schedule(f.Apply(ctx, "新版本", false))
		}
	}
}

func dryRunNote(dry bool) string {
	if dry {
		return "（dry_run：只比较不写入）"
	}
	return ""
}

func sleep(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (f *Follower) notePoll(err error) {
	f.mu.Lock()
	previous := f.pollErr
	f.lastPoll = time.Now()
	if err != nil {
		f.pollErr = err.Error()
	} else {
		f.pollErr = ""
	}
	current := f.pollErr
	f.mu.Unlock()
	if current != "" && current != previous {
		f.events.Add("error", "连接主端失败：%s", current)
	} else if current == "" && previous != "" {
		f.events.Add("info", "已重新连上主端")
	}
}

func (f *Follower) sign(req *http.Request, body []byte) {
	ts := time.Now().Unix()
	req.Header.Set(secure.HeaderNode, f.cfg.NodeName)
	req.Header.Set(secure.HeaderTimestamp, strconv.FormatInt(ts, 10))
	req.Header.Set(secure.HeaderSignature, f.keys.Sign(req.Method, req.URL.RequestURI(), f.cfg.NodeName, ts, body))
}

// poll waits for a revision other than after; nil means none arrived in time.
func (f *Follower) poll(ctx context.Context, after int64, waitFor time.Duration) (*syncapi.Snapshot, error) {
	wait := max(1, int(waitFor.Seconds()))
	url := fmt.Sprintf("%s%s?after=%d&wait=%d", f.cfg.Follower.MasterURL, syncapi.PathSnapshot, after, wait)
	reqCtx, cancel := context.WithTimeout(ctx, time.Duration(wait+20)*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	f.sign(req, nil)
	resp, err := f.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 128<<20))
	if err != nil {
		return nil, err
	}
	switch resp.StatusCode {
	case http.StatusNoContent:
		return nil, nil
	case http.StatusOK:
	default:
		var problem struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(body, &problem)
		if problem.Error == "" {
			problem.Error = strings.TrimSpace(string(body))
		}
		return nil, fmt.Errorf("主端返回 HTTP %d：%s", resp.StatusCode, problem.Error)
	}
	plain, err := f.keys.Open(body)
	if err != nil {
		return nil, err
	}
	var snapshot syncapi.Snapshot
	if err := json.Unmarshal(plain, &snapshot); err != nil {
		return nil, fmt.Errorf("无法解析主端版本：%w", err)
	}
	return &snapshot, nil
}

func (f *Follower) report(ctx context.Context, outcome *Outcome) {
	f.mu.Lock()
	report := syncapi.Report{
		Node: f.cfg.NodeName, SyncVersion: f.version, AppliedRevision: f.st.AppliedRevision,
		Status: outcome.Status, Message: outcome.Message, Warnings: outcome.Warnings,
		ConfigChanged: outcome.ConfigChanged, PluginApplied: outcome.PluginApplied,
		PluginVersion: outcome.PluginVersion, DryRun: outcome.DryRun,
		AttemptAt: outcome.At, AppliedAt: f.st.AppliedAt,
	}
	if f.latest != nil {
		report.SeenRevision = f.latest.Revision
	}
	f.mu.Unlock()
	body, _ := json.Marshal(report)
	reqCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, f.cfg.Follower.MasterURL+syncapi.PathReport, bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	f.sign(req, body)
	if resp, err := f.http.Do(req); err == nil {
		resp.Body.Close()
	}
}

// Apply brings the local CPA to the latest revision. force imports the plugin
// configuration even when nothing seems to have changed.
func (f *Follower) Apply(ctx context.Context, reason string, force bool) *Outcome {
	f.applyMu.Lock()
	defer f.applyMu.Unlock()
	f.mu.Lock()
	snapshot := f.latest
	f.mu.Unlock()
	outcome := &Outcome{Reason: reason, At: time.Now().UTC(), DryRun: f.cfg.Follower.DryRun}
	if snapshot == nil {
		outcome.Status, outcome.Message = syncapi.StatusWaiting, "还没有收到主端的版本"
		return outcome
	}
	outcome.Revision = snapshot.Revision
	err := f.apply(ctx, snapshot, force, false, outcome)
	switch {
	case err != nil:
		outcome.Status = syncapi.StatusError
		outcome.Message = err.Error()
	case outcome.DryRun:
		outcome.Status = syncapi.StatusDryRun
	default:
		outcome.Status = syncapi.StatusOK
	}
	if outcome.Message == "" {
		outcome.Message = describe(outcome)
	}

	f.mu.Lock()
	previous := f.st.Last
	f.st.LastCheck = time.Now().UTC()
	f.st.Last = outcome
	if outcome.Status == syncapi.StatusOK {
		f.st.AppliedRevision = snapshot.Revision
		if outcome.ConfigChanged || len(outcome.PluginApplied) > 0 || f.st.AppliedAt.IsZero() {
			f.st.AppliedAt = outcome.At
		}
	}
	f.mu.Unlock()
	f.saveState()

	changed := outcome.ConfigChanged || len(outcome.PluginApplied) > 0
	if outcome.Status == syncapi.StatusError {
		if previous == nil || previous.Message != outcome.Message {
			f.events.Add("error", "版本 #%d（%s）同步失败：%s", snapshot.Revision, reason, outcome.Message)
		}
	} else if changed || outcome.DryRun && (len(outcome.ConfigPaths) > 0 || len(outcome.PluginSections) > 0) ||
		previous == nil || previous.Status == syncapi.StatusError || previous.Revision != outcome.Revision {
		f.events.Add("info", "版本 #%d（%s）：%s", snapshot.Revision, reason, outcome.Message)
	}
	for _, warning := range outcome.Warnings {
		if previous == nil || !slices.Contains(previous.Warnings, warning) {
			f.events.Add("warn", "%s", warning)
		}
	}
	f.report(ctx, outcome)
	return outcome
}

// Preview computes what Apply would change without writing anything.
func (f *Follower) Preview(ctx context.Context) (*Outcome, error) {
	f.applyMu.Lock()
	defer f.applyMu.Unlock()
	f.mu.Lock()
	snapshot := f.latest
	f.mu.Unlock()
	if snapshot == nil {
		return nil, errors.New("还没有收到主端的版本")
	}
	outcome := &Outcome{Revision: snapshot.Revision, Reason: "预览", At: time.Now().UTC(), DryRun: true}
	if err := f.apply(ctx, snapshot, true, true, outcome); err != nil {
		return nil, err
	}
	outcome.Status = syncapi.StatusDryRun
	outcome.Message = describe(outcome)
	f.mu.Lock()
	f.preview = outcome
	f.mu.Unlock()
	return outcome, nil
}

func describe(o *Outcome) string {
	var parts []string
	verb := "已更新"
	if o.DryRun {
		verb = "将更新"
	}
	if len(o.ConfigPaths) > 0 {
		parts = append(parts, verb+" CPA 配置："+strings.Join(o.ConfigPaths, "、"))
	}
	if len(o.PluginSections) > 0 {
		parts = append(parts, verb+"插件配置："+strings.Join(o.PluginSections, "、"))
	}
	if len(parts) == 0 {
		return "已与主端一致"
	}
	return strings.Join(parts, "；")
}

func (f *Follower) apply(ctx context.Context, snapshot *syncapi.Snapshot, force, preview bool, outcome *Outcome) error {
	dry := preview || f.cfg.Follower.DryRun
	if f.cfg.SyncsCPAConfig() {
		if err := f.applyConfig(ctx, snapshot, dry, outcome); err != nil {
			return err
		}
	}
	if f.cfg.SyncsPlugin() {
		if err := f.applyPlugin(ctx, snapshot, force, dry, outcome); err != nil {
			return err
		}
	}
	return nil
}

func (f *Follower) applyConfig(ctx context.Context, snapshot *syncapi.Snapshot, dry bool, outcome *Outcome) error {
	local, err := f.cpa.ConfigYAML(ctx)
	if err != nil {
		return err
	}
	merged, err := yamlx.MergeFollower([]byte(snapshot.CPAConfig), local, f.cfg.KeepLocalRules(), f.cfg.CPA.PluginID, f.cfg.Follower.PluginKeepFields)
	if err != nil {
		return err
	}
	same, err := yamlx.Equal(merged, local)
	if err != nil {
		return fmt.Errorf("本机 config.yaml 无法解析：%w", err)
	}
	if same {
		return nil
	}
	outcome.ConfigPaths, _ = yamlx.ChangedPaths(local, merged)
	mergedKeys, _ := yamlx.APIKeys(merged)
	localKeys, _ := yamlx.APIKeys(local)
	if len(mergedKeys) == 0 && len(localKeys) > 0 && !f.cfg.Follower.AllowEmptyKeys {
		return errors.New("主端版本里没有任何 API Key，应用后本机所有 Key 都会被删除；确认无误请在配置里设置 follower.allow_empty_keys: true")
	}
	if dry {
		return nil
	}
	if _, err := f.backups.Save("cpa-config", "yaml", local, time.Now()); err != nil {
		return fmt.Errorf("备份本机 config.yaml 失败：%w", err)
	}
	if err := f.cpa.PutConfigYAML(ctx, merged); err != nil {
		return err
	}
	outcome.ConfigChanged = true
	// CPA reloads the file in the background; wait until its key list matches
	// so the plugin step below sees the new keys.
	deadline := time.Now().Add(15 * time.Second)
	for {
		keys, err := f.cpa.APIKeys(ctx)
		if err == nil && sameSet(keys, mergedKeys) {
			return nil
		}
		if time.Now().After(deadline) {
			outcome.Warnings = append(outcome.Warnings, "已写入 config.yaml，但 15 秒内 CPA 的 API Key 列表仍未更新，请检查 CPA 日志")
			return nil
		}
		if !sleep(ctx, 500*time.Millisecond) {
			return ctx.Err()
		}
	}
}

func sameSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	seen := map[string]int{}
	for _, value := range a {
		seen[value]++
	}
	for _, value := range b {
		seen[value]--
	}
	for _, count := range seen {
		if count != 0 {
			return false
		}
	}
	return true
}

func (f *Follower) applyPlugin(ctx context.Context, snapshot *syncapi.Snapshot, force, dry bool, outcome *Outcome) error {
	if len(snapshot.Plugin) == 0 {
		note := snapshot.PluginNote
		if note == "" {
			note = "主端没有提供插件配置"
		}
		outcome.Warnings = append(outcome.Warnings, note)
		return nil
	}
	document, err := syncapi.FilterPlugin(snapshot.Plugin, f.cfg.Follower.PluginSections)
	if err != nil {
		return fmt.Errorf("主端插件配置无法解析：%w", err)
	}
	masterHash, err := syncapi.PluginHash(document)
	if err != nil {
		return err
	}

	keys, err := f.cpa.APIKeys(ctx)
	if err != nil {
		return err
	}
	if !dry {
		if err := f.cpa.PluginSyncKeys(ctx, keys); err != nil {
			var httpErr *cpa.HTTPError
			if errors.As(err, &httpErr) && httpErr.Status == http.StatusNotFound {
				return errors.New("本机 CPA 没有加载 " + f.cfg.CPA.PluginID + " 插件：请安装并启用后重启 CPA")
			}
			return err
		}
	}
	current, err := f.cpa.PluginExport(ctx)
	if errors.Is(err, cpa.ErrPluginSyncUnsupported) {
		return errors.New("本机 " + f.cfg.CPA.PluginID + " 插件不支持配置同步：请升级到和主端相同的版本")
	}
	if err != nil {
		return err
	}
	var head struct {
		PluginVersion string `json:"plugin_version"`
	}
	_ = json.Unmarshal(current, &head)
	outcome.PluginVersion = head.PluginVersion
	if snapshot.PluginVersion != "" && head.PluginVersion != "" && snapshot.PluginVersion != head.PluginVersion {
		outcome.Warnings = append(outcome.Warnings, fmt.Sprintf("插件版本不一致：主端 %s，本机 %s；建议两边使用同一版本", snapshot.PluginVersion, head.PluginVersion))
	}
	currentFiltered, err := syncapi.FilterPlugin(current, f.cfg.Follower.PluginSections)
	if err != nil {
		return err
	}
	currentHash, err := syncapi.PluginHash(currentFiltered)
	if err != nil {
		return err
	}

	f.mu.Lock()
	appliedHash, localHash := f.st.PluginHash, f.st.LocalPluginHash
	f.mu.Unlock()
	identical := currentHash == masterHash
	unchanged := appliedHash == masterHash && localHash == currentHash
	if !force && (identical || unchanged) {
		if !dry {
			f.mu.Lock()
			f.st.PluginHash, f.st.LocalPluginHash = masterHash, currentHash
			f.mu.Unlock()
		}
		return nil
	}
	outcome.PluginSections = syncapi.ChangedSections(currentFiltered, document)
	if dry {
		return nil
	}
	if _, err := f.backups.Save("plugin", "json", current, time.Now()); err != nil {
		return fmt.Errorf("备份本机插件配置失败：%w", err)
	}
	result, err := f.cpa.PluginImport(ctx, document)
	if err != nil {
		if errors.Is(err, cpa.ErrPluginSyncUnsupported) {
			return errors.New("本机插件不支持配置导入：请升级到和主端相同的版本")
		}
		return fmt.Errorf("导入插件配置失败：%w", err)
	}
	outcome.PluginApplied = result.Applied
	outcome.Warnings = append(outcome.Warnings, result.Warnings...)
	after, err := f.cpa.PluginExport(ctx)
	if err != nil {
		return err
	}
	afterFiltered, err := syncapi.FilterPlugin(after, f.cfg.Follower.PluginSections)
	if err != nil {
		return err
	}
	afterHash, err := syncapi.PluginHash(afterFiltered)
	if err != nil {
		return err
	}
	f.mu.Lock()
	f.st.PluginHash, f.st.LocalPluginHash = masterHash, afterHash
	f.mu.Unlock()
	return nil
}

// Handler mounts the follower's admin page and API.
func (f *Follower) Handler(auth *web.Auth) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", web.Page)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { web.JSON(w, 200, map[string]string{"status": "ok"}) })
	mux.HandleFunc("/api/admin/login", auth.Login)
	mux.HandleFunc("/api/admin/logout", auth.Logout)
	mux.HandleFunc("/api/admin/status", auth.Require(f.adminStatus))
	mux.HandleFunc("/api/admin/sync", auth.Require(f.adminSync))
	mux.HandleFunc("/api/admin/preview", auth.Require(f.adminPreview))
	settings := &panel.Settings{Cfg: f.cfg, CPA: f.cpa, Events: f.events, Changed: func() {
		f.Apply(context.Background(), "修改 CPA 连接", true)
	}}
	mux.HandleFunc("/api/admin/settings", auth.Require(settings.Handle))
	return mux
}

func (f *Follower) adminStatus(w http.ResponseWriter, _ *http.Request) {
	cpaURL, _ := f.cpa.Endpoint()
	f.mu.Lock()
	var latest *syncapi.Summary
	if f.latest != nil {
		summary := f.latest.Summary()
		latest = &summary
	}
	response := map[string]any{
		"mode":             config.ModeFollower,
		"node":             f.cfg.NodeName,
		"version":          f.version,
		"cpa_url":          cpaURL,
		"cpa_configured":   f.cpa.Configured(),
		"plugin_id":        f.cfg.CPA.PluginID,
		"master_url":       f.cfg.Follower.MasterURL,
		"last_poll":        f.lastPoll,
		"poll_error":       f.pollErr,
		"latest":           latest,
		"applied_revision": f.st.AppliedRevision,
		"applied_at":       f.st.AppliedAt,
		"last_check":       f.st.LastCheck,
		"last":             f.st.Last,
		"preview":          f.preview,
		"dry_run":          f.cfg.Follower.DryRun,
		"sync_cpa_config":  f.cfg.SyncsCPAConfig(),
		"sync_plugin":      f.cfg.SyncsPlugin(),
		"plugin_sections":  f.cfg.Follower.PluginSections,
		"keep_local":       f.cfg.Follower.KeepLocal,
		"recheck_interval": f.cfg.Follower.RecheckInterval.D().String(),
	}
	f.mu.Unlock()
	response["events"] = f.events.Recent(60)
	response["backups"] = f.backups.List()
	response["spend"] = f.spend.Status()
	web.JSON(w, http.StatusOK, response)
}

func (f *Follower) adminSync(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		web.Error(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	outcome := f.Apply(r.Context(), "手动同步", true)
	web.JSON(w, http.StatusOK, outcome)
}

func (f *Follower) adminPreview(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		web.Error(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	outcome, err := f.Preview(r.Context())
	if err != nil {
		web.Error(w, http.StatusBadGateway, err.Error())
		return
	}
	web.JSON(w, http.StatusOK, outcome)
}
