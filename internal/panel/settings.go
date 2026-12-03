// Package panel holds admin handlers shared by the master and the follower.
package panel

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/CHIMOOO/cpa-sync/internal/config"
	"github.com/CHIMOOO/cpa-sync/internal/cpa"
	"github.com/CHIMOOO/cpa-sync/internal/state"
	"github.com/CHIMOOO/cpa-sync/internal/web"
)

// Settings lets the page read and change this server's CPA address and
// management key, the login password and, on the master, what is shared with
// key users.
type Settings struct {
	Cfg    *config.Config
	CPA    *cpa.Client
	Events *state.Events
	// Changed runs after the CPA address or key changed.
	Changed func()
}

type settingsView struct {
	Mode          string        `json:"mode"`
	ConfigPath    string        `json:"config_path"`
	CPAURL        string        `json:"cpa_url"`
	CPAKey        string        `json:"cpa_key"`
	CPAConfigured bool          `json:"cpa_configured"`
	Share         *config.Share `json:"share,omitempty"`
}

type settingsEdit struct {
	CPAURL        *string       `json:"cpa_url"`
	CPAKey        *string       `json:"cpa_key"`
	Force         bool          `json:"force"`
	Share         *config.Share `json:"share"`
	AdminPassword *string       `json:"admin_password"`
}

func (s *Settings) Handle(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		web.JSON(w, http.StatusOK, s.view())
	case http.MethodPut:
		s.update(w, r)
	default:
		web.Error(w, http.StatusMethodNotAllowed, "GET or PUT only")
	}
}

func (s *Settings) view() settingsView {
	baseURL, key := s.Cfg.CPAEndpoint()
	view := settingsView{
		Mode: s.Cfg.Mode, ConfigPath: s.Cfg.Path(),
		CPAURL: baseURL, CPAKey: key, CPAConfigured: baseURL != "" && key != "",
	}
	if s.Cfg.Mode == config.ModeMaster {
		share := s.Cfg.ShareSettings()
		view.Share = &share
	}
	return view
}

func (s *Settings) update(w http.ResponseWriter, r *http.Request) {
	var body settingsEdit
	if err := web.ReadJSON(r, &body); err != nil {
		web.Error(w, http.StatusBadRequest, err.Error())
		return
	}
	if s.Cfg.Mode != config.ModeMaster {
		body.Share = nil
	}
	oldURL, oldKey := s.Cfg.CPAEndpoint()
	newURL, newKey := oldURL, oldKey
	if body.CPAURL != nil {
		newURL = strings.TrimRight(strings.TrimSpace(*body.CPAURL), "/")
		if err := config.CheckURL(newURL); err != nil {
			web.Error(w, http.StatusBadRequest, "CPA 地址"+err.Error())
			return
		}
	}
	if body.CPAKey != nil {
		newKey = strings.TrimSpace(*body.CPAKey)
	}
	cpaChanged := newURL != oldURL || newKey != oldKey
	if cpaChanged && newKey != "" && !body.Force {
		if err := Check(r.Context(), newURL, newKey, s.CPA.PluginID); err != nil {
			web.JSON(w, http.StatusUnprocessableEntity, map[string]any{"error": "连接 CPA 失败：" + err.Error(), "test_failed": true})
			return
		}
	}
	changes := config.Changes{Share: body.Share, AdminPassword: body.AdminPassword}
	if cpaChanged {
		changes.CPAURL, changes.CPAKey = &newURL, &newKey
	}
	if err := s.Cfg.Apply(changes); err != nil {
		web.Error(w, http.StatusBadRequest, err.Error())
		return
	}
	if cpaChanged {
		s.CPA.SetEndpoint(newURL, newKey)
		s.Events.Add("info", "页面上修改了本机 CPA 的连接：%s", newURL)
		if s.Changed != nil {
			go s.Changed()
		}
	}
	if body.AdminPassword != nil {
		s.Events.Add("info", "页面上修改了登录密码")
	}
	web.JSON(w, http.StatusOK, s.view())
}

// Check confirms the address answers CPA's Management API with this key.
func Check(ctx context.Context, baseURL, key, pluginID string) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	client := cpa.New(baseURL, key, pluginID, 15*time.Second)
	if _, err := client.APIKeys(ctx); err != nil {
		var httpErr *cpa.HTTPError
		if errors.As(err, &httpErr) {
			return errors.New(httpErr.Error())
		}
		return err
	}
	return nil
}
