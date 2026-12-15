// Package spend shares the spend of the plugin's account spend caps between
// relays. Each relay's plugin only sees its own traffic, so every relay reads
// its plugin's usage, the master adds up the others and each plugin is told
// the spend that happened elsewhere ("remote").
package spend

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"time"

	"github.com/CHIMOOO/cpa-sync/internal/cpa"
	"github.com/CHIMOOO/cpa-sync/internal/syncapi"
)

// Plugin routes, relative to the plugin's management prefix.
const (
	RouteCaps      = "/account-spend-caps"
	RouteCalibrate = "/account-spend-caps/calibrate"
	RouteUsage     = "/account-spend-caps/usage"
	RouteRemote    = "/account-spend-caps/remote"
)

const (
	// UnsupportedWarning is logged once when the local plugin has no spend
	// cap routes.
	UnsupportedWarning = "本机插件不支持消费上限共享，请升级 cpa-team-manager 到 v0.3.33 或更高"
	// MasterUnsupportedWarning is logged once by a follower whose master does
	// not take spend reports.
	MasterUnsupportedWarning = "主端不支持消费上限共享：请把主端 cpa-sync 升级到最新版本，并确认主端的 spend_interval 不是 0"
	// TooOld is what the admin page shows when the master's plugin is too old.
	TooOld = "插件版本太旧，消费上限需要 cpa-team-manager v0.3.33 或更高"

	// MaxCaps bounds one report; the plugin itself allows 200 caps.
	MaxCaps = 1000
)

// ErrUnsupported means the plugin answered 404: it is older than the version
// that added spend caps, or not loaded at all.
var ErrUnsupported = errors.New("插件没有消费上限接口")

// Usage is the plugin's GET /account-spend-caps/usage response.
type Usage struct {
	NodeTime time.Time            `json:"node_time"`
	Caps     []syncapi.SpendUsage `json:"caps"`
}

// ApplyResult is the plugin's answer to PUT /account-spend-caps/remote.
type ApplyResult struct {
	Applied int      `json:"applied"`
	Ignored []string `json:"ignored"`
}

func routeMissing(err error) bool {
	var httpErr *cpa.HTTPError
	return errors.As(err, &httpErr) && (httpErr.Status == http.StatusNotFound || httpErr.Status == http.StatusMethodNotAllowed)
}

// ReadUsage returns this relay's own spend per enabled cap in its current cycle.
func ReadUsage(ctx context.Context, c *cpa.Client) ([]syncapi.SpendUsage, error) {
	raw, err := c.PluginDo(ctx, http.MethodGet, RouteUsage, nil, nil)
	if routeMissing(err) {
		return nil, ErrUnsupported
	}
	if err != nil {
		return nil, err
	}
	var usage Usage
	if err := json.Unmarshal(raw, &usage); err != nil {
		return nil, fmt.Errorf("插件返回的消费数据无法解析：%w", err)
	}
	caps := NormalizeUsage(usage.Caps)
	if err := ValidUsage(caps); err != nil {
		return nil, fmt.Errorf("插件返回的消费数据不对：%w", err)
	}
	return caps, nil
}

// PutRemote tells this relay's plugin how much the other relays spent.
func PutRemote(ctx context.Context, c *cpa.Client, caps []syncapi.SpendRemote) (*ApplyResult, error) {
	if caps == nil {
		caps = []syncapi.SpendRemote{}
	}
	body, err := json.Marshal(map[string]any{"caps": caps})
	if err != nil {
		return nil, err
	}
	raw, err := c.PluginDo(ctx, http.MethodPut, RouteRemote, nil, body)
	if routeMissing(err) {
		return nil, ErrUnsupported
	}
	if err != nil {
		return nil, err
	}
	var result ApplyResult
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, fmt.Errorf("插件写入其它中转站消费时返回了无法解析的内容：%w", err)
	}
	return &result, nil
}

// NormalizeUsage puts every time in UTC and never returns nil.
func NormalizeUsage(caps []syncapi.SpendUsage) []syncapi.SpendUsage {
	out := make([]syncapi.SpendUsage, 0, len(caps))
	for _, c := range caps {
		c.CycleStart = c.CycleStart.UTC()
		out = append(out, c)
	}
	return out
}

