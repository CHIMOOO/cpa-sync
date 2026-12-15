// Package config loads cpa-sync's own settings file.
package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/CHIMOOO/cpa-sync/internal/secure"
	"github.com/CHIMOOO/cpa-sync/internal/yamlx"
)

const (
	ModeMaster   = "master"
	ModeFollower = "follower"

	DefaultPluginID = "cpa-team-manager"

	DefaultSpendInterval = 10 * time.Second
)

// Duration accepts Go duration strings such as "15s" or "5m" in YAML.
type Duration time.Duration

func (d *Duration) UnmarshalYAML(node *yaml.Node) error {
	parsed, err := time.ParseDuration(strings.TrimSpace(node.Value))
	if err != nil {
		return fmt.Errorf("invalid duration %q", node.Value)
	}
	*d = Duration(parsed)
	return nil
}

func (d Duration) MarshalYAML() (any, error) { return time.Duration(d).String(), nil }
func (d Duration) D() time.Duration          { return time.Duration(d) }

type Config struct {
	// Mode is master on the server that owns the configuration and follower on
	// servers that copy it.
	Mode string `yaml:"mode"`
	// NodeName identifies this server in logs and on the master's page.
	NodeName string `yaml:"node_name"`
	Listen   string `yaml:"listen"`
	DataDir  string `yaml:"data_dir"`
	// AdminPassword protects the web page and its API.
	AdminPassword string `yaml:"admin_password"`
	// SyncSecret is shared by the master and every follower.
	SyncSecret string `yaml:"sync_secret"`
	// SpendInterval is how often the relays exchange the spend of the
	// plugin's account spend caps; 0 turns the exchange off. Nil (an older
	// settings file) means DefaultSpendInterval.
	SpendInterval *Duration `yaml:"spend_interval"`
	TLS           TLS       `yaml:"tls"`

	CPA      CPA      `yaml:"cpa"`
	Share    Share    `yaml:"share"`
	Master   Master   `yaml:"master"`
	Follower Follower `yaml:"follower"`

	path string
	// mu guards the settings the web page can change while running:
	// AdminPassword, CPA.BaseURL, CPA.ManagementKey and Share.
	mu sync.RWMutex
}

// Share is what the master's page shows next to the API keys and copies to
// the people who use them. It is not synced to followers.
type Share struct {
	// SiteURL is the address users call, e.g. https://ai.example.com.
	SiteURL string `yaml:"site_url" json:"site_url"`
	// StatsURL is a usage page such as CPA Usage Keeper where users look up
	// their own key; StatsPassword is its admin password, for the admin only.
	StatsURL      string `yaml:"stats_url" json:"stats_url"`
	StatsPassword string `yaml:"stats_password" json:"stats_password"`
}

type TLS struct {
	Cert string `yaml:"cert"`
	Key  string `yaml:"key"`
}

type CPA struct {
	// BaseURL of this server's CLIProxyAPI, usually on localhost.
	BaseURL string `yaml:"base_url"`
	// ManagementKey is the plaintext management key (remote-management.secret-key / management.secret-key).
	ManagementKey string   `yaml:"management_key"`
	PluginID      string   `yaml:"plugin_id"`
	Timeout       Duration `yaml:"timeout"`
}

type Master struct {
	CollectInterval Duration `yaml:"collect_interval"`
	KeepRevisions   int      `yaml:"keep_revisions"`
	// Strip lists settings removed before followers receive the configuration.
	Strip []string `yaml:"strip"`
	// PublicURL is how followers reach this master; it is shown in the
	// follower install command. Empty uses the address the browser used.
	PublicURL string `yaml:"public_url"`
}

type Follower struct {
	MasterURL string `yaml:"master_url"`
	// PollTimeout is how long one request waits for a new revision.
	PollTimeout Duration `yaml:"poll_timeout"`
	// RecheckInterval re-applies the current revision to undo local drift.
	RecheckInterval Duration `yaml:"recheck_interval"`
	// KeepLocal lists CPA settings this server keeps instead of the master's.
	KeepLocal []string `yaml:"keep_local"`
	// PluginKeepFields are fields of the plugin's CPA settings kept local.
	PluginKeepFields []string `yaml:"plugin_keep_fields"`
	SyncCPAConfig    *bool    `yaml:"sync_cpa_config"`
	SyncPlugin       *bool    `yaml:"sync_plugin"`
	// PluginSections limits which plugin sections are imported; empty is all.
	PluginSections []string `yaml:"plugin_sections"`
	// AllowEmptyKeys permits a revision that would remove every API key.
	AllowEmptyKeys bool `yaml:"allow_empty_keys"`
	// DryRun computes and reports changes without writing to CPA.
	DryRun                bool `yaml:"dry_run"`
	KeepBackups           int  `yaml:"keep_backups"`
	InsecureSkipTLSVerify bool `yaml:"insecure_skip_tls_verify"`
}

