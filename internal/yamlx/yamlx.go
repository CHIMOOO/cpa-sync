// Package yamlx edits CPA's config.yaml as a YAML node tree, so the master's
// comments and key order survive while node-local settings are swapped in.
package yamlx

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// Rule names one setting by a dot path. Alternative spellings of the same
// setting (CPA's legacy and v8 layouts) are joined with "|", for example
// "port|server.port": the rule then treats every spelling as one setting.
type Rule string

func (r Rule) spellings() [][]string {
	var out [][]string
	for _, spelling := range strings.Split(string(r), "|") {
		spelling = strings.TrimSpace(spelling)
		if spelling == "" {
			continue
		}
		out = append(out, strings.Split(spelling, "."))
	}
	return out
}

// Parse returns the root mapping of a YAML document. An empty document is an
// empty mapping.
func Parse(data []byte) (*yaml.Node, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	if doc.Kind == 0 || len(doc.Content) == 0 {
		return &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}, nil
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("the configuration must be a YAML mapping")
	}
	return root, nil
}

// Encode writes the mapping back as YAML with two-space indentation, which is
// how CPA writes its own configuration.
func Encode(root *yaml.Node) ([]byte, error) {
	var buf bytes.Buffer
	encoder := yaml.NewEncoder(&buf)
	encoder.SetIndent(2)
	doc := &yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{root}}
	if err := encoder.Encode(doc); err != nil {
		return nil, err
	}
	if err := encoder.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// Get returns the value node at path.
func Get(root *yaml.Node, path []string) (*yaml.Node, bool) {
	node := root
	for _, key := range path {
		if node == nil || node.Kind != yaml.MappingNode {
			return nil, false
		}
		_, value := lookup(node, key)
		if value == nil {
			return nil, false
		}
		node = value
	}
	return node, node != nil
}

// Set stores value at path, creating intermediate mappings. A key that already
// exists keeps its position and its comments.
func Set(root *yaml.Node, path []string, value *yaml.Node) {
	node := root
	for i, key := range path {
		_, current := lookup(node, key)
		if i == len(path)-1 {
			if current != nil {
				copyComments(value, current)
				*current = *value
				return
			}
			node.Content = append(node.Content, keyNode(key), value)
			return
		}
		if current == nil {
			current = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
			node.Content = append(node.Content, keyNode(key), current)
		} else if current.Kind != yaml.MappingNode {
			*current = yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		}
		node = current
	}
}

func keyNode(key string) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}
}

// Delete removes the setting at path. It reports whether anything was removed.
func Delete(root *yaml.Node, path []string) bool {
	if len(path) == 0 {
		return false
	}
	parent, ok := Get(root, path[:len(path)-1])
	if !ok || parent.Kind != yaml.MappingNode {
		return false
	}
	for i := 0; i+1 < len(parent.Content); i += 2 {
		if parent.Content[i].Value == path[len(path)-1] {
			parent.Content = append(parent.Content[:i], parent.Content[i+2:]...)
			return true
		}
	}
	return false
}

// Clone deep-copies a node.
func Clone(node *yaml.Node) *yaml.Node {
	if node == nil {
		return nil
	}
	copied := *node
	if node.Alias != nil {
		copied.Alias = Clone(node.Alias)
	}
	copied.Content = make([]*yaml.Node, len(node.Content))
	for i, child := range node.Content {
		copied.Content[i] = Clone(child)
	}
	return &copied
}

func lookup(mapping *yaml.Node, key string) (*yaml.Node, *yaml.Node) {
	if mapping == nil || mapping.Kind != yaml.MappingNode {
		return nil, nil
	}
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == key {
			return mapping.Content[i], mapping.Content[i+1]
		}
	}
	return nil, nil
}

func copyComments(dst, src *yaml.Node) {
	if dst.HeadComment == "" {
		dst.HeadComment = src.HeadComment
	}
	if dst.LineComment == "" {
		dst.LineComment = src.LineComment
	}
	if dst.FootComment == "" {
		dst.FootComment = src.FootComment
	}
}

