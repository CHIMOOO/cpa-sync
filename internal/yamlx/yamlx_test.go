package yamlx

import (
	"strings"
	"testing"
)

const masterConfig = `# master config
config-version: 8
server:
  server-id: "11111111-1111-1111-1111-111111111111"
  host: ""
  port: 8317
  tls:
    enable: true
    cert: /etc/us.crt
management:
  allow-remote: true
  secret-key: "$2a$10$master"
access:
  # client keys
  api-keys:
    - "sk-alice"
    - "sk-bob"
requests:
  proxy-url: "socks5://us-proxy:1080"
upstream:
  claude:
    - api-key: "sk-ant-upstream"
plugins:
  enabled: true
  dir: plugins
  configs:
    cpa-team-manager:
      enabled: true
      debug: true
      state_file: plugins/us-state.db
    other-plugin:
      enabled: true
`

const followerConfig = `config-version: 8
server:
  server-id: "22222222-2222-2222-2222-222222222222"
  port: 18317
management:
  secret-key: "$2a$10$follower"
access:
  api-keys:
    - "sk-old"
requests:
  proxy-url: "http://intranet-proxy:3128"
oauth:
  auth-dir: /data/auths
plugins:
  enabled: true
  dir: /opt/cpa/plugins
  configs:
    cpa-team-manager:
      enabled: false
      state_file: /data/intranet-state.db
    intranet-only:
      enabled: true
`

var testStrip = []Rule{"management|remote-management", "server.server-id", "server.tls|tls"}
var testKeep = []Rule{
	"server.server-id", "host|server.host", "port|server.port", "tls|server.tls",
	"remote-management|management", "auth-dir|oauth.auth-dir", "proxy-url|requests.proxy-url",
	"plugins.enabled", "plugins.dir",
}

func TestMasterSnapshotDropsNodeSecretsAndOtherPlugins(t *testing.T) {
	out, err := PrepareMaster([]byte(masterConfig), testStrip, "cpa-team-manager")
	if err != nil {
		t.Fatal(err)
	}
	text := string(out)
	for _, gone := range []string{"secret-key", "allow-remote", "11111111", "/etc/us.crt", "other-plugin"} {
		if strings.Contains(text, gone) {
			t.Fatalf("snapshot still contains %q:\n%s", gone, text)
		}
	}
	for _, kept := range []string{"# client keys", "sk-alice", "sk-ant-upstream", "us-state.db", "debug: true"} {
		if !strings.Contains(text, kept) {
			t.Fatalf("snapshot lost %q:\n%s", kept, text)
		}
	}
}

func TestFollowerKeepsItsOwnNodeSettings(t *testing.T) {
	snapshot, err := PrepareMaster([]byte(masterConfig), testStrip, "cpa-team-manager")
	if err != nil {
		t.Fatal(err)
	}
	merged, err := MergeFollower(snapshot, []byte(followerConfig), testKeep, "cpa-team-manager", []string{"state_file"})
	if err != nil {
		t.Fatal(err)
	}
	plain, err := Plain(merged)
	if err != nil {
		t.Fatal(err)
	}
	root := plain.(map[string]any)
	server := root["server"].(map[string]any)
	if server["port"] != int64(18317) || server["server-id"] != "22222222-2222-2222-2222-222222222222" {
		t.Fatalf("server = %#v", server)
	}
	if _, ok := server["host"]; ok {
		t.Fatalf("follower has no host, so the master's must not appear: %#v", server)
	}
	if _, ok := server["tls"]; ok {
		t.Fatalf("follower has no TLS settings: %#v", server)
	}
	if root["management"].(map[string]any)["secret-key"] != "$2a$10$follower" {
		t.Fatalf("management = %#v", root["management"])
	}
	if root["requests"].(map[string]any)["proxy-url"] != "http://intranet-proxy:3128" {
		t.Fatalf("requests = %#v", root["requests"])
	}
	if root["oauth"].(map[string]any)["auth-dir"] != "/data/auths" {
		t.Fatalf("oauth = %#v", root["oauth"])
	}
	keys, _ := APIKeys(merged)
	if strings.Join(keys, ",") != "sk-alice,sk-bob" {
		t.Fatalf("api keys = %v", keys)
	}
	plugins := root["plugins"].(map[string]any)
	if plugins["dir"] != "/opt/cpa/plugins" {
		t.Fatalf("plugins.dir = %v", plugins["dir"])
	}
	configs := plugins["configs"].(map[string]any)
	team := configs["cpa-team-manager"].(map[string]any)
	if team["enabled"] != true || team["debug"] != true || team["state_file"] != "/data/intranet-state.db" {
		t.Fatalf("plugin config = %#v", team)
	}
	if _, ok := configs["intranet-only"]; !ok {
		t.Fatalf("follower's other plugin was dropped: %#v", configs)
	}
	if _, ok := configs["other-plugin"]; ok {
		t.Fatalf("master's other plugin leaked: %#v", configs)
	}
	if !strings.Contains(string(merged), "# client keys") {
		t.Fatalf("master comments lost:\n%s", merged)
	}

	again, err := MergeFollower(snapshot, merged, testKeep, "cpa-team-manager", []string{"state_file"})
	if err != nil {
		t.Fatal(err)
	}
	if same, _ := Equal(again, merged); !same {
		t.Fatalf("merge is not stable:\n%s\n---\n%s", merged, again)
	}
}

func TestLegacyFollowerSpellingWinsOverMasterV8(t *testing.T) {
	legacy := "port: 9000\nremote-management:\n  secret-key: legacy\napi-keys:\n  - sk-old\n"
	snapshot, _ := PrepareMaster([]byte(masterConfig), testStrip, "cpa-team-manager")
	merged, err := MergeFollower(snapshot, []byte(legacy), testKeep, "cpa-team-manager", nil)
	if err != nil {
		t.Fatal(err)
	}
	plain, _ := Plain(merged)
	root := plain.(map[string]any)
	if root["port"] != int64(9000) {
		t.Fatalf("legacy port lost: %#v", root)
	}
	if server, ok := root["server"].(map[string]any); ok {
		if _, has := server["port"]; has {
			t.Fatalf("master's v8 port would override the follower's legacy port: %#v", server)
		}
	}
	if _, has := root["management"]; has {
		t.Fatalf("management leaked: %#v", root["management"])
	}
}

func TestEqualIgnoresFormatting(t *testing.T) {
	a := "a: 1\nb:\n  - x\n# comment\n"
	b := "b: [x]\na: 1\n"
	if same, err := Equal([]byte(a), []byte(b)); err != nil || !same {
		t.Fatalf("Equal = %v, %v", same, err)
	}
	paths, _ := ChangedPaths([]byte("server:\n  port: 1\n  host: a\n"), []byte("server:\n  port: 2\n  host: a\n"))
	if strings.Join(paths, ",") != "server.port" {
		t.Fatalf("changed = %v", paths)
	}
}