// DefaultStrip removes settings that only make sense on the master: its
// management secret, deployment ID and TLS files.
var DefaultStrip = []string{
	"management|remote-management",
	"server.server-id",
	"server.tls|tls",
}

// DefaultKeepLocal keeps what differs per deployment. Alternative spellings of
// CPA's legacy and v8 layouts are listed together so a follower on either
// layout keeps its value.
var DefaultKeepLocal = []string{
	"server.server-id",
	"host|server.host",
	"port|server.port",
	"tls|server.tls",
	"remote-management|management",
	"auth-dir|oauth.auth-dir",
	"proxy-url|requests.proxy-url",
	"server.trusted-proxies",
	"server.discovery",
	"server.kv-store",
	"server.github-token",
	"logging-to-file|observability.logs",
	"logs-max-total-size-mb",
	"error-logs-max-files",
	"pprof|observability.pprof",
	"plugins.enabled",
	"plugins.dir",
	"plugins.store-sources",
}

var DefaultPluginKeepFields = []string{"state_file"}

func (c *Config) Path() string { return c.path }

func Load(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var cfg Config
	decoder := yaml.NewDecoder(strings.NewReader(string(raw)))
	decoder.KnownFields(true)
	if err := decoder.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	cfg.path = path
	cfg.applyDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &cfg, nil
}

func (c *Config) applyDefaults() {
	c.Mode = strings.ToLower(strings.TrimSpace(c.Mode))
	if c.NodeName == "" {
		if host, err := os.Hostname(); err == nil {
			c.NodeName = host
		} else {
			c.NodeName = c.Mode
		}
	}
	if c.Listen == "" {
		c.Listen = ":8320"
	}
	if c.DataDir == "" {
		c.DataDir = "data"
	}
	if !filepath.IsAbs(c.DataDir) && c.path != "" {
		c.DataDir = filepath.Join(filepath.Dir(c.path), c.DataDir)
	}
	if c.CPA.BaseURL == "" {
		c.CPA.BaseURL = "http://127.0.0.1:8317"
	}
	c.CPA.BaseURL = strings.TrimRight(c.CPA.BaseURL, "/")
	if c.CPA.PluginID == "" {
		c.CPA.PluginID = DefaultPluginID
	}
	if c.CPA.Timeout == 0 {
		c.CPA.Timeout = Duration(60 * time.Second)
	}
	if c.SpendInterval == nil {
		every := Duration(DefaultSpendInterval)
		c.SpendInterval = &every
	}
	if c.Master.CollectInterval == 0 {
		c.Master.CollectInterval = Duration(15 * time.Second)
	}
	if c.Master.KeepRevisions == 0 {
		c.Master.KeepRevisions = 200
	}
	if c.Master.Strip == nil {
		c.Master.Strip = append([]string{}, DefaultStrip...)
	}
	c.Follower.MasterURL = strings.TrimRight(c.Follower.MasterURL, "/")
	if c.Follower.PollTimeout == 0 {
		c.Follower.PollTimeout = Duration(55 * time.Second)
	}
	if c.Follower.RecheckInterval == 0 {
		c.Follower.RecheckInterval = Duration(5 * time.Minute)
	}
	if c.Follower.KeepLocal == nil {
		c.Follower.KeepLocal = append([]string{}, DefaultKeepLocal...)
	}
	if c.Follower.PluginKeepFields == nil {
		c.Follower.PluginKeepFields = append([]string{}, DefaultPluginKeepFields...)
	}
	if c.Follower.KeepBackups == 0 {
		c.Follower.KeepBackups = 30
	}
}

func (c *Config) Validate() error {
	var problems []string
	switch c.Mode {
	case ModeMaster, ModeFollower:
	default:
		problems = append(problems, "mode 只能是 master 或 follower")
	}
	if _, err := secure.Derive(c.SyncSecret); err != nil {
		problems = append(problems, err.Error())
	}
	if len(strings.TrimSpace(c.AdminPassword)) < 8 {
		problems = append(problems, "admin_password 至少 8 个字符")
	}
	if err := CheckURL(c.CPA.BaseURL); err != nil {
		problems = append(problems, "cpa.base_url "+err.Error())
	}
	if c.Mode == ModeFollower {
		if u, err := url.Parse(c.Follower.MasterURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			problems = append(problems, "follower.master_url 必须是主端的 http(s) 地址")
		}
	}
	if (c.TLS.Cert == "") != (c.TLS.Key == "") {
		problems = append(problems, "tls.cert 和 tls.key 要同时填写")
	}
	if c.SpendInterval != nil && c.SpendInterval.D() < 0 {
		problems = append(problems, "spend_interval 不能是负数（0 表示关闭）")
	}
	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "; "))
	}
	return nil
}

