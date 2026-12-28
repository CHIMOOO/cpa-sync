package master

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode"

	"github.com/CHIMOOO/cpa-sync/internal/spend"
	"github.com/CHIMOOO/cpa-sync/internal/syncapi"
	"github.com/CHIMOOO/cpa-sync/internal/web"
)

// maxSpendBody bounds one follower's spend report.
const maxSpendBody = 1 << 20

// RunSpend reads this master's own spend every spend_interval, records it and
// hands its plugin the followers' spend, until ctx ends. It returns at once
// when the interval is 0.
func (m *Master) RunSpend(ctx context.Context) {
	every := m.cfg.SpendEvery()
	if every <= 0 {
		return
	}
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		m.spendOnce(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (m *Master) spendOnce(ctx context.Context) {
	now := time.Now()
	if ctx.Err() != nil || !m.cpa.Configured() || !m.spend.Due(now) {
		return
	}
	caps, err := spend.ReadUsage(ctx, m.cpa)
	if errors.Is(err, spend.ErrUnsupported) {
		m.spend.PluginUnsupported(now)
		return
	}
	if err != nil {
		if ctx.Err() == nil {
			m.spend.Fail(now, err)
		}
		return
	}
	m.spend.PluginSupported(now)
	at := now.UTC().Truncate(time.Second)
	m.spendBook.SetSelf(m.cfg.NodeName, at, caps)
	remote := m.spendBook.RemoteForSelf(caps, at)
	var ignored []string
	if len(remote) > 0 {
		result, err := spend.PutRemote(ctx, m.cpa, remote)
		if errors.Is(err, spend.ErrUnsupported) {
			m.spend.PluginUnsupported(now)
			return
		}
		if err != nil {
			if ctx.Err() == nil {
				m.spend.Fail(now, err)
			}
			return
		}
		ignored = result.Ignored
	}
	m.spend.Done(now, caps, remote, true, ignored)
}

func validNodeName(node string) bool {
	return node != "" && len(node) <= 64 && strings.TrimSpace(node) == node &&
		strings.IndexFunc(node, func(r rune) bool { return !unicode.IsPrint(r) }) < 0
}

// receiveSpend takes a follower's spend and answers, sealed, with the spend
// of the master and every other follower for the follower's caps.
func (m *Master) receiveSpend(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		web.Error(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxSpendBody+1))
	if err != nil {
		web.Error(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(body) > maxSpendBody {
		web.Error(w, http.StatusRequestEntityTooLarge, "消费数据超过 1 MiB")
		return
	}
	node, err := m.verify(r, body)
	if err != nil {
		web.Error(w, http.StatusUnauthorized, err.Error())
		return
	}
	if !validNodeName(node) {
		web.Error(w, http.StatusBadRequest, "节点名不对")
		return
	}
	if m.cfg.SpendEvery() <= 0 {
		web.Error(w, http.StatusNotFound, "主端关闭了消费上限共享（spend_interval: 0）")
		return
	}
	var report syncapi.SpendReport
	if err := json.Unmarshal(body, &report); err != nil {
		web.Error(w, http.StatusBadRequest, err.Error())
		return
	}
	if report.Node != "" && report.Node != node {
		web.Error(w, http.StatusBadRequest, "请求里的节点名和签名的不一致")
		return
	}
	report.Node = node
	report.Caps = spend.NormalizeUsage(report.Caps)
	if err := spend.ValidUsage(report.Caps); err != nil {
		web.Error(w, http.StatusBadRequest, err.Error())
		return
	}
	now := time.Now().UTC().Truncate(time.Second)
	report.At = report.At.UTC()
	if report.At.IsZero() || report.At.After(now) {
		report.At = now
	}
	m.mu.Lock()
	if !m.touchFollowerLocked(node, r) {
		m.mu.Unlock()
		web.Error(w, http.StatusForbidden, followerRemoved)
		return
	}
	m.spendBook.Report(report, now)
	m.mu.Unlock()

	reply := syncapi.SpendReply{At: now, Caps: []syncapi.SpendRemote{}}
	if report.Supported {
		reply.Caps = m.spendBook.RemoteFor(node, report.Caps, now)
	}
	raw, err := json.Marshal(reply)
	if err != nil {
		web.Error(w, http.StatusInternalServerError, err.Error())
		return
	}
	sealed, err := m.keys.Seal(raw)
	if err != nil {
		web.Error(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(sealed)
}

type spendView struct {
	spend.Status
	spend.Summary
}

func (m *Master) spendView() spendView {
	return spendView{Status: m.spend.Status(), Summary: m.spendBook.Summary()}
}
