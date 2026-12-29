// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// Package inflight 只观测各进程的在途计数，不参与并发准入。
package inflight

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/worker"
	"github.com/is7qin/c3api/pkg/logx"
)

const (
	reportInterval = 2 * time.Second
	reportTTL      = 3 * reportInterval
	redisBudget    = time.Second // 每轮共享；应用不重试，共享客户端内部重试沿用同一 ctx。
)

// Observer 周期发布本进程的完整采样，失败时旧值自然过期；集群观测独立按需读取。
type Observer struct {
	rdb             *redis.Client
	src             string
	users, accounts Source
	members         func(context.Context, *redis.Client, time.Time) ([]string, error)
	log             *logx.Logger
	now             func() time.Time

	readGate chan struct{}
	latest   atomic.Pointer[domain.InflightSnapshot]

	lifeMu sync.Mutex
	closed bool
	cancel context.CancelFunc
	done   <-chan struct{}
}

var _ worker.Worker = (*Observer)(nil)

func New(rdb *redis.Client, src string, users, accounts Source, members func(context.Context, *redis.Client, time.Time) ([]string, error), log *logx.Logger) *Observer {
	return &Observer{
		rdb: rdb, src: src, users: users, accounts: accounts,
		members: members, log: log, now: time.Now,
		readGate: make(chan struct{}, 1),
	}
}

func (o *Observer) Name() string { return "inflight" }

func (o *Observer) Start(ctx context.Context) error {
	o.lifeMu.Lock()
	defer o.lifeMu.Unlock()
	if o.closed || o.done != nil {
		return errors.New("inflight: already started or closed")
	}
	// 停机信号只开始 HTTP 排空；与 discovery 一样，直到管理器调用 Close 才停报。
	ctx, o.cancel = context.WithCancel(context.WithoutCancel(ctx))
	o.done = worker.GoLoop(ctx, o.Name(), o.log, o.loop)
	return nil
}

func (o *Observer) loop(ctx context.Context) {
	ticker := time.NewTicker(reportInterval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		o.publish(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (o *Observer) publish(parent context.Context) {
	ctx, cancel := context.WithTimeout(parent, redisBudget)
	defer cancel()
	raw, ok := encode(o.users, o.accounts)
	if !ok || ctx.Err() != nil {
		return
	}
	if err := o.rdb.Set(ctx, reportKey(o.src), raw, reportTTL).Err(); err != nil && parent.Err() == nil {
		o.log.Warn("inflight report write failed")
	}
}

func (o *Observer) Close(ctx context.Context) error {
	o.lifeMu.Lock()
	o.closed = true
	cancel, done := o.cancel, o.done
	o.lifeMu.Unlock()
	if done == nil {
		return nil
	}
	cancel()
	// 启动回滚可能没有外层期限；最多等一轮，不能拖住后续 worker。
	ctx, stop := context.WithTimeout(ctx, redisBudget)
	defer stop()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
