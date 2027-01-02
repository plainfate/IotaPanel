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
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// waitForAudit 等待后台回滚 goroutine 真正结束。
//
// autoRollback 在定时器 goroutine 里执行，最后一步是写审计；测试若在「命令已执行」时
// 就返回，清理函数会先恢复全局 auditDir/stateDir，而 goroutine 还在读它们——
// -race 会报 data race。等到审计落盘再返回，既确认回滚完成，也保证 goroutine 已退出。
func waitForAudit(t *testing.T, substr string) {
	t.Helper()
	path := filepath.Join(auditDir, auditFileName)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(path)
		if err == nil && strings.Contains(string(data), substr) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("等待审计记录 %q 超时", substr)
}

// testPending 构造一个可落盘的未确认变更。
func testPending(at time.Time) *pending {
	return &pending{
		id:      "rb-test-1",
		backend: "ufw",
		snap: snapshot{
			Backend:    "ufw",
			DefaultIn:  policyAccept,
			DefaultOut: policyAccept,
			Rules:      []Rule{{Action: actionAllow, Proto: "tcp", Port: "22", Managed: true}},
			At:         at,
		},
		applied: []Rule{{Action: actionAllow, Proto: "tcp", Port: "22", Managed: true}},
		target:  "22/tcp",
		level:   "write",
		at:      at,
	}
}

func TestPersistPendingRoundTrip(t *testing.T) {
	f := newFakeRunner()
	newTestServer(t, f, "ufw")
	p := testPending(time.Now())
	expires := p.at.Add(rollbackWindow)
	persistPending(p, expires)

	path := filepath.Join(pendingStoreDir(), p.id+".json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("回滚记录未落盘: %v", err)
	}
	var rec persistedPending
	if err := json.Unmarshal(data, &rec); err != nil {
		t.Fatalf("回滚记录不是合法 JSON: %v", err)
	}
	if rec.ID != p.id || rec.Backend != p.backend || len(rec.Applied) != 1 || rec.Target != p.target {
		t.Fatalf("回滚记录内容不一致: %+v", rec)
	}
	if !rec.ExpiresAt.Equal(expires) {
		t.Errorf("过期时间 = %v，期望 %v", rec.ExpiresAt, expires)
	}

	removePersistedPending(p.id)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("删除后记录仍在: %v", err)
	}
}

// TestRecoverExpiredPendingRollsBack 守住「应用后崩溃/重启，过期未确认的变更仍会自动回滚」。
func TestRecoverExpiredPendingRollsBack(t *testing.T) {
	f := newFakeRunner()
	s := newTestServer(t, f, "ufw")
	p := testPending(time.Now().Add(-2 * rollbackWindow))
	persistPending(p, p.at.Add(rollbackWindow))

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	s.recoverPendingSync(ctx)

	if !f.has("ufw", "default", "allow", "incoming") {
		t.Fatalf("过期未确认变更没有触发回滚，已执行命令: %+v", f.calls)
	}
	path := filepath.Join(pendingStoreDir(), p.id+".json")
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("回滚成功后记录应被删除: %v", err)
	}
}

// TestRecoverUnexpiredPendingRearmsTimer 守住「未过期的记录重启后仍会在原截止时间回滚」。
func TestRecoverUnexpiredPendingRearmsTimer(t *testing.T) {
	f := newFakeRunner()
	s := newTestServer(t, f, "ufw")
	now := time.Now()
	p := testPending(now)
	persistPending(p, now.Add(150*time.Millisecond))

	s.recoverPending()
	if got := s.rolls.get(p.id); got == nil {
		t.Fatal("未过期的记录没有放回 rollbackStore")
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if f.has("ufw", "default", "allow", "incoming") {
			waitForAudit(t, "rule.rollback")
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("重启后未过期的变更没有在截止时间回滚，已执行命令: %+v", f.calls)
}

// TestRecoverCorruptPendingDoesNotCrash 守住损坏记录不阻塞启动。
func TestRecoverCorruptPendingDoesNotCrash(t *testing.T) {
	f := newFakeRunner()
	s := newTestServer(t, f, "ufw")
	dir := pendingStoreDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	bad := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(bad, []byte("not-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	s.recoverPending()
	if _, err := os.Stat(bad + ".corrupt"); err != nil {
		t.Fatalf("损坏记录应改名为 .corrupt 留证: %v", err)
	}
}
