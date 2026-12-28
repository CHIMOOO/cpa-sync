package master

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/CHIMOOO/cpa-sync/internal/cpa"
	"github.com/CHIMOOO/cpa-sync/internal/web"
)

type accountChange struct {
	Ref    string `json:"ref"`
	Action string `json:"action"`
}

type groupAccountBatch struct {
	GroupIDs []string        `json:"group_ids"`
	Changes  []accountChange `json:"changes"`
}

type groupRulePatch struct {
	ID   string                     `json:"id"`
	Rule map[string]json.RawMessage `json:"rule"`
}

// PATCH replaces the whole rule. Keep every field except the two direct
// account lists verbatim, including fields added by newer plugins.
func (g groupRulePatch) apply(changes []accountChange, actions map[string]string) (bool, error) {
	if g.Rule == nil {
		return false, errors.New("读不到分组规则，请刷新")
	}
	changed := false
	for field, action := range map[string]string{"credential_ids": "allow", "denied_credential_ids": "deny"} {
		var before []string
		if raw := g.Rule[field]; raw != nil {
			if err := json.Unmarshal(raw, &before); err != nil {
				return false, errors.New("分组的账号列表格式不正确")
			}
		}
		// Keep existing entries in order so retrying a batch is a no-op.
		after := make([]string, 0, len(before))
		kept := make(map[string]bool, len(before))
		for _, ref := range before {
			if want := actions[ref]; want == "" || want == action {
				after = append(after, ref)
				kept[ref] = true
			}
		}
		for _, change := range changes {
			if change.Action == action && !kept[change.Ref] {
				after = append(after, change.Ref)
			}
		}
		if !slices.Equal(before, after) {
			g.Rule[field], _ = json.Marshal(after)
			changed = true
		}
	}
	return changed, nil
}

func (m *Master) adminBatchGroupAccounts(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		web.Error(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	var body groupAccountBatch
	if err := web.ReadJSON(r, &body); err != nil || len(body.GroupIDs) == 0 || len(body.Changes) == 0 {
		web.Error(w, http.StatusBadRequest, "请选择分组和要调整的账号")
		return
	}
	actions := make(map[string]string, len(body.Changes))
	for _, change := range body.Changes {
		if strings.TrimSpace(change.Ref) == "" || actions[change.Ref] != "" ||
			(change.Action != "allow" && change.Action != "deny" && change.Action != "clear") {
			web.Error(w, http.StatusBadRequest, "每个账号只能选择一种操作：可用、禁用或取消勾选")
			return
		}
		actions[change.Ref] = change.Action
	}

	// No scheduled or manual collect may publish a half-finished batch.
	m.collectMu.Lock()
	defer m.collectMu.Unlock()
	var current struct {
		Groups []groupRulePatch `json:"groups"`
	}
	if err := m.cpa.PluginGet(r.Context(), "/groups", &current); err != nil {
		writePluginError(w, err, translatePlugin)
		return
	}
	groups := make(map[string]groupRulePatch, len(current.Groups))
	for _, g := range current.Groups {
		groups[g.ID] = g
	}
	var patches []groupRulePatch
	for _, id := range body.GroupIDs {
		g, ok := groups[id]
		if !ok || id == "" {
			web.Error(w, http.StatusBadRequest, "分组不存在或重复，请刷新后重选")
			return
		}
		delete(groups, id)
		changed, err := g.apply(body.Changes, actions)
		if err != nil {
			web.Error(w, http.StatusBadGateway, err.Error())
			return
		}
		if changed {
			patches = append(patches, g)
		}
	}
	if len(patches) > 0 && slices.ContainsFunc(body.Changes, func(c accountChange) bool { return c.Action != "clear" }) {
		known, err := m.credentialRefs(r.Context())
		if err != nil {
			writePluginError(w, err, translatePlugin)
			return
		}
		for ref, action := range actions {
			// Retired accounts can still be cleared.
			if action != "clear" && !known[ref] {
				web.Error(w, http.StatusBadRequest, "选的账号在主端 CPA 里已经不存在，请刷新后重选")
				return
			}
		}
	}

	// Finish after a tab closes, but don't block collection for a full CPA
	// timeout per group if the host goes away during a batch.
	ctx := context.WithoutCancel(r.Context())
	writeCtx, cancel := context.WithTimeout(ctx, max(2*time.Minute, m.cfg.CPA.Timeout.D()))
	defer cancel()
	updated := 0
	failed := map[string]string{}
	for _, patch := range patches {
		if writeCtx.Err() != nil {
			failed[patch.ID] = "批量操作超时，该组尚未提交，请重试"
			continue
		}
		raw, err := json.Marshal(patch)
		if err == nil {
			_, err = m.cpa.PluginDo(writeCtx, http.MethodPatch, "/groups", nil, raw)
		}
		if err != nil {
			var httpErr *cpa.HTTPError
			if errors.As(err, &httpErr) {
				failed[patch.ID] = translatePlugin(httpErr.Message())
			} else {
				failed[patch.ID] = err.Error()
			}
			continue
		}
		updated++
	}
	warning := ""
	if len(patches) > 0 {
		m.events.Add("info", "管理页批量调整分组账号：更新 %d 个分组，失败 %d 个", updated, len(failed))
		if _, err := m.collectLocked(ctx, "批量调整分组账号"); err != nil {
			warning = "暂时无法生成同步版本，主端将自动重试：" + err.Error()
		}
	}
	web.JSON(w, http.StatusOK, map[string]any{"updated": updated, "failed": failed, "warning": warning})
}

func (m *Master) credentialRefs(ctx context.Context) (map[string]bool, error) {
	var inventory struct {
		Credentials []struct {
			Ref           string `json:"ref"`
			ConnectionRef string `json:"connection_ref"`
		} `json:"credentials"`
	}
	if err := m.cpa.PluginGet(ctx, "/credentials", &inventory); err != nil {
		return nil, err
	}
	known := map[string]bool{}
	for _, c := range inventory.Credentials {
		known[c.Ref], known[c.ConnectionRef] = true, true
	}
	return known, nil
}
