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

package main

import (
	"compress/gzip"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestBackupAndRestoreFlow(t *testing.T) {
	s, fr := newTestEnv(t)
	id := createTestConn(t, s)
	dump := "CREATE TABLE `users` (id int);\nINSERT INTO `users` VALUES (1);\n"
	fr.streamFn["mysqldump"] = func(req execRequest, out io.Writer) (execResult, error) {
		_, _ = out.Write([]byte(dump))
		return execResult{}, nil
	}

	code, out := s.do(t, http.MethodPost, "/api/backup", map[string]any{"conn": id, "db": "app_db"})
	if code != http.StatusOK || out["ok"] != true {
		t.Fatalf("备份失败: %d %v", code, out)
	}
	file, _ := out["file"].(string)
	if file != "app_db-20261130-221500.sql.gz" {
		t.Fatalf("备份文件名不对: %q", file)
	}

	// 备份必须是合法 gzip，内容与 mysqldump 输出一致
	zipped := mustReadFile(t, filepath.Join(s.backupDir(), file))
	zr, err := gzip.NewReader(strings.NewReader(zipped))
	if err != nil {
		t.Fatalf("备份不是合法 gzip: %v", err)
	}
	plain, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	if string(plain) != dump {
		t.Fatalf("备份内容不对:\n%s", plain)
	}

	// mysqldump 的参数必须带一致性导出相关项
	calls := fr.callsFor("mysqldump")
	args := strings.Join(calls[len(calls)-1].Args, " ")
	for _, want := range []string{"--single-transaction", "--routines", "--triggers", "app_db"} {
		if !strings.Contains(args, want) {
			t.Errorf("mysqldump 参数缺 %q: %s", want, args)
		}
	}

	// 列表
	code, out = s.do(t, http.MethodGet, "/api/backups", nil)
	if code != http.StatusOK {
		t.Fatalf("备份列表失败: %d", code)
	}
	list, _ := out["backups"].([]any)
	if len(list) != 1 {
		t.Fatalf("应有 1 个备份，实际 %v", list)
	}

	// 下载
	code, raw := s.doRaw(t, http.MethodGet, "/api/backups/"+file, nil)
	if code != http.StatusOK {
		t.Fatalf("下载失败: %d", code)
	}
	if string(raw) != zipped {
		t.Errorf("下载内容与磁盘不一致")
	}

	// 文件名白名单：曲线路径一律拒绝
	for _, bad := range []string{"a..b.sql.gz", "x.sql", "y.sql.gz.part"} {
		if code, _ := s.do(t, http.MethodGet, "/api/backups/"+bad, nil); code != http.StatusBadRequest {
			t.Errorf("非法文件名 %q 应 400，实际 %d", bad, code)
		}
	}
	if code, _ := s.do(t, http.MethodGet, "/api/backups/nothing.sql.gz", nil); code != http.StatusNotFound {
		t.Errorf("不存在的备份应 404，实际 %d", code)
	}

	// 恢复：先拦「没输库名」，再放行并确认自动备份发生过
	code, out = s.do(t, http.MethodPost, "/api/restore", map[string]any{
		"conn": id, "db": "app_db", "file": file, "confirm_db": "wrong",
	})
	if code != http.StatusBadRequest {
		t.Fatalf("确认库名不对应被拒: %d %v", code, out)
	}
	fr.clock.advance(time.Second) // 避免自动备份与手动备份撞同一个时间戳
	code, out = s.do(t, http.MethodPost, "/api/restore", map[string]any{
		"conn": id, "db": "app_db", "file": file, "confirm_db": "app_db",
	})
	if code != http.StatusOK || out["ok"] != true {
		t.Fatalf("恢复失败: %d %v", code, out)
	}
	auto, _ := out["backup"].(string)
	if auto != "app_db-20261130-221501.sql.gz" {
		t.Fatalf("恢复前应自动备份一次，实际 %q", auto)
	}
	_, out = s.do(t, http.MethodGet, "/api/backups", nil)
	list, _ = out["backups"].([]any)
	if len(list) != 2 {
		t.Fatalf("恢复后应有 2 个备份（手动 + 自动），实际 %v", list)
	}
	// 恢复命令走 mysql 的 stdin（gzip 在插件里解开）
	if calls := fr.callsFor("mysql"); len(calls) == 0 {
		t.Errorf("恢复应调用 mysql")
	} else if !strings.Contains(strings.Join(calls[len(calls)-1].Args, " "), "-D app_db") {
		t.Errorf("恢复应指定目标库: %v", calls[len(calls)-1].Args)
	}
}

// TestRestoreAbortsWhenAutoBackupFails 守「没有退路就不动数据」。
func TestRestoreAbortsWhenAutoBackupFails(t *testing.T) {
	s, fr := newTestEnv(t)
	id := createTestConn(t, s)
	// 先造一个备份文件出来，让恢复流程能走到「先备份」这一步
	fr.streamFn["mysqldump"] = func(req execRequest, out io.Writer) (execResult, error) {
		_, _ = out.Write([]byte("SELECT 1;\n"))
		return execResult{}, nil
	}
	if code, out := s.do(t, http.MethodPost, "/api/backup", map[string]any{"conn": id, "db": "app_db"}); code != http.StatusOK {
		t.Fatalf("准备备份失败: %d %v", code, out)
	}
	// 让自动备份失败
	fr.streamFn["mysqldump"] = func(req execRequest, out io.Writer) (execResult, error) {
		return execResult{ExitCode: 2, Stderr: []byte("mysqldump: Got error: 1045")}, nil
	}
	fr.clock.advance(time.Second)

	code, out := s.do(t, http.MethodPost, "/api/restore", map[string]any{
		"conn": id, "db": "app_db", "file": "app_db-20261130-221500.sql.gz", "confirm_db": "app_db",
	})
	if code == http.StatusOK {
		t.Fatalf("自动备份失败时不该继续恢复: %v", out)
	}
	msg, _ := out["error"].(string)
	if !strings.Contains(msg, "已放弃恢复") {
		t.Errorf("错误文案要说明已放弃恢复: %q", msg)
	}
	if calls := fr.callsFor("mysql"); len(calls) != 0 {
		t.Errorf("放弃恢复时不该调用 mysql: %v", calls)
	}
}
