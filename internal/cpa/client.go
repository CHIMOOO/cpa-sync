// Package cpa talks to one CLIProxyAPI through its Management API, and to the
// cpa-team-manager plugin's routes under it.
package cpa

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// ErrPluginSyncUnsupported means the plugin is missing, disabled or older than
// the version that added /sync/export and /sync/import.
var ErrPluginSyncUnsupported = errors.New("the cpa-team-manager plugin on this CPA has no configuration sync routes; install a version that provides /sync/export and /sync/import and enable it")

type HTTPError struct {
	Method string
	Path   string
	Status int
	Body   string
}

func (e *HTTPError) Error() string {
	body := strings.TrimSpace(e.Body)
	if len(body) > 600 {
		body = body[:600] + "…"
	}
	var parsed struct {
		Error   any    `json:"error"`
		Message string `json:"message"`
	}
	if json.Unmarshal([]byte(body), &parsed) == nil {
		switch value := parsed.Error.(type) {
		case string:
			if parsed.Message != "" {
				body = value + ": " + parsed.Message
			} else {
				body = value
			}
		case map[string]any:
			if message, ok := value["message"].(string); ok {
				body = message
			}
		}
	}
	hint := ""
	switch e.Status {
	case http.StatusUnauthorized:
		hint = " (check cpa.management_key)"
	case http.StatusForbidden:
		hint = " (CPA refuses remote management: run cpa-sync on the same host, or set management.allow-remote: true)"
	}
	return fmt.Sprintf("CPA %s %s: HTTP %d%s: %s", e.Method, e.Path, e.Status, hint, body)
}

type Client struct {
	BaseURL  string
	Key      string
	PluginID string
	HTTP     *http.Client
}

func New(baseURL, key, pluginID string, timeout time.Duration) *Client {
	return &Client{
		BaseURL:  strings.TrimRight(baseURL, "/"),
		Key:      key,
		PluginID: pluginID,
		HTTP:     &http.Client{Timeout: timeout},
	}
}

func (c *Client) pluginPath(suffix string) string {
	return "/v0/management/plugins/" + url.PathEscape(c.PluginID) + suffix
}

func (c *Client) do(ctx context.Context, method, path string, body []byte, contentType string) ([]byte, http.Header, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, reader)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.Key)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("CPA %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, nil, fmt.Errorf("CPA %s %s: %w", method, path, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return raw, resp.Header, &HTTPError{Method: method, Path: path, Status: resp.StatusCode, Body: string(raw)}
	}
	return raw, resp.Header, nil
}

func (c *Client) doJSON(ctx context.Context, method, path string, in, out any) error {
	var body []byte
	if in != nil {
		var err error
		if body, err = json.Marshal(in); err != nil {
			return err
		}
	}
	raw, _, err := c.do(ctx, method, path, body, "application/json")
	if err != nil {
		return err
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("CPA %s %s: unexpected response: %w", method, path, err)
		}
	}
	return nil
}

// ConfigYAML returns config.yaml exactly as stored, comments included.
func (c *Client) ConfigYAML(ctx context.Context) ([]byte, error) {
	raw, _, err := c.do(ctx, http.MethodGet, "/v0/management/config.yaml", nil, "")
	return raw, err
}

// PutConfigYAML validates and saves config.yaml; CPA reloads it.
func (c *Client) PutConfigYAML(ctx context.Context, data []byte) error {
	_, _, err := c.do(ctx, http.MethodPut, "/v0/management/config.yaml", data, "application/yaml")
	return err
}

// APIKeys returns the client API keys CPA has loaded.
func (c *Client) APIKeys(ctx context.Context) ([]string, error) {
	var body map[string]any
	if err := c.doJSON(ctx, http.MethodGet, "/v0/management/api-keys", nil, &body); err != nil {
		return nil, err
	}
	raw, ok := body["api-keys"]
	if access, isMap := body["access"].(map[string]any); isMap {
		if value, exists := access["api-keys"]; exists {
			raw, ok = value, true
		}
	}
	if !ok || raw == nil {
		return []string{}, nil
	}
	list, isList := raw.([]any)
	if !isList {
		return nil, errors.New("CPA returned an unexpected API key list")
	}
	keys := make([]string, 0, len(list))
	for _, item := range list {
		text, isText := item.(string)
		if !isText {
			return nil, errors.New("CPA returned an unexpected API key list")
		}
		if strings.TrimSpace(text) != "" {
			keys = append(keys, text)
		}
	}
	return keys, nil
}

// PutAPIKeys replaces the client API key list.
func (c *Client) PutAPIKeys(ctx context.Context, keys []string) error {
	if keys == nil {
		keys = []string{}
	}
	return c.doJSON(ctx, http.MethodPut, "/v0/management/api-keys", keys, nil)
}

