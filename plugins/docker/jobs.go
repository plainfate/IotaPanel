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

// 本文件是「长耗时命令」的后台任务表。
//
// 为什么必须有它：面板网关等插件响应首字节的超时只有 30 秒（internal/gateway 的
// responseHeaderTimeout），而拉取镜像要几分钟。同步返回的结果一定是网关 502，
// 用户看到的是「拉取失败」，命令其实还在跑——最糟的那种反馈。
// 于是长任务统一走「立刻返回 job_id → 前端轮询 api/jobs/{id}」。

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"sync"
	"time"
)

const (
	jobRunning = "running"
	jobDone    = "done"
	jobFailed  = "failed"

	// jobOutputLimit 是任务输出留在内存里的上限：拉取镜像的进度行很多，
	// 界面上只需要看得到尾部（出错原因通常就在最后几行）。
	jobOutputLimit = 8 << 10

	// jobKeep / jobMaxLen 是任务记录的保留策略：面板是常驻进程，
	// 不清理的话 map 会一直涨。
	jobKeep   = 30 * time.Minute
	jobMaxLen = 60
)

// job 是一个后台任务快照（直接序列化给前端）。
type job struct {
	ID         string `json:"id"`
	Kind       string `json:"kind"`   // image.pull / compose.up / compose.down / compose.restart
	Target     string `json:"target"` // 镜像名或项目名
	State      string `json:"state"`  // running | done | failed
	Output     string `json:"output"`
	Error      string `json:"error,omitempty"`
	StartedAt  string `json:"started_at"`
	FinishedAt string `json:"finished_at,omitempty"`
	DurationMS int64  `json:"duration_ms"`
	Truncated  bool   `json:"output_truncated,omitempty"`

	// 以下字段只用于审计，不序列化
	started  time.Time
	finished time.Time
	ip       string
	action   string
	level    string
}

// jobStore 是并发安全的任务表。
type jobStore struct {
	mu    sync.Mutex
	items map[string]*job
	order []string
}

func newJobStore() *jobStore {
	return &jobStore{items: make(map[string]*job, 8)}
}

// start 在后台跑 fn 并立刻返回任务 ID。
// timeout 按任务类型给（拉镜像是 10 分钟，compose 是 5 分钟）。
func (st *jobStore) start(kind, target, ip, action, level string, timeout time.Duration,
	fn func(context.Context) (string, error)) *job {
	now := time.Now()
	j := &job{
		ID:        newID(),
		Kind:      kind,
		Target:    target,
		State:     jobRunning,
		StartedAt: now.Format(time.RFC3339),
		started:   now,
		ip:        ip,
		action:    action,
		level:     level,
	}
	st.mu.Lock()
	st.items[j.ID] = j
	st.order = append(st.order, j.ID)
	st.pruneLocked()
	snapshot := j.snapshot()
	st.mu.Unlock()

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		out, err := fn(ctx)

		st.mu.Lock()
		j.finished = time.Now()
		j.FinishedAt = j.finished.Format(time.RFC3339)
		j.DurationMS = j.finished.Sub(j.started).Milliseconds()
		j.Output, j.Truncated = capTailLabel(out, jobOutputLimit, "输出")
		result, detail := "ok", fmt.Sprintf("%dms", j.DurationMS)
		if err != nil {
			j.State = jobFailed
			j.Error = err.Error()
			result, detail = "failed", truncateForErr(err.Error())
		} else {
			j.State = jobDone
		}
		st.mu.Unlock()

		auditIP(ip, action, level, target, result, detail)
	}()
	return &snapshot
}

// get 返回任务快照（复制一份，避免调用方读到正在被后台协程改写的字段）。
func (st *jobStore) get(id string) (job, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	j, ok := st.items[id]
	if !ok {
		return job{}, false
	}
	return j.snapshot(), true
}

func (j *job) snapshot() job { return *j }

// pruneLocked 清掉过期与超量的任务记录（调用方持锁）。
func (st *jobStore) pruneLocked() {
	now := time.Now()
	kept := st.order[:0]
	for _, id := range st.order {
		j := st.items[id]
		if j == nil {
			continue
		}
		if j.State != jobRunning && now.Sub(j.started) > jobKeep {
			delete(st.items, id)
			continue
		}
		kept = append(kept, id)
	}
	st.order = kept
	// 条数兜底：优先丢掉最老的已完成任务，正在跑的一律留着
	for len(st.order) > jobMaxLen {
		idx := 0
		for i, id := range st.order {
			if st.items[id] != nil && st.items[id].State != jobRunning {
				idx = i
				break
			}
		}
		delete(st.items, st.order[idx])
		st.order = append(st.order[:idx], st.order[idx+1:]...)
	}
}

// newID 生成 16 位十六进制 ID（任务 ID 与日志追踪用，不需要密码学强度之外的性质）。
func newID() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%016x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}
