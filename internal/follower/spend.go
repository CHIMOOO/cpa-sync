package follower

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/CHIMOOO/cpa-sync/internal/spend"
	"github.com/CHIMOOO/cpa-sync/internal/syncapi"
)

// errMasterUnsupported means the master answered 404: an older cpa-sync, or
// spend sharing turned off there.
var errMasterUnsupported = errors.New(spend.MasterUnsupportedWarning)

// RunSpend exchanges spend with the master every spend_interval until ctx
// ends: read the local plugin's usage, post it to the master and hand the
// plugin what the other relays spent. It returns at once when the interval
// is 0.
func (f *Follower) RunSpend(ctx context.Context) {
	every := f.cfg.SpendEvery()
	if every <= 0 {
		return
	}
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		f.spendOnce(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (f *Follower) spendOnce(ctx context.Context) {
	now := time.Now()
	if ctx.Err() != nil || !f.cpa.Configured() || !f.spend.Due(now) {
		return
	}
	fail := func(err error) {
		if ctx.Err() == nil {
			f.spend.Fail(now, err)
		}
	}
	at := now.UTC().Truncate(time.Second)
	caps, err := spend.ReadUsage(ctx, f.cpa)
	if errors.Is(err, spend.ErrUnsupported) {
		f.spend.PluginUnsupported(now)
		// Tell the master, so its page shows that this relay's spend is
		// missing; whatever this relay reported before stays counted.
		_, _ = f.postSpend(ctx, syncapi.SpendReport{Node: f.cfg.NodeName, At: at, Caps: []syncapi.SpendUsage{}})
		return
	}
	if err != nil {
		fail(err)
		return
	}
	f.spend.PluginSupported(now)
	reply, err := f.postSpend(ctx, syncapi.SpendReport{Node: f.cfg.NodeName, At: at, Supported: true, Caps: caps})
	if errors.Is(err, errMasterUnsupported) {
		f.spend.MasterUnsupported(now)
		return
	}
	if err != nil {
		fail(err)
		return
	}
	f.spend.MasterSupported(now)
	if f.cfg.Follower.DryRun {
		f.spend.Done(now, caps, reply.Caps, false, nil)
		return
	}
	var ignored []string
	if len(reply.Caps) > 0 {
		result, err := spend.PutRemote(ctx, f.cpa, reply.Caps)
		if errors.Is(err, spend.ErrUnsupported) {
			f.spend.PluginUnsupported(now)
			return
		}
		if err != nil {
			fail(err)
			return
		}
		ignored = result.Ignored
	}
	f.spend.Done(now, caps, reply.Caps, true, ignored)
}

// postSpend sends one spend report and opens the master's sealed reply.
func (f *Follower) postSpend(ctx context.Context, report syncapi.SpendReport) (*syncapi.SpendReply, error) {
	body, err := json.Marshal(report)
	if err != nil {
		return nil, err
	}
	reqCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, f.cfg.Follower.MasterURL+syncapi.PathSpend, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	f.sign(req, body)
	resp, err := f.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound, http.StatusMethodNotAllowed:
		return nil, errMasterUnsupported
	default:
		var problem struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(raw, &problem)
		if problem.Error == "" {
			problem.Error = strings.TrimSpace(string(raw))
		}
		return nil, fmt.Errorf("主端返回 HTTP %d：%s", resp.StatusCode, problem.Error)
	}
	plain, err := f.keys.Open(raw)
	if err != nil {
		return nil, err
	}
	var reply syncapi.SpendReply
	if err := json.Unmarshal(plain, &reply); err != nil {
		return nil, fmt.Errorf("无法解析主端返回的消费数据：%w", err)
	}
	reply.Caps = spend.NormalizeRemote(reply.Caps)
	if err := spend.ValidRemote(reply.Caps); err != nil {
		return nil, fmt.Errorf("主端返回的消费数据不对：%w", err)
	}
	return &reply, nil
}
