package master

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/CHIMOOO/cpa-sync/internal/syncapi"
	"github.com/CHIMOOO/cpa-sync/internal/web"
)

const maxBatchKeys = 500

type batchEntry struct {
	// Key is generated when empty.
	Key   string `json:"key"`
	Label string `json:"label"`
}

type batchRequest struct {
	Entries  []batchEntry `json:"entries"`
	GroupIDs []string     `json:"group_ids"`
	PlanID   string       `json:"plan_id"`
}

// adminBatchKeys adds many API keys at once, all with the same groups and
// plan. Keys CPA already holds are skipped and keep their settings.
func (m *Master) adminBatchKeys(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		web.Error(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	var body batchRequest
	if err := web.ReadJSON(r, &body); err != nil {
		web.Error(w, http.StatusBadRequest, err.Error())
		return
	}
	body.PlanID = strings.TrimSpace(body.PlanID)
	if len(body.Entries) == 0 {
		web.Error(w, http.StatusBadRequest, "没有要添加的 API Key")
		return
	}
	if len(body.Entries) > maxBatchKeys {
		web.Error(w, http.StatusBadRequest, fmt.Sprintf("一次最多添加 %d 个 API Key", maxBatchKeys))
		return
	}
	for i := range body.Entries {
		entry := &body.Entries[i]
		entry.Key, entry.Label = strings.TrimSpace(entry.Key), strings.TrimSpace(entry.Label)
		if entry.Key == "" {
			entry.Key = web.RandomToken("sk-", 24)
		}
		if err := validKey(entry.Key); err != nil {
			web.Error(w, http.StatusBadRequest, fmt.Sprintf("第 %d 个：%v", i+1, err))
			return
		}
	}
	// Checked before anything is written: a key without its groups may be
	// able to use accounts it should not.
	if err := m.checkBatchTargets(r.Context(), body.GroupIDs, body.PlanID); err != nil {
		web.Error(w, http.StatusBadRequest, err.Error())
		return
	}
	keys, err := m.cpa.APIKeys(r.Context())
	if err != nil {
		web.Error(w, http.StatusBadGateway, err.Error())
		return
	}
	seen := make(map[string]bool, len(keys)+len(body.Entries))
	for _, key := range keys {
		seen[strings.TrimSpace(key)] = true
	}
	next := slices.Clone(keys)
	created, skipped := []batchEntry{}, []string{}
	for _, entry := range body.Entries {
		if seen[entry.Key] {
			skipped = append(skipped, entry.Key)
			continue
		}
		seen[entry.Key] = true
		next = append(next, entry.Key)
		created = append(created, entry)
	}
	warnings := []string{}
	if len(created) > 0 {
		// Closing the page must not leave keys without their groups.
		ctx := context.WithoutCancel(r.Context())
		if err := m.cpa.PutAPIKeys(ctx, next); err != nil {
			web.Error(w, http.StatusBadGateway, err.Error())
			return
		}
		warnings = append(warnings, m.applyBatchSettings(ctx, next, created, body.GroupIDs, body.PlanID)...)
		m.events.Add("info", "管理页批量新增 %d 个 API Key", len(created))
		_, _ = m.Collect(ctx, "批量新增 API Key")
	}
	web.JSON(w, http.StatusOK, map[string]any{"created": created, "skipped": skipped, "warnings": warnings})
}

func (m *Master) checkBatchTargets(ctx context.Context, groupIDs []string, planID string) error {
	if len(groupIDs) == 0 && planID == "" {
		return nil
	}
	_, groups, plans, err := m.pluginState(ctx)
	if err != nil {
		return fmt.Errorf("读取插件失败，不能设置分组和订阅，没有添加任何 Key：%w", err)
	}
	exclusive := map[string]bool{}
	for _, id := range groupIDs {
		i := slices.IndexFunc(groups, func(g pluginGroup) bool { return g.ID == id })
		if i < 0 {
			return errors.New("选的分组不存在，可能已被删除，请刷新")
		}
		if groups[i].RoutingMode == "exclusive" && !groups[i].Disabled {
			exclusive[id] = true
		}
	}
	if len(exclusive) > 1 {
		return errors.New("一个 Key 最多只能属于一个启用的「唯一」分组")
	}
	if planID != "" && !slices.ContainsFunc(plans, func(p pluginPlan) bool { return p.ID == planID }) {
		return errors.New("选的订阅计划不存在，可能已被删除，请刷新")
	}
	return nil
}

// applyBatchSettings sets groups first, in one request, then each key's plan
// and label. The keys already exist in CPA, so failures become warnings.
func (m *Master) applyBatchSettings(ctx context.Context, keys []string, created []batchEntry, groupIDs []string, planID string) []string {
	if err := m.cpa.PluginSyncKeys(ctx, keys); err != nil {
		return []string{"Key 已添加，但插件没有同步到，分组、订阅和备注都没有设置：" + err.Error()}
	}
	var warnings []string
	scopes := make([]string, len(created))
	for i, entry := range created {
		scopes[i] = syncapi.CallerScope(entry.Key)
	}
	if len(groupIDs) > 0 {
		if err := m.cpa.PluginSetKeyGroups(ctx, scopes, groupIDs); err != nil {
			warnings = append(warnings, "Key 已添加，但分组没有设置："+err.Error())
		}
	}
	each := func(what string, set func(i int) error) {
		failed := 0
		var first error
		for i := range created {
			if err := set(i); err != nil {
				if failed++; first == nil {
					first = err
				}
			}
		}
		if failed > 0 {
			warnings = append(warnings, fmt.Sprintf("%d 个 Key 的%s没有设置：%v", failed, what, first))
		}
	}
	if planID != "" {
		each("订阅", func(i int) error { return m.cpa.PluginBindPlan(ctx, scopes[i], planID) })
	}
	each("备注", func(i int) error {
		if created[i].Label == "" {
			return nil
		}
		return m.cpa.PluginSetLabel(ctx, scopes[i], created[i].Label)
	})
	return warnings
}
