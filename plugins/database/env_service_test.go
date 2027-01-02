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
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
)

func TestEnvGatedBySystemEnabled(t *testing.T) {
	s, fr := newTestEnv(t)
	fr.units = []string{"mariadb.service"}
	fr.active = true

	// 默认开启
	code, out := s.do(t, http.MethodGet, "/api/env", nil)
	if code != http.StatusOK {
		t.Fatalf("env 失败: %d", code)
	}
	if out["installed"] != true || out["running"] != true || out["unit"] != "mariadb.service" {
		t.Fatalf("环境探测结果不对: %v", out)
	}
	if out["version"] != "10.11.6-MariaDB" {
		t.Errorf("版本解析不对: %v", out["version"])
	}
	if out["package"] != "mariadb-server" {
		t.Errorf("默认安装包应是 mariadb-server: %v", out["package"])
	}

	// 关掉系统操作：连 systemctl 都不该再被调用
	if code, out := s.do(t, http.MethodPost, "/api/config", map[string]any{"system_enabled": false, "notice_seen": true}); code != http.StatusOK {
		t.Fatalf("保存设置失败: %d %v", code, out)
	}
	before := len(fr.callsFor("systemctl"))
	code, out = s.do(t, http.MethodGet, "/api/env?refresh=1", nil)
	if code != http.StatusOK {
		t.Fatalf("env 失败: %d", code)
	}
	if out["system_enabled"] != false {
		t.Errorf("应回显 system_enabled=false: %v", out)
	}
	if after := len(fr.callsFor("systemctl")); after != before {
		t.Errorf("关掉系统操作后仍调用了 systemctl（%d -> %d）", before, after)
	}

	// 关掉后安装与启停都要 403
	if code, out := s.do(t, http.MethodPost, "/api/env/install", nil); code != http.StatusForbidden {
		t.Errorf("关闭后安装应 403，实际 %d %v", code, out)
	}
	if code, out := s.do(t, http.MethodPost, "/api/env/restart", nil); code != http.StatusForbidden {
		t.Errorf("关闭后重启应 403，实际 %d %v", code, out)
	}
}

func TestInstallAndServiceActions(t *testing.T) {
	s, fr := newTestEnv(t)
	fr.units = []string{"mariadb.service"}
	fr.active = true
	fr.runFn["apt-get"] = func(req execRequest) (execResult, error) {
		return execResult{Stdout: []byte("Setting up mariadb-server (1:10.11.6-1) ...\n")}, nil
	}

	code, out := s.do(t, http.MethodPost, "/api/env/install", nil)
	if code != http.StatusOK || out["ok"] != true {
		t.Fatalf("安装应成功: %d %v", code, out)
	}
	if out["package"] != "mariadb-server" {
		t.Errorf("安装包名不对: %v", out["package"])
	}
	aptCalls := fr.callsFor("apt-get")
	if len(aptCalls) != 1 {
		t.Fatalf("应只调用一次 apt-get，实际 %d", len(aptCalls))
	}
	if got := strings.Join(aptCalls[0].Args, " "); got != "install -y mariadb-server" {
		t.Fatalf("安装命令不对: %q", got)
	}

	// 启停：unit 只能来自探测结果
	code, out = s.do(t, http.MethodPost, "/api/env/restart", nil)
	if code != http.StatusOK || out["ok"] != true {
		t.Fatalf("重启应成功: %d %v", code, out)
	}
	sc := fr.callsFor("systemctl")
	last := sc[len(sc)-1]
	if strings.Join(last.Args, " ") != "restart mariadb.service" {
		t.Fatalf("启停命令不对: %v", last.Args)
	}

	// 没探测到服务时不允许「猜」一个 unit 去操作
	fr.units = nil
	s.invalidateEnv()
	if code, out := s.do(t, http.MethodPost, "/api/env/start", nil); code != http.StatusBadRequest {
		t.Errorf("没有服务时应 400，实际 %d %v", code, out)
	}
}

func TestAuditLogEntries(t *testing.T) {
	s, _ := newTestEnv(t)
	id := createTestConn(t, s)
	longSQL := "SELECT '" + strings.Repeat("a", 200) + "'"
	if code, out := s.do(t, http.MethodPost, "/api/query", map[string]any{"conn": id, "sql": longSQL, "mode": "read"}); code != http.StatusOK {
		t.Fatalf("查询失败: %d %v", code, out)
	}

	raw := mustReadFile(t, filepath.Join(s.home, "logs", auditFileName))
	lines := strings.Split(strings.TrimSpace(raw), "\n")
	if len(lines) < 2 {
		t.Fatalf("审计日志行数不对: %d\n%s", len(lines), raw)
	}
	var rec map[string]any
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &rec); err != nil {
		t.Fatalf("审计行不是合法 JSON: %v\n%s", err, lines[len(lines)-1])
	}
	if rec["plugin"] != pluginName {
		t.Errorf("plugin 字段不对: %v", rec["plugin"])
	}
	if rec["action"] != "db.query" {
		t.Errorf("action 字段不对: %v", rec["action"])
	}
	if rec["level"] != levelRead {
		t.Errorf("只读查询应记 level=read，实际 %v", rec["level"])
	}
	detail, _ := rec["detail"].(string)
	if !strings.Contains(detail, "SELECT") {
		t.Errorf("detail 里应能看出执行了什么: %q", detail)
	}
	// 只记前 80 字符：整条 SQL（200+ 字符）不能被抄进审计
	if strings.Contains(detail, strings.Repeat("a", 81)) {
		t.Errorf("审计里的 SQL 超过 80 字符: %q", detail)
	}
	if strings.Contains(raw, "s3cr3t-pw") {
		t.Fatalf("审计日志里出现了密码:\n%s", raw)
	}
	if _, ok := rec["ip"]; !ok {
		t.Errorf("审计缺少 ip 字段")
	}
}