// NormalizeRemote puts every time in UTC and never returns nil.
func NormalizeRemote(caps []syncapi.SpendRemote) []syncapi.SpendRemote {
	out := make([]syncapi.SpendRemote, 0, len(caps))
	for _, c := range caps {
		c.CycleStart, c.AsOf = c.CycleStart.UTC(), c.AsOf.UTC()
		out = append(out, c)
	}
	return out
}

// validID accepts the plugin's cap ids ("cap_" + 12 hex) and anything of the
// same character class, so a later id format does not break the exchange.
func validID(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}
	for _, r := range id {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-') {
			return false
		}
	}
	return true
}

func validAmount(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0 }

type capKey struct {
	id    string
	start int64
}

func keyOf(id string, start time.Time) capKey { return capKey{id, start.UnixNano()} }

// ValidUsage checks ids, cycles and amounts of a usage list.
func ValidUsage(caps []syncapi.SpendUsage) error {
	if len(caps) > MaxCaps {
		return fmt.Errorf("消费上限超过 %d 个", MaxCaps)
	}
	seen := map[capKey]bool{}
	for _, c := range caps {
		if !validID(c.ID) {
			return fmt.Errorf("消费上限 ID %q 不对", c.ID)
		}
		if c.CycleStart.IsZero() {
			return fmt.Errorf("消费上限 %s 缺少 cycle_start", c.ID)
		}
		if !validAmount(c.LocalUSD) {
			return fmt.Errorf("消费上限 %s 的 local_usd 必须是不小于 0 的有限数", c.ID)
		}
		if c.LocalRequests < 0 {
			return fmt.Errorf("消费上限 %s 的 local_requests 不能是负数", c.ID)
		}
		k := keyOf(c.ID, c.CycleStart)
		if seen[k] {
			return fmt.Errorf("消费上限 %s 同一周期出现了两次", c.ID)
		}
		seen[k] = true
	}
	return nil
}

// ValidRemote checks ids, cycles and amounts of remote values.
func ValidRemote(caps []syncapi.SpendRemote) error {
	if len(caps) > MaxCaps {
		return fmt.Errorf("消费上限超过 %d 个", MaxCaps)
	}
	for _, c := range caps {
		if !validID(c.ID) {
			return fmt.Errorf("消费上限 ID %q 不对", c.ID)
		}
		if c.CycleStart.IsZero() {
			return fmt.Errorf("消费上限 %s 缺少 cycle_start", c.ID)
		}
		if !validAmount(c.RemoteUSD) {
			return fmt.Errorf("消费上限 %s 的 remote_usd 必须是不小于 0 的有限数", c.ID)
		}
	}
	return nil
}

// Remote returns, for every cap and cycle in target, the summed local spend
// of the other relays that reported the same cap and cycle. Every report
// counts however old it is: spend only grows inside a cycle, and a relay that
// went quiet must not make its spend disappear. AsOf is the oldest report
// that contributed, or now when none did.
func Remote(target []syncapi.SpendUsage, others []syncapi.SpendReport, now time.Time) []syncapi.SpendRemote {
	type sum struct {
		usd    float64
		oldest time.Time
	}
	sums := map[capKey]*sum{}
	for _, report := range others {
		for _, c := range report.Caps {
			k := keyOf(c.ID, c.CycleStart)
			s := sums[k]
			if s == nil {
				s = &sum{oldest: report.At}
				sums[k] = s
			}
			s.usd += c.LocalUSD
			if report.At.Before(s.oldest) {
				s.oldest = report.At
			}
		}
	}
	out := make([]syncapi.SpendRemote, 0, len(target))
	for _, c := range target {
		remote := syncapi.SpendRemote{ID: c.ID, CycleStart: c.CycleStart.UTC(), AsOf: now.UTC()}
		if s := sums[keyOf(c.ID, c.CycleStart)]; s != nil {
			remote.RemoteUSD = s.usd
			if !s.oldest.IsZero() {
				remote.AsOf = s.oldest.UTC()
			}
		}
		out = append(out, remote)
	}
	return out
}

func sameUsage(a, b []syncapi.SpendUsage) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].ID != b[i].ID || !a[i].CycleStart.Equal(b[i].CycleStart) ||
			a[i].LocalUSD != b[i].LocalUSD || a[i].LocalRequests != b[i].LocalRequests {
			return false
		}
	}
	return true
}
