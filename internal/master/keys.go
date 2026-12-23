package master

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"unicode"

	"github.com/CHIMOOO/cpa-sync/internal/syncapi"
	"github.com/CHIMOOO/cpa-sync/internal/web"
)

type pluginKey struct {
	Scope            string   `json:"scope"`
	Label            string   `json:"label"`
	PlanID           string   `json:"plan_id"`
	PlanName         string   `json:"plan_name"`
	GroupIDs         []string `json:"group_ids"`
	ConcurrencyLimit int      `json:"concurrency_limit"`
}

type pluginGroup struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Disabled    bool   `json:"disabled"`
	RoutingMode string `json:"routing_mode"`
}

type pluginPlan struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type keyRow struct {
	Scope            string   `json:"scope"`
	Key              string   `json:"key"`
	Preview          string   `json:"preview"`
	Label            string   `json:"label"`
	PlanID           string   `json:"plan_id"`
	PlanName         string   `json:"plan_name"`
	GroupIDs         []string `json:"group_ids"`
	ConcurrencyLimit int      `json:"concurrency_limit"`
}

func (m *Master) adminKeys(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		m.listKeys(w, r)
	case http.MethodPost:
		m.createKey(w, r)
	case http.MethodPatch:
		m.updateKey(w, r)
	case http.MethodDelete:
		m.deleteKey(w, r)
	default:
		web.Error(w, http.StatusMethodNotAllowed, "unsupported method")
	}
}

func (m *Master) pluginState(ctx context.Context) (map[string]pluginKey, []pluginGroup, []pluginPlan, error) {
	var keys struct {
		Keys []pluginKey `json:"keys"`
	}
	var groups struct {
		Groups []pluginGroup `json:"groups"`
	}
	var plans struct {
		Plans []pluginPlan `json:"plans"`
	}
	if err := m.cpa.PluginGet(ctx, "/keys", &keys); err != nil {
		return nil, nil, nil, err
	}
	if err := m.cpa.PluginGet(ctx, "/groups", &groups); err != nil {
		return nil, nil, nil, err
	}
	if err := m.cpa.PluginGet(ctx, "/plans", &plans); err != nil {
		return nil, nil, nil, err
	}
	byScope := make(map[string]pluginKey, len(keys.Keys))
	for _, key := range keys.Keys {
		byScope[key.Scope] = key
	}
	return byScope, groups.Groups, plans.Plans, nil
}

func (m *Master) listKeys(w http.ResponseWriter, r *http.Request) {
	keys, err := m.cpa.APIKeys(r.Context())
	if err != nil {
		web.Error(w, http.StatusBadGateway, err.Error())
		return
	}
	_ = m.cpa.PluginSyncKeys(r.Context(), keys)
	plugin, groups, plans, errPlugin := m.pluginState(r.Context())
	rows := make([]keyRow, 0, len(keys))
	for _, key := range keys {
		scope := syncapi.CallerScope(key)
		row := keyRow{Scope: scope, Key: key, Preview: syncapi.PreviewKey(key), GroupIDs: []string{}}
		if info, ok := plugin[scope]; ok {
			row.Label, row.PlanID, row.PlanName, row.ConcurrencyLimit = info.Label, info.PlanID, info.PlanName, info.ConcurrencyLimit
			if info.GroupIDs != nil {
				row.GroupIDs = info.GroupIDs
			}
		}
		rows = append(rows, row)
	}
	response := map[string]any{"keys": rows, "groups": groups, "plans": plans}
	if errPlugin != nil {
		response["plugin_error"] = errPlugin.Error()
	}
	web.JSON(w, http.StatusOK, response)
}

func validKey(key string) error {
	if len(key) < 8 || len(key) > 256 {
		return errors.New("API Key 长度需在 8 到 256 个字符之间")
	}
	if strings.IndexFunc(key, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		return errors.New("API Key 不能包含空格或控制字符")
	}
	return nil
}

type keyEdit struct {
	Scope    string    `json:"scope"`
	Key      string    `json:"key"`
	Label    *string   `json:"label"`
	GroupIDs *[]string `json:"group_ids"`
	PlanID   *string   `json:"plan_id"`
}

