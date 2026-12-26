// SPDX-License-Identifier: AGPL-3.0-or-later

// Package risk maintains the optional session billing policy and its local read view.
package risk

import (
	"context"
	"crypto/rand"
	"encoding/json/v2"
	"sync"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/pkg/logx"
)

const (
	settingKey  = "risk.cyber_policy"
	maxCapacity = 100000
)

// Settings is satisfied by the repository, without general settings invalidation.
type Settings interface {
	GetSetting(context.Context, string) (*domain.Setting, error)
	WriteRiskPolicyCAS(context.Context, string, *domain.Setting, string) (bool, error)
}

// Keep the generation private: clients edit policy fields, never activation.
type storedPolicy struct {
	domain.RiskPolicy
	Generation [16]byte `json:"generation"`
}

func decodePolicy(row *domain.Setting) storedPolicy {
	if row == nil {
		return storedPolicy{RiskPolicy: domain.RiskPolicy{Mode: "off", TTLHours: 24, Capacity: maxCapacity}}
	}
	var p storedPolicy
	if row.Type != domain.SettingTypeString || json.Unmarshal([]byte(row.Value), &p, json.RejectUnknownMembers(true)) != nil ||
		!validPolicy(p.RiskPolicy) || p.Generation == [16]byte{} {
		return storedPolicy{}
	}
	return p
}

type Engine struct {
	store        Settings
	rdb          *redis.Client
	log          *logx.Logger
	now          func() time.Time
	view         atomic.Pointer[view]
	publishMu    sync.Mutex
	saveMu       sync.Mutex
	policyRev    uint64
	generation   [16]byte // guarded by publishMu, only needed at policy publication
	policyErrors atomic.Int64
	releases     uint64
	progress     progress // single writer: the worker

	queue    chan queued
	queueMu  sync.RWMutex
	closed   atomic.Bool
	wake     chan struct{}
	lifeMu   sync.Mutex
	cancel   context.CancelFunc
	done     <-chan struct{}
	closeErr error

	queueDropped, capacityDropped, staleDropped, writeLost, syncErrors atomic.Int64
}

func New(store Settings, rdb *redis.Client, log *logx.Logger) *Engine {
	e := &Engine{store: store, rdb: rdb, log: log, now: time.Now,
		queue: make(chan queued, 4096), wake: make(chan struct{}, 1)}
	e.view.Store(&view{seen: &watermark{}})
	return e
}

func validMode(mode string) bool { return mode == "off" || mode == "observe" || mode == "enforce" }

func validPolicy(p domain.RiskPolicy) bool {
	return validMode(p.Mode) && p.TTLHours >= 1 && p.TTLHours <= 168 && p.Capacity >= 1 && p.Capacity <= maxCapacity
}

// Policy returns the same confirmed state used for billing, never a speculative default.
func (e *Engine) Policy(context.Context) (domain.RiskPolicy, error) {
	p := e.view.Load().policy
	if p.Mode == "" {
		return p, domain.ErrRiskUnavailable
	}
	return p, nil
}

func (e *Engine) SavePolicy(ctx context.Context, p domain.RiskPolicy) error {
	if !validPolicy(p) {
		return domain.ErrRiskInvalid
	}
	e.saveMu.Lock()
	defer e.saveMu.Unlock()
	row, err := e.store.GetSetting(ctx, settingKey)
	next := decodePolicy(row)
	if next.Generation == [16]byte{} || (p.Mode == "enforce" && next.Mode != "enforce") {
		_, _ = rand.Read(next.Generation[:])
	}
	next.RiskPolicy = p
	data, marshalErr := json.Marshal(next)
	var written bool
	if err == nil && marshalErr == nil {
		written, err = e.store.WriteRiskPolicyCAS(ctx, settingKey, row, string(data))
	}
	e.publishMu.Lock()
	defer e.publishMu.Unlock()
	e.policyRev++
	if err != nil || !written {
		e.publishPolicy(storedPolicy{})
		return domain.ErrRiskUnavailable
	}
	e.publishPolicy(next)
	return nil
}

func (e *Engine) reload(ctx context.Context) {
	e.publishMu.Lock()
	e.policyRev++
	rev := e.policyRev
	e.publishMu.Unlock()
	row, err := e.store.GetSetting(ctx, settingKey)
	var p storedPolicy
	if err == nil {
		p = decodePolicy(row)
	}
	e.publishMu.Lock()
	defer e.publishMu.Unlock()
	if rev == e.policyRev {
		e.publishPolicy(p)
	}
}

// publishMu is only held at publication, never during a store call. An empty
// mode indicates a failed read/write, not a confirmed off setting.
func (e *Engine) publishPolicy(p storedPolicy) {
	old := e.view.Load()
	if p.Mode == "" {
		e.policyErrors.Add(1)
		e.log.Warn("risk policy unavailable; enforcement suspended")
	}
	changed := e.generation != p.Generation
	if old.policy == p.RiskPolicy && !changed {
		return
	}
	e.generation = p.Generation
	next := *old
	next.policy = p.RiskPolicy
	if p.Mode == "enforce" && (old.policy.Mode != "enforce" || changed) {
		next.activated = e.now()
	}
	e.view.Store(&next)
}
