package master

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/CHIMOOO/cpa-sync/internal/cpa"
	"github.com/CHIMOOO/cpa-sync/internal/spend"
	"github.com/CHIMOOO/cpa-sync/internal/web"
)

// pluginProxy forwards the page's group and account edits to the master's
// cpa-team-manager plugin. Followers receive the result with the next revision.
type pluginProxy struct {
	suffix  string
	methods []string
	// readOnly requests never trigger a collect.
	readOnly bool
	// reason names a change in the log and in the new revision.
	reason string
	// tooOld replaces the generic message when the plugin lacks the route;
	// a GET answered with 404 then always means an older plugin.
	tooOld string
	// translate turns the plugin's refusals into Chinese; nil passes them on.
	translate func(string) string
}

var pluginRoutes = map[string]pluginProxy{
	"/groups":         {suffix: "/groups", methods: []string{http.MethodGet, http.MethodPost, http.MethodPatch, http.MethodDelete}, reason: "修改分组规则", translate: translatePlugin},
	"/credentials":    {suffix: "/credentials", methods: []string{http.MethodGet}, readOnly: true, translate: translatePlugin},
	"/routes":         {suffix: "/routes", methods: []string{http.MethodGet}, readOnly: true, translate: translatePlugin},
	"/access-control": {suffix: "/access-control", methods: []string{http.MethodGet, http.MethodPut}, reason: "修改访问控制", translate: translatePlugin},
	"/access-preview": {suffix: "/access-preview", methods: []string{http.MethodPost}, readOnly: true, translate: translatePlugin},
	// Spend cap configuration is synced like the rest of the plugin's settings;
	// the calibration offset is part of it.
	spend.RouteCaps:      {suffix: spend.RouteCaps, methods: []string{http.MethodGet, http.MethodPut}, reason: "修改消费上限", tooOld: spend.TooOld},
	spend.RouteCalibrate: {suffix: spend.RouteCalibrate, methods: []string{http.MethodPost}, reason: "校准消费上限", tooOld: spend.TooOld},
}

func (m *Master) pluginRoute(route pluginProxy) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !slices.Contains(route.methods, r.Method) {
			web.Error(w, http.StatusMethodNotAllowed, "unsupported method")
			return
		}
		var body []byte
		if r.Method == http.MethodPost || r.Method == http.MethodPut || r.Method == http.MethodPatch {
			raw, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
			if err != nil {
				web.Error(w, http.StatusBadRequest, err.Error())
				return
			}
			if len(raw) == 0 {
				raw = []byte("{}")
			}
			body = raw
		}
		query := url.Values{}
		if id := r.URL.Query().Get("id"); id != "" {
			query.Set("id", id)
		}
		if route.suffix == "/groups" && r.Method != http.MethodGet {
			// Don't interleave a single edit with a batch's read-modify-write.
			m.collectMu.Lock()
			defer m.collectMu.Unlock()
		}
		raw, err := m.cpa.PluginDo(r.Context(), r.Method, route.suffix, query, body)
		if err != nil {
			if route.tooOld != "" && routeMissing(err, r.Method == http.MethodGet) {
				web.JSON(w, http.StatusBadGateway, map[string]any{"error": route.tooOld, "unsupported": true})
				return
			}
			writePluginError(w, err, route.translate)
			return
		}
		if r.Method != http.MethodGet && !route.readOnly {
			reason := route.reason
			m.events.Add("info", "管理页%s", reason)
			go func() { _, _ = m.Collect(context.Background(), reason) }()
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(raw)
	}
}

// routeMissing reports a plugin without the route: CPA's "route not found",
// or for reads any 404.
func routeMissing(err error, read bool) bool {
	var httpErr *cpa.HTTPError
	if !errors.As(err, &httpErr) {
		return false
	}
	if httpErr.Status == http.StatusMethodNotAllowed {
		return true
	}
	return httpErr.Status == http.StatusNotFound && (read || strings.Contains(httpErr.Message(), "Management route not found"))
}

// writePluginError passes the plugin's own refusals (bad input, missing
// group) through and reports everything else as a gateway error.
func writePluginError(w http.ResponseWriter, err error, translate func(string) string) {
	var httpErr *cpa.HTTPError
	if errors.As(err, &httpErr) {
		switch {
		case routeMissing(err, false):
			web.JSON(w, http.StatusBadGateway, map[string]any{"error": "主端插件版本太旧，没有这个功能，请升级 cpa-team-manager 插件", "unsupported": true})
		case httpErr.Status == http.StatusUnauthorized || httpErr.Status == http.StatusForbidden:
			web.Error(w, http.StatusBadGateway, httpErr.Error())
		case httpErr.Status >= 400 && httpErr.Status < 500:
			message := httpErr.Message()
			if translate != nil {
				message = translate(message)
			}
			web.Error(w, httpErr.Status, message)
		default:
			web.Error(w, http.StatusBadGateway, httpErr.Error())
		}
		return
	}
	web.Error(w, http.StatusBadGateway, err.Error())
}

// translatePlugin turns the plugin's most common refusals into Chinese.
func translatePlugin(message string) string {
	known := []struct{ part, text string }{
		{"Group name is required", "分组名称不能为空"},
		{"already exists", "已经有同名的分组"},
		{"Upstream credential no longer exists", "选的账号在主端 CPA 里已经不存在，请刷新后重选"},
		{"Group routing mode must be", "分组模式只能是普通、唯一或通用"},
		{"only one enabled exclusive group", "一个 Key 最多只能属于一个启用的「唯一」分组，有 Key 会同时落在两个唯一分组里"},
		{"does not exist", "分组不存在，可能已被删除，请刷新"},
	}
	for _, item := range known {
		if strings.Contains(message, item.part) {
			return item.text
		}
	}
	return message
}