func (m *Master) createKey(w http.ResponseWriter, r *http.Request) {
	var body keyEdit
	if err := web.ReadJSON(r, &body); err != nil {
		web.Error(w, http.StatusBadRequest, err.Error())
		return
	}
	key := strings.TrimSpace(body.Key)
	if key == "" {
		key = web.RandomToken("sk-", 24)
	}
	if err := validKey(key); err != nil {
		web.Error(w, http.StatusBadRequest, err.Error())
		return
	}
	ctx := r.Context()
	keys, err := m.cpa.APIKeys(ctx)
	if err != nil {
		web.Error(w, http.StatusBadGateway, err.Error())
		return
	}
	if slices.Contains(keys, key) {
		web.Error(w, http.StatusConflict, "这个 API Key 已经存在")
		return
	}
	next := append(append([]string{}, keys...), key)
	if err := m.cpa.PutAPIKeys(ctx, next); err != nil {
		web.Error(w, http.StatusBadGateway, err.Error())
		return
	}
	scope := syncapi.CallerScope(key)
	warnings := m.applyKeySettings(ctx, next, scope, body)
	m.events.Add("info", "管理页新增 API Key %s", syncapi.PreviewKey(key))
	_, _ = m.Collect(ctx, "新增 API Key")
	web.JSON(w, http.StatusOK, map[string]any{"key": key, "scope": scope, "warnings": warnings})
}

func (m *Master) updateKey(w http.ResponseWriter, r *http.Request) {
	var body keyEdit
	if err := web.ReadJSON(r, &body); err != nil || body.Scope == "" {
		web.Error(w, http.StatusBadRequest, "scope is required")
		return
	}
	keys, err := m.cpa.APIKeys(r.Context())
	if err != nil {
		web.Error(w, http.StatusBadGateway, err.Error())
		return
	}
	if !slices.ContainsFunc(keys, func(key string) bool { return syncapi.CallerScope(key) == body.Scope }) {
		web.Error(w, http.StatusNotFound, "CPA 里没有这个 API Key")
		return
	}
	warnings := m.applyKeySettings(r.Context(), keys, body.Scope, body)
	if len(warnings) > 0 {
		web.Error(w, http.StatusBadGateway, strings.Join(warnings, "；"))
		return
	}
	_, _ = m.Collect(r.Context(), "修改 API Key")
	web.JSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// applyKeySettings syncs the key list into the plugin, then sets the label,
// groups and plan the page asked for. Failures are returned as warnings: the
// key itself already exists in CPA at this point.
func (m *Master) applyKeySettings(ctx context.Context, keys []string, scope string, body keyEdit) []string {
	var warnings []string
	if err := m.cpa.PluginSyncKeys(ctx, keys); err != nil {
		return append(warnings, "插件未同步到新 Key："+err.Error())
	}
	if body.Label != nil {
		if err := m.cpa.PluginSetLabel(ctx, scope, strings.TrimSpace(*body.Label)); err != nil {
			warnings = append(warnings, "备注："+err.Error())
		}
	}
	if body.GroupIDs != nil {
		if err := m.cpa.PluginSetKeyGroups(ctx, []string{scope}, *body.GroupIDs); err != nil {
			warnings = append(warnings, "分组："+err.Error())
		}
	}
	if body.PlanID != nil {
		if err := m.cpa.PluginBindPlan(ctx, scope, strings.TrimSpace(*body.PlanID)); err != nil {
			warnings = append(warnings, "订阅："+err.Error())
		}
	}
	return warnings
}

func (m *Master) deleteKey(w http.ResponseWriter, r *http.Request) {
	var body keyEdit
	if err := web.ReadJSON(r, &body); err != nil || body.Scope == "" {
		web.Error(w, http.StatusBadRequest, "scope is required")
		return
	}
	ctx := r.Context()
	keys, err := m.cpa.APIKeys(ctx)
	if err != nil {
		web.Error(w, http.StatusBadGateway, err.Error())
		return
	}
	var removed string
	next := slices.DeleteFunc(append([]string{}, keys...), func(key string) bool {
		if syncapi.CallerScope(key) == body.Scope {
			removed = key
			return true
		}
		return false
	})
	if removed == "" {
		web.Error(w, http.StatusNotFound, "CPA 里没有这个 API Key")
		return
	}
	if err := m.cpa.PutAPIKeys(ctx, next); err != nil {
		web.Error(w, http.StatusBadGateway, err.Error())
		return
	}
	_ = m.cpa.PluginSyncKeys(ctx, next)
	m.events.Add("info", "管理页删除 API Key %s", syncapi.PreviewKey(removed))
	_, _ = m.Collect(ctx, "删除 API Key")
	web.JSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// adminRevealKey returns one key in plaintext so the admin can hand it out.
func (m *Master) adminRevealKey(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		web.Error(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	var body keyEdit
	if err := web.ReadJSON(r, &body); err != nil || body.Scope == "" {
		web.Error(w, http.StatusBadRequest, "scope is required")
		return
	}
	keys, err := m.cpa.APIKeys(r.Context())
	if err != nil {
		web.Error(w, http.StatusBadGateway, err.Error())
		return
	}
	for _, key := range keys {
		if syncapi.CallerScope(key) == body.Scope {
			web.JSON(w, http.StatusOK, map[string]string{"key": key})
			return
		}
	}
	web.Error(w, http.StatusNotFound, fmt.Sprintf("CPA 里没有 %s", body.Scope))
}