// PluginInfo is one entry of CPA's plugin list.
type PluginInfo struct {
	ID      string `json:"id"`
	Version string `json:"version"`
	Enabled bool   `json:"enabled"`
	Loaded  bool   `json:"loaded"`
}

// Plugin returns what CPA reports about the configured plugin, if anything.
func (c *Client) Plugin(ctx context.Context) (*PluginInfo, error) {
	var body any
	if err := c.doJSON(ctx, http.MethodGet, "/v0/management/plugins", nil, &body); err != nil {
		return nil, err
	}
	var items []any
	switch typed := body.(type) {
	case []any:
		items = typed
	case map[string]any:
		for _, field := range []string{"plugins", "items", "data"} {
			if list, ok := typed[field].([]any); ok {
				items = list
				break
			}
		}
	}
	for _, item := range items {
		entry, ok := item.(map[string]any)
		if !ok {
			continue
		}
		id := firstString(entry, "id", "ID", "plugin_id", "name")
		if !strings.EqualFold(id, c.PluginID) {
			continue
		}
		info := &PluginInfo{ID: id, Version: firstString(entry, "version", "Version")}
		if meta, ok := entry["metadata"].(map[string]any); ok && info.Version == "" {
			info.Version = firstString(meta, "version", "Version")
		}
		info.Enabled, _ = entry["enabled"].(bool)
		info.Loaded, _ = entry["registered"].(bool)
		return info, nil
	}
	return nil, nil
}

func firstString(m map[string]any, keys ...string) string {
	for _, key := range keys {
		if value, ok := m[key].(string); ok && value != "" {
			return value
		}
	}
	return ""
}

// PluginExport returns the plugin's configuration document.
func (c *Client) PluginExport(ctx context.Context) (json.RawMessage, error) {
	raw, _, err := c.do(ctx, http.MethodGet, c.pluginPath("/sync/export"), nil, "")
	if err != nil {
		var httpErr *HTTPError
		if errors.As(err, &httpErr) && (httpErr.Status == http.StatusNotFound || httpErr.Status == http.StatusMethodNotAllowed) {
			return nil, ErrPluginSyncUnsupported
		}
		return nil, err
	}
	if !json.Valid(raw) {
		return nil, errors.New("plugin returned an invalid configuration document")
	}
	return raw, nil
}

// ImportResult is the plugin's summary of an import.
type ImportResult struct {
	Applied  []string        `json:"applied"`
	Billing  json.RawMessage `json:"billing,omitempty"`
	Warnings []string        `json:"warnings"`
}

func (c *Client) PluginImport(ctx context.Context, document []byte) (*ImportResult, error) {
	raw, _, err := c.do(ctx, http.MethodPut, c.pluginPath("/sync/import"), document, "application/json")
	if err != nil {
		var httpErr *HTTPError
		if errors.As(err, &httpErr) && (httpErr.Status == http.StatusNotFound || httpErr.Status == http.StatusMethodNotAllowed) {
			return nil, ErrPluginSyncUnsupported
		}
		return nil, err
	}
	var result ImportResult
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, fmt.Errorf("plugin import: unexpected response: %w", err)
	}
	return &result, nil
}

// PluginSyncKeys tells the plugin which API keys CPA holds, exactly as the
// plugin's own page does after reading CPA's configuration.
func (c *Client) PluginSyncKeys(ctx context.Context, keys []string) error {
	if keys == nil {
		keys = []string{}
	}
	return c.doJSON(ctx, http.MethodPost, c.pluginPath("/keys/sync"),
		map[string]any{"keys": keys, "allow_empty": len(keys) == 0}, nil)
}

func (c *Client) PluginSetLabel(ctx context.Context, scope, label string) error {
	return c.doJSON(ctx, http.MethodPost, c.pluginPath("/keys/label"), map[string]any{"scope": scope, "label": label}, nil)
}

func (c *Client) PluginSetKeyGroups(ctx context.Context, scope string, groupIDs []string) error {
	if groupIDs == nil {
		groupIDs = []string{}
	}
	return c.doJSON(ctx, http.MethodPut, c.pluginPath("/keys/groups"),
		map[string]any{"scopes": []string{scope}, "group_ids": groupIDs, "mode": "replace"}, nil)
}

func (c *Client) PluginBindPlan(ctx context.Context, scope, planID string) error {
	if planID == "" {
		return c.doJSON(ctx, http.MethodPost, c.pluginPath("/keys/unbind"), map[string]any{"scope": scope}, nil)
	}
	return c.doJSON(ctx, http.MethodPost, c.pluginPath("/keys/bind"), map[string]any{"scope": scope, "plan_id": planID}, nil)
}

// PluginGet reads one of the plugin's management routes.
func (c *Client) PluginGet(ctx context.Context, suffix string, out any) error {
	return c.doJSON(ctx, http.MethodGet, c.pluginPath(suffix), nil, out)
}
