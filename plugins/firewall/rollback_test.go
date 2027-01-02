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
	"net/http"
	"testing"
	"time"
)

// withShortWindow 把 30 秒的确认窗口压到几十毫秒：真实等 30 秒既慢又容易 flaky，
// 而「到点自动恢复」的逻辑和窗口长短无关。
func withShortWindow(t *testing.T) {
	t.Helper()
	old := rollbackWindow
	rollbackWindow = 50 * time.Millisecond
	t.Cleanup(func() { rollbackWindow = old })
}

// waitFor 轮询等待某个条件成立（最多 3 秒），避免用固定 sleep 猜时间。
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("等待超时：%s", what)
}

// TestAutoRollbackWhenNotConfirmed 守「30 秒不确认就自己恢复」这条兜底。
//
// 这是整个插件最重要的一条安全网：改错防火墙会把人锁在门外，
// 靠「用户一定会点确认」不保险，必须到点自动退回快照。
func TestAutoRollbackWhenNotConfirmed(t *testing.T) {
	withShortWindow(t)
	f := newFakeRunner()
	nftReady(f)
	s := newTestServer(t, f, backendNFT)

	w, body := doJSON(t, s, "POST", "/api/apply",
		`{"op":"add","rule":{"action":"allow","proto":"tcp","port":"8080"},"backend":"nftables"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("应用失败: %s", w.Body.String())
	}
	if body["expires_in"].(float64) != 0 {
		t.Logf("窗口被压缩后 expires_in=%v（只影响界面倒计时数字，不影响自动回滚）", body["expires_in"])
	}
	f.reset()

	waitFor(t, "自动回滚执行 nft flush table inet iotapanel", func() bool {
		return f.has("nft", "flush", "table", "inet", "iotapanel")
	})

	// 审计里必须有 result=rolledback 这一条（面板的审计页要靠它把事故串起来）
	// 注意要等它落盘：恢复命令执行完才会写审计，和上面那条命令不是同一时刻。
	waitFor(t, "审计写入 result=rolledback", func() bool {
		for _, rec := range readAudit(t) {
			if rec["result"] == "rolledback" {
				return true
			}
		}
		return false
	})
	for _, rec := range readAudit(t) {
		if rec["result"] == "rolledback" && rec["target"] == "" {
			t.Errorf("回滚审计缺少 target: %v", rec)
		}
	}

	// 恢复完成后，面板托管的规则清单应该回到应用前（脚本里预置的那 1 条），
	// 新加的 8080 规则必须消失。
	waitFor(t, "托管清单回到应用前", func() bool {
		got := s.store.Load(backendNFT)
		if len(got) != 1 {
			return false
		}
		return got[0].ID == "aa11bb22cc33"
	})
	for _, r := range s.store.Load(backendNFT) {
		if r.Port == "8080" {
			t.Errorf("回滚后不该还留着新加的规则: %v", r)
		}
	}
}

// TestConfirmStopsRollback 守「点过保持生效就不会再自动回滚」。
func TestConfirmStopsRollback(t *testing.T) {
	withShortWindow(t)
	f := newFakeRunner()
	nftReady(f)
	s := newTestServer(t, f, backendNFT)

	w, body := doJSON(t, s, "POST", "/api/apply",
		`{"op":"add","rule":{"action":"allow","proto":"tcp","port":"8080"},"backend":"nftables"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("应用失败: %s", w.Body.String())
	}
	id := body["rollback_id"].(string)
	w, _ = doJSON(t, s, "POST", "/api/apply/"+id+"/confirm", `{}`)
	if w.Code != http.StatusOK {
		t.Fatalf("确认失败: %s", w.Body.String())
	}
	// 确认接口要幂等：重复点不该报错
	w, _ = doJSON(t, s, "POST", "/api/apply/"+id+"/confirm", `{}`)
	if w.Code != http.StatusOK {
		t.Errorf("重复确认应幂等，实际 %d", w.Code)
	}
	f.reset()
	time.Sleep(3 * rollbackWindow)
	if f.has("nft", "flush", "table", "inet", "iotapanel") {
		t.Error("确认之后不该再自动回滚")
	}
	if got := s.store.Load(backendNFT); len(got) != 2 {
		t.Errorf("确认后托管清单应保留「原有的 1 条 + 新加的 1 条」，实际 %v", got)
	}
}

// TestImmediateRollback 守「立即回滚」按钮：马上恢复，并写审计 rolledback。
func TestImmediateRollback(t *testing.T) {
	f := newFakeRunner()
	nftReady(f)
	s := newTestServer(t, f, backendNFT)

	w, body := doJSON(t, s, "POST", "/api/apply",
		`{"op":"add","rule":{"action":"allow","proto":"tcp","port":"8080"},"backend":"nftables"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("应用失败: %s", w.Body.String())
	}
	id := body["rollback_id"].(string)
	w, _ = doJSON(t, s, "POST", "/api/rollback/"+id, `{}`)
	if w.Code != http.StatusOK {
		t.Fatalf("回滚失败: %s", w.Body.String())
	}
	if !f.has("nft", "flush", "table", "inet", "iotapanel") {
		t.Errorf("应立即执行恢复命令，实际调用: %v", f.calls)
	}
	// 再点一次：已经回滚过了，应明确告诉用户（409），而不是再恢复一次
	w, _ = doJSON(t, s, "POST", "/api/rollback/"+id, `{}`)
	if w.Code != http.StatusConflict {
		t.Errorf("重复回滚应返回 409，实际 %d", w.Code)
	}
	recs := readAudit(t)
	last := recs[len(recs)-1]
	if last["result"] != "rolledback" {
		t.Errorf("最后一次审计应为 rolledback，实际 %v", last)
	}
}

// TestRollbackUnknownID 守「拿旧/不存在的 id 来回滚」给出可操作提示。
func TestRollbackUnknownID(t *testing.T) {
	f := newFakeRunner()
	nftReady(f)
	s := newTestServer(t, f, backendNFT)
	w, body := doJSON(t, s, "POST", "/api/rollback/nope", `{}`)
	if w.Code != http.StatusNotFound {
		t.Fatalf("未知 id 应 404，实际 %d", w.Code)
	}
	if msg, _ := body["error"].(string); msg == "" {
		t.Error("应给出说明")
	}
	w, _ = doJSON(t, s, "POST", "/api/apply/nope/confirm", `{}`)
	if w.Code != http.StatusNotFound {
		t.Errorf("确认未知 id 应 404，实际 %d", w.Code)
	}
}

// TestRollbackRestoresDefaultPolicyToo 守「改默认策略同样是可回滚的」：
// 恢复时要按快照把兜底 drop 规则补回去，否则回滚只回滚了规则、没回滚策略。
func TestRollbackRestoresDefaultPolicyToo(t *testing.T) {
	f := newFakeRunner()
	nftReady(f)
	s := newTestServer(t, f, backendNFT)

	w, body := doJSON(t, s, "PUT", "/api/default-policy",
		`{"in":"accept","out":"accept","confirm":"yes","ssh_port":"22","backend":"nftables"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("改默认策略失败: %s", w.Body.String())
	}
	id := body["rollback_id"].(string)
	f.reset()
	if w, _ := doJSON(t, s, "POST", "/api/rollback/"+id, `{}`); w.Code != http.StatusOK {
		t.Fatalf("回滚失败: %s", w.Body.String())
	}
	// 快照里入站是 drop（链尾有兜底 drop 规则），恢复必须把它补回来
	waitFor(t, "恢复兜底 drop 规则", func() bool {
		return f.hasPrefix("nft", "add", "rule", "inet", "iotapanel", "input")
	})
	found := false
	for _, c := range f.calls {
		if c.Name == "nft" && len(c.Args) > 6 && c.Args[0] == "add" && c.Args[len(c.Args)-1] == `"iota:policy-in"` {
			found = true
		}
	}
	if !found {
		t.Errorf("恢复时应把兜底 drop 规则补回链尾，实际调用: %v", f.calls)
	}
}