// Strip removes every spelling of each rule. It returns the spellings removed.
func Strip(root *yaml.Node, rules []Rule) []string {
	var removed []string
	for _, rule := range rules {
		for _, path := range rule.spellings() {
			if Delete(root, path) {
				removed = append(removed, strings.Join(path, "."))
			}
		}
	}
	return removed
}

// KeepLocal makes merged carry local's value for each rule: every spelling is
// first removed from merged, then local's spellings are copied in. A setting
// local does not have stays absent, so CPA applies its own default instead of
// the master's value.
func KeepLocal(merged, local *yaml.Node, rules []Rule) {
	for _, rule := range rules {
		// Spellings local has replace the master's value in place, so the
		// master's key order and comments stay; the others are removed.
		for _, path := range rule.spellings() {
			if value, ok := Get(local, path); ok {
				Set(merged, path, Clone(value))
			} else {
				Delete(merged, path)
			}
		}
	}
}

// PluginConfigsPath is where CPA keeps per-plugin settings in both layouts.
var PluginConfigsPath = []string{"plugins", "configs"}

// OnlyPlugin drops every plugin's settings except pluginID's from root.
func OnlyPlugin(root *yaml.Node, pluginID string) {
	configs, ok := Get(root, PluginConfigsPath)
	if !ok || configs.Kind != yaml.MappingNode {
		return
	}
	kept := configs.Content[:0]
	for i := 0; i+1 < len(configs.Content); i += 2 {
		if configs.Content[i].Value == pluginID {
			kept = append(kept, configs.Content[i], configs.Content[i+1])
		}
	}
	configs.Content = kept
}

// MergePluginConfigs gives merged local's settings for every other plugin and
// the master's settings for pluginID. Fields listed in keepFields (such as
// state_file) keep local's value. When the master has no settings for
// pluginID, local's are kept as they are.
func MergePluginConfigs(merged, local *yaml.Node, pluginID string, keepFields []string) {
	localConfigs, hasLocal := Get(local, PluginConfigsPath)
	masterPlugin, hasMaster := Get(merged, append(append([]string{}, PluginConfigsPath...), pluginID))
	if hasMaster {
		masterPlugin = Clone(masterPlugin)
	}
	result := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	if hasLocal && localConfigs.Kind == yaml.MappingNode {
		result = Clone(localConfigs)
	}
	if hasMaster && masterPlugin.Kind == yaml.MappingNode {
		localPlugin, _ := Get(result, []string{pluginID})
		for _, field := range keepFields {
			Delete(masterPlugin, []string{field})
			if localPlugin != nil {
				if value, ok := Get(localPlugin, []string{field}); ok {
					Set(masterPlugin, []string{field}, Clone(value))
				}
			}
		}
		Set(result, []string{pluginID}, masterPlugin)
	}
	if !hasLocal && len(result.Content) == 0 {
		Delete(merged, PluginConfigsPath)
		return
	}
	Set(merged, PluginConfigsPath, result)
}

// Plain decodes a document into maps, slices and scalars for comparison.
func Plain(data []byte) (any, error) {
	var value any
	if err := yaml.Unmarshal(data, &value); err != nil {
		return nil, err
	}
	return normalize(value), nil
}

func normalize(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(typed))
		for key, item := range typed {
			out[key] = normalize(item)
		}
		return out
	case map[any]any:
		out := make(map[string]any, len(typed))
		for key, item := range typed {
			out[fmt.Sprint(key)] = normalize(item)
		}
		return out
	case []any:
		out := make([]any, len(typed))
		for i, item := range typed {
			out[i] = normalize(item)
		}
		return out
	case int:
		return int64(typed)
	case uint64:
		return int64(typed)
	case nil:
		return nil
	default:
		return typed
	}
}

