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

package db

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func openTestDB(t *testing.T) *DB {
	t.Helper()
	d, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestOpenAndUserCRUD(t *testing.T) {
	d := openTestDB(t)
	defer d.Close()

	if ok, _ := d.HasAdmin(); ok {
		t.Fatal("fresh DB should have no admin")
	}
	if err := d.CreateUser(User{Username: "admin", PasswordHash: "h", Salt: "s"}); err != nil {
		t.Fatal(err)
	}
	if err := d.CreateUser(User{Username: "admin", PasswordHash: "h2", Salt: "s2"}); err == nil {
		t.Fatal("duplicate username accepted")
	}
	u, err := d.GetUserByName("admin")
	if err != nil || u.Username != "admin" {
		t.Fatalf("GetUserByName failed: %v %+v", err, u)
	}
	if ok, _ := d.HasAdmin(); !ok {
		t.Fatal("HasAdmin should be true after CreateUser")
	}
	if err := d.UpdatePassword("admin", "newhash", "newsalt"); err != nil {
		t.Fatal(err)
	}
	if u, _ := d.GetUserByName("admin"); u.PasswordHash != "newhash" || u.Salt != "newsalt" {
		t.Fatal("UpdatePassword did not persist")
	}
}

func TestPluginLifecycle(t *testing.T) {
	d := openTestDB(t)
	defer d.Close()

	if d.IsInstalled("hello") {
		t.Fatal("fresh DB should not have plugins")
	}
	if err := d.UpsertPlugin(PluginRecord{Name: "hello", Title: "Hello", Version: "0.1.0"}); err != nil {
		t.Fatal(err)
	}
	if !d.IsInstalled("hello") {
		t.Fatal("plugin should be installed after upsert")
	}
	if err := d.SetKeepalive("hello", true); err != nil {
		t.Fatal(err)
	}
	if !d.IsKeepalive("hello") {
		t.Fatal("keepalive flag not persisted")
	}
	recs, _ := d.ListPlugins()
	if len(recs) != 1 || recs[0].Name != "hello" {
		t.Fatalf("ListPlugins wrong: %+v", recs)
	}
	// 升级：同名单次 upsert 不重复
	if err := d.UpsertPlugin(PluginRecord{Name: "hello", Title: "Hello v2", Version: "0.2.0"}); err != nil {
		t.Fatal(err)
	}
	recs, _ = d.ListPlugins()
	if len(recs) != 1 || recs[0].Version != "0.2.0" {
		t.Fatalf("upsert should update in place: %+v", recs)
	}
	if err := d.DeletePlugin("hello"); err != nil {
		t.Fatal(err)
	}
	if d.IsInstalled("hello") {
		t.Fatal("plugin should be uninstalled")
	}
}

func TestSessions(t *testing.T) {
	d := openTestDB(t)
	defer d.Close()

	if err := d.CreateSession(Session{TokenHash: "abc", JTI: "j1", Username: "admin"}); err != nil {
		t.Fatal(err)
	}
	if err := d.CreateSession(Session{TokenHash: "def", JTI: "j2", Username: "admin"}); err != nil {
		t.Fatal(err)
	}
	if _, found := d.GetSessionByTokenHash("abc"); !found {
		t.Fatal("session lookup failed")
	}
	// 单账号单会话：保留 j1，踢掉 j2
	n, err := d.RevokeOtherSessions("admin", "j1")
	if err != nil || n != 1 {
		t.Fatalf("RevokeOtherSessions = %d, %v; want 1", n, err)
	}
	s, found := d.GetSessionByTokenHash("def")
	if !found || !s.Revoked {
		t.Fatal("revoked session should be marked")
	}
	// 按令牌指纹吊销（logout）
	if err := d.RevokeSessionByTokenHash("abc"); err != nil {
		t.Fatal(err)
	}
	if s, _ := d.GetSessionByTokenHash("abc"); !s.Revoked {
		t.Fatal("logout should revoke by token hash")
	}
}

// TestRevokeOtherSessionsIncludingAPI 守住「改密/强制下线必须连 API 会话一起吊销」：
// mcp-agent 这类客户端持有 api:true 的会话，如果口令轮换后它仍然有效，
// 等于泄露的凭据永远无法收回。
func TestRevokeOtherSessionsIncludingAPI(t *testing.T) {
	d := openTestDB(t)
	defer d.Close()

	if err := d.CreateSession(Session{TokenHash: "web", JTI: "web1", Username: "admin"}); err != nil {
		t.Fatal(err)
	}
	if err := d.CreateSession(Session{TokenHash: "api", JTI: "api1", Username: "admin", API: true}); err != nil {
		t.Fatal(err)
	}

	// 登录互踢语义不变：API 会话不参与。
	if n, err := d.RevokeOtherSessions("admin", "web1"); err != nil || n != 0 {
		t.Fatalf("RevokeOtherSessions = %d, %v；API 会话不应被登录互踢", n, err)
	}
	// 改密/全部下线语义：API 会话也必须吊销。
	if n, err := d.RevokeOtherSessionsIncludingAPI("admin", "web1"); err != nil || n != 1 {
		t.Fatalf("RevokeOtherSessionsIncludingAPI = %d, %v；期望吊销 1 个 API 会话", n, err)
	}
	if s, _ := d.GetSessionByTokenHash("api"); !s.Revoked {
		t.Fatal("API 会话在改密后仍然有效")
	}
	if s, _ := d.GetSessionByTokenHash("web"); s.Revoked {
		t.Fatal("当前会话不应被吊销")
	}
}

func TestBackupFallbackAndTmpCleanup(t *testing.T) {
	home := t.TempDir()
	d, err := Open(home)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.CreateUser(User{Username: "admin", PasswordHash: "h", Salt: "s"}); err != nil {
		t.Fatal(err)
	}
	d.Close()

	// 主文件损坏 → Open 应回退到 .bak
	if err := os.WriteFile(filepath.Join(home, "data", "panel.json"), []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	d2, err := Open(home)
	if err != nil {
		t.Fatalf("should fall back to .bak: %v", err)
	}
	if ok, _ := d2.HasAdmin(); !ok {
		t.Fatal("admin record lost after .bak fallback")
	}
	d2.Close()

	// 残留 .tmp 应在下次 Open 时被清理
	tmpPath := filepath.Join(home, "data", "panel.json.tmp")
	if err := os.WriteFile(tmpPath, []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}
	d3, err := Open(home)
	if err != nil {
		t.Fatal(err)
	}
	d3.Close()
	if _, err := os.Stat(tmpPath); !os.IsNotExist(err) {
		t.Fatal(".tmp should be removed on Open")
	}
}

// TestSaveThenDirSync 守「save 成功后：文件内容正确，且父目录 fsync 不报错」。
// 目录 fsync 是 rename 之后把目录项也刷盘的那一步：缺了它，掉电后可能出现
// 「新数据写好了，但 panel.json 这个名字指回旧文件/不存在」。
func TestSaveThenDirSync(t *testing.T) {
	home := t.TempDir()
	d, err := Open(home)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.CreateUser(User{Username: "admin", PasswordHash: "h", Salt: "s"}); err != nil {
		t.Fatal(err)
	}
	// 保存的内容必须立刻能从磁盘读回（而不是只在内存里）
	dataPath := filepath.Join(home, "data", "panel.json")
	raw, err := os.ReadFile(dataPath)
	if err != nil {
		t.Fatalf("save 之后应能读到 panel.json: %v", err)
	}
	var st storeData
	if err := json.Unmarshal(raw, &st); err != nil {
		t.Fatalf("panel.json 不是合法 JSON: %v", err)
	}
	if len(st.Users) != 1 || st.Users[0].Username != "admin" || st.Users[0].PasswordHash != "h" {
		t.Fatalf("落盘内容不正确: %+v", st.Users)
	}
	// .tmp 应已被 rename 掉，不留残骸
	if _, err := os.Stat(dataPath + ".tmp"); !os.IsNotExist(err) {
		t.Fatalf("save 之后不应残留 .tmp: %v", err)
	}

	// 父目录 fsync：Unix 下真的 open+Sync 目录，必须成功
	if err := syncDir(filepath.Dir(dataPath)); err != nil {
		t.Fatalf("syncDir(数据目录) 报错: %v", err)
	}
	if runtime.GOOS != "windows" {
		// 反向确认 syncDir 不是在空转：不存在的目录必须报错
		// （Windows 版是显式空实现，这条断言只在 Unix 上成立）
		if err := syncDir(filepath.Join(home, "data", "does-not-exist")); err == nil {
			t.Fatal("syncDir 对不存在的目录应报错，说明它确实打开了目录")
		}
	}

	d.Close()
}