// CheckURL accepts an http(s) address with a host.
func CheckURL(value string) error {
	u, err := url.Parse(strings.TrimSpace(value))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return errors.New("必须是 http:// 或 https:// 开头的地址")
	}
	return nil
}

// CPAEndpoint returns this server's CPA address and management key.
func (c *Config) CPAEndpoint() (baseURL, key string) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.CPA.BaseURL, c.CPA.ManagementKey
}

// SpendEvery is the spend exchange interval; 0 means off.
func (c *Config) SpendEvery() time.Duration {
	if c.SpendInterval == nil {
		return DefaultSpendInterval
	}
	return c.SpendInterval.D()
}

func (c *Config) Password() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.AdminPassword
}

func (c *Config) ShareSettings() Share {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.Share
}

// Changes are the settings the web page can edit. Nil fields stay as they are.
type Changes struct {
	CPAURL        *string
	CPAKey        *string
	AdminPassword *string
	Share         *Share
}

// Apply validates changes, writes them into the settings file (keeping its
// comments) and then into the running configuration.
func (c *Config) Apply(changes Changes) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	cpaURL, cpaKey, password, share := c.CPA.BaseURL, c.CPA.ManagementKey, c.AdminPassword, c.Share
	type edit struct {
		path  []string
		value string
	}
	var edits []edit
	if changes.CPAURL != nil {
		cpaURL = strings.TrimRight(strings.TrimSpace(*changes.CPAURL), "/")
		if err := CheckURL(cpaURL); err != nil {
			return errors.New("CPA 地址" + err.Error())
		}
		edits = append(edits, edit{[]string{"cpa", "base_url"}, cpaURL})
	}
	if changes.CPAKey != nil {
		cpaKey = strings.TrimSpace(*changes.CPAKey)
		edits = append(edits, edit{[]string{"cpa", "management_key"}, cpaKey})
	}
	if changes.AdminPassword != nil {
		password = *changes.AdminPassword
		if len(strings.TrimSpace(password)) < 8 {
			return errors.New("登录密码至少 8 个字符")
		}
		edits = append(edits, edit{[]string{"admin_password"}, password})
	}
	if changes.Share != nil {
		share = Share{
			SiteURL:       strings.TrimRight(strings.TrimSpace(changes.Share.SiteURL), "/"),
			StatsURL:      strings.TrimSpace(changes.Share.StatsURL),
			StatsPassword: strings.TrimSpace(changes.Share.StatsPassword),
		}
		for _, value := range []string{share.SiteURL, share.StatsURL} {
			if value != "" {
				if err := CheckURL(value); err != nil {
					return errors.New(value + " " + err.Error())
				}
			}
		}
		edits = append(edits,
			edit{[]string{"share", "site_url"}, share.SiteURL},
			edit{[]string{"share", "stats_url"}, share.StatsURL},
			edit{[]string{"share", "stats_password"}, share.StatsPassword})
	}
	if len(edits) == 0 {
		return nil
	}
	if c.path != "" {
		raw, err := os.ReadFile(c.path)
		if err != nil {
			return err
		}
		root, err := yamlx.Parse(raw)
		if err != nil {
			return fmt.Errorf("%s: %w", c.path, err)
		}
		for _, e := range edits {
			yamlx.Set(root, e.path, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: e.value, Style: yaml.DoubleQuotedStyle})
		}
		out, err := yamlx.Encode(root)
		if err != nil {
			return err
		}
		if err := writeFile(c.path, out); err != nil {
			return fmt.Errorf("写入配置文件 %s 失败（这个文件需要能被 cpa-sync 写入）：%w", c.path, err)
		}
	}
	c.CPA.BaseURL, c.CPA.ManagementKey, c.AdminPassword, c.Share = cpaURL, cpaKey, password, share
	return nil
}

// writeFile replaces path atomically and keeps it private.
func writeFile(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".config-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func (c *Config) StripRules() []yamlx.Rule     { return rules(c.Master.Strip) }
func (c *Config) KeepLocalRules() []yamlx.Rule { return rules(c.Follower.KeepLocal) }

func (c *Config) SyncsCPAConfig() bool {
	return c.Follower.SyncCPAConfig == nil || *c.Follower.SyncCPAConfig
}
func (c *Config) SyncsPlugin() bool { return c.Follower.SyncPlugin == nil || *c.Follower.SyncPlugin }

func rules(values []string) []yamlx.Rule {
	out := make([]yamlx.Rule, 0, len(values))
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			out = append(out, yamlx.Rule(value))
		}
	}
	return out
}