// Equal reports whether two documents hold the same settings, ignoring
// comments, formatting and key order.
func Equal(a, b []byte) (bool, error) {
	pa, err := Plain(a)
	if err != nil {
		return false, err
	}
	pb, err := Plain(b)
	if err != nil {
		return false, err
	}
	return reflect.DeepEqual(emptyAsNil(pa), emptyAsNil(pb)), nil
}

func emptyAsNil(value any) any {
	if m, ok := value.(map[string]any); ok && len(m) == 0 {
		return nil
	}
	return value
}

// Hash is a digest of the settings, independent of formatting.
func Hash(data []byte) (string, error) {
	plain, err := Plain(data)
	if err != nil {
		return "", err
	}
	raw, err := json.Marshal(emptyAsNil(plain))
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// ChangedPaths lists the dot paths (two levels deep) whose values differ.
func ChangedPaths(before, after []byte) ([]string, error) {
	a, err := Plain(before)
	if err != nil {
		return nil, err
	}
	b, err := Plain(after)
	if err != nil {
		return nil, err
	}
	set := map[string]struct{}{}
	diffPaths("", a, b, 0, set)
	out := make([]string, 0, len(set))
	for path := range set {
		out = append(out, path)
	}
	sort.Strings(out)
	return out, nil
}

func diffPaths(prefix string, a, b any, depth int, out map[string]struct{}) {
	if reflect.DeepEqual(a, b) {
		return
	}
	am, aok := a.(map[string]any)
	bm, bok := b.(map[string]any)
	if !aok || !bok || depth >= 2 {
		if prefix == "" {
			prefix = "(root)"
		}
		out[prefix] = struct{}{}
		return
	}
	keys := map[string]struct{}{}
	for key := range am {
		keys[key] = struct{}{}
	}
	for key := range bm {
		keys[key] = struct{}{}
	}
	for key := range keys {
		path := key
		if prefix != "" {
			path = prefix + "." + key
		}
		diffPaths(path, am[key], bm[key], depth+1, out)
	}
}

// APIKeys returns the client API keys of either layout, v8 first.
func APIKeys(data []byte) ([]string, error) {
	plain, err := Plain(data)
	if err != nil {
		return nil, err
	}
	root, _ := plain.(map[string]any)
	var raw any
	if access, ok := root["access"].(map[string]any); ok {
		if value, exists := access["api-keys"]; exists {
			raw = value
		}
	}
	if raw == nil {
		raw = root["api-keys"]
	}
	list, _ := raw.([]any)
	keys := make([]string, 0, len(list))
	for _, item := range list {
		if text, ok := item.(string); ok && strings.TrimSpace(text) != "" {
			keys = append(keys, text)
		}
	}
	return keys, nil
}

// PrepareMaster turns the master's config.yaml into the document followers
// receive: node-local settings in strip are removed, and so are the settings
// of every plugin other than pluginID.
func PrepareMaster(raw []byte, strip []Rule, pluginID string) ([]byte, error) {
	root, err := Parse(raw)
	if err != nil {
		return nil, err
	}
	Strip(root, strip)
	OnlyPlugin(root, pluginID)
	return Encode(root)
}

// MergeFollower builds the follower's next config.yaml: the master's document
// with the follower's own values for every rule in keep, the follower's own
// settings for other plugins, and pluginFields of pluginID kept local.
func MergeFollower(master, local []byte, keep []Rule, pluginID string, pluginFields []string) ([]byte, error) {
	merged, err := Parse(master)
	if err != nil {
		return nil, fmt.Errorf("master configuration: %w", err)
	}
	localRoot, err := Parse(local)
	if err != nil {
		return nil, fmt.Errorf("local configuration: %w", err)
	}
	KeepLocal(merged, localRoot, keep)
	MergePluginConfigs(merged, localRoot, pluginID, pluginFields)
	return Encode(merged)
}
