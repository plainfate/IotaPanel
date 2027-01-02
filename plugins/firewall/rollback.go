// SPDX-License-Identifier: Apache-2.0
//
// Copyright (C) 2026 plainfate <https://github.com/plainfate>
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package plugin

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"log"
	"strconv"
	"sync"
	"time"
)

// rollbackWindow 是「应用后必须确认」的窗口。
//
// 做成包级变量是为了测试能把它改成几十毫秒：真实等 30 秒的测试既慢又容易 flaky，
// 而「到点自动恢复」这条逻辑本身和窗口长短无关。
var rollbackWindow = 30 * time.Second

// keepConfirmed 决定确认过的变更还能不能手工回滚（保留一段时间，方便「确认完发现不对」）。
const keepConfirmed = 10 * time.Minute

// pending 是一次「已应用但还没最终定下来」的变更。
type pending struct {
	id      string
	backend string
	snap    snapshot // 应用之前的现场
	applied []Rule   // 应用之后面板托管的规则（回滚时用来算差集）
	target  string   // 审计用的一句话描述
	level   string   // 审计级别：write / destructive
	at      time.Time

	mu        sync.Mutex
	confirmed bool
	done      bool // 已经回滚（或正在回滚）——确认与回滚之间只允许一边生效
	timer     *time.Timer
}

type rollbackStore struct {
	mu    sync.Mutex
	items map[string]*pending
}

func newRollbackStore() *rollbackStore {
	return &rollbackStore{items: make(map[string]*pending)}
}

func (s *rollbackStore) add(p *pending) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	// 顺手清掉很久以前的条目，避免长期运行后 map 只涨不跌。
	for id, item := range s.items {
		if now.Sub(item.at) > keepConfirmed {
			delete(s.items, id)
		}
	}
	s.items[p.id] = p
}

func (s *rollbackStore) get(id string) *pending {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.items[id]
}

func newRollbackID() string {
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		return "rb" + time.Now().Format("150405.000000")
	}
	return hex.EncodeToString(b)
}

// armRollback 启动倒计时：到点还没确认就恢复到应用前的快照。
func (s *server) armRollback(p *pending) {
	s.armRollbackAfter(p, rollbackWindow)
}

// armRollbackAfter 按指定剩余时间武装计时器（启动恢复时用，不重置原截止时间）。
func (s *server) armRollbackAfter(p *pending, d time.Duration) {
	if d < 0 {
		d = 0
	}
	p.timer = time.AfterFunc(d, func() { s.autoRollback(p) })
}

func (s *server) autoRollback(p *pending) {
	p.mu.Lock()
	if p.confirmed || p.done {
		p.mu.Unlock()
		return
	}
	p.done = true
	p.mu.Unlock()

	// 定时器里没有请求的 context，自己给一个上限，别让一次卡住的恢复把 goroutine 挂死。
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := s.restorePending(ctx, p); err != nil {
		log.Printf("[%s] 自动回滚失败: %v", pluginName, err)
		return
	}
	audit(nil, "rule.rollback", p.level, p.target, "rolledback",
		"超过 "+humanWindow()+" 没有确认，已自动恢复到应用前的状态")
}

// humanWindow 把窗口时长说成人话。
func humanWindow() string {
	secs := int(rollbackWindow / time.Second)
	if secs <= 0 {
		return "设定的时间"
	}
	return strconv.Itoa(secs) + " 秒"
}

// restorePending 把现场恢复到这次变更之前。
func (s *server) restorePending(ctx context.Context, p *pending) error {
	be := newBackend(p.backend, s.run)
	if be == nil {
		err := errBackendGone
		audit(nil, "rule.rollback", p.level, p.target, "failed", "后端 "+p.backend+" 已不可用，无法自动恢复")
		return err
	}
	ensure, err := be.PlanEnsure(ctx)
	if err != nil {
		audit(nil, "rule.rollback", p.level, p.target, "failed", clip(err.Error(), 200))
		return err
	}
	restore, err := be.PlanRestore(p.snap, p.applied)
	if err != nil {
		audit(nil, "rule.rollback", p.level, p.target, "failed", clip(err.Error(), 200))
		return err
	}
	if err := s.runCommands(ctx, append(ensure, restore...)); err != nil {
		audit(nil, "rule.rollback", p.level, p.target, "failed", clip(err.Error(), 300))
		return err
	}
	if err := s.store.Save(p.backend, p.snap.Rules); err != nil {
		log.Printf("[%s] 回滚后写回规则清单失败: %v", pluginName, err)
	}
	// 恢复成功：落盘的未确认记录可以删了（失败时保留，下次启动再试）。
	removePersistedPending(p.id)
	audit(nil, "rule.rollback", p.level, p.target, "ok", "已恢复到应用前的状态（后端 "+p.backend+"）")
	return nil
}