// InitOptions fill a new settings file written by `cpa-sync init`.
type InitOptions struct {
	Mode          string
	NodeName      string
	Listen        string
	CPAURL        string
	CPAKey        string
	MasterURL     string
	SyncSecret    string
	AdminPassword string
	PublicURL     string
	DataDir       string
	SiteURL       string
	StatsURL      string
	StatsPassword string
}

// Render writes a commented settings file. Empty secrets are generated.
func Render(opts InitOptions) (string, InitOptions) {
	if opts.SyncSecret == "" {
		opts.SyncSecret = secure.RandomSecret(32)
	}
	if opts.AdminPassword == "" {
		opts.AdminPassword = secure.RandomSecret(12)
	}
	if opts.CPAURL == "" {
		opts.CPAURL = "http://127.0.0.1:8317"
	}
	if opts.Listen == "" {
		opts.Listen = ":8320"
	}
	q := func(value string) string {
		out, _ := yaml.Marshal(value)
		return strings.TrimSpace(string(out))
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# cpa-sync settings. Restart the service after editing.\n")
	fmt.Fprintf(&b, "mode: %s # master: the server whose CPA is the source; follower: copies it\n", q(opts.Mode))
	fmt.Fprintf(&b, "node_name: %s\n", q(opts.NodeName))
	fmt.Fprintf(&b, "listen: %s # web page and API\n", q(opts.Listen))
	dataDir := opts.DataDir
	if dataDir == "" {
		dataDir = "data"
	}
	fmt.Fprintf(&b, "data_dir: %s # revisions, backups and logs; a relative path is relative to this file\n", q(dataDir))
	fmt.Fprintf(&b, "admin_password: %s # web page login\n", q(opts.AdminPassword))
	fmt.Fprintf(&b, "sync_secret: %s # identical on the master and every follower\n", q(opts.SyncSecret))
	fmt.Fprintf(&b, "spend_interval: %s # how often the relays exchange account spend-cap usage (cpa-team-manager v0.3.33+); 0 turns it off\n", DefaultSpendInterval)
	fmt.Fprintf(&b, "\n# Serve HTTPS directly. Alternatively put the master behind Caddy or nginx.\ntls:\n  cert: \"\"\n  key: \"\"\n")
	fmt.Fprintf(&b, "\n# This server's CLIProxyAPI. Both may stay empty and be filled in on the web page.\ncpa:\n  base_url: %s\n  management_key: %s # plaintext management key\n  plugin_id: %s\n  timeout: 60s\n",
		q(opts.CPAURL), q(opts.CPAKey), DefaultPluginID)
	if opts.Mode == ModeMaster {
		fmt.Fprintf(&b, "\n# Shown on the API Key page and copied to the people using a key.\nshare:\n  site_url: %s # the address users call\n  stats_url: %s # usage page, e.g. CPA Usage Keeper\n  stats_password: %s # the usage page's admin password, for you only\n",
			q(opts.SiteURL), q(opts.StatsURL), q(opts.StatsPassword))
		fmt.Fprintf(&b, "\nmaster:\n  collect_interval: 15s # how often the local CPA is read\n  keep_revisions: 200\n  public_url: %s # how followers reach this master, shown in the install command\n", q(opts.PublicURL))
		fmt.Fprintf(&b, "  # Settings removed before followers receive the configuration.\n  strip:\n")
		for _, rule := range DefaultStrip {
			fmt.Fprintf(&b, "    - %s\n", q(rule))
		}
	} else {
		fmt.Fprintf(&b, "\nfollower:\n  master_url: %s\n  poll_timeout: 55s\n  recheck_interval: 5m # re-applies the current revision to undo local edits\n", q(opts.MasterURL))
		fmt.Fprintf(&b, "  sync_cpa_config: true\n  sync_plugin: true\n  plugin_sections: [] # empty imports every plugin section\n  dry_run: false # true only reports what would change\n  allow_empty_keys: false\n  keep_backups: 30\n")
		fmt.Fprintf(&b, "  # CPA settings this server keeps instead of the master's. \"a|b\" names one\n  # setting in CPA's legacy and v8 layouts.\n  keep_local:\n")
		for _, rule := range DefaultKeepLocal {
			fmt.Fprintf(&b, "    - %s\n", q(rule))
		}
		fmt.Fprintf(&b, "  # Fields of the plugin's own CPA settings kept local.\n  plugin_keep_fields:\n")
		for _, field := range DefaultPluginKeepFields {
			fmt.Fprintf(&b, "    - %s\n", q(field))
		}
	}
	return b.String(), opts
}
