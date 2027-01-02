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
	"io"
	"net/http"
	"strings"
	"testing"
)

// TestQueryReadModeBlocksWrite 是「默认只读 + 显式写模式 + 输入库名」的端到端断言。
func TestQueryReadModeBlocksWrite(t *testing.T) {
	s, fr := newTestEnv(t)
	id := createTestConn(t, s)

	blocked := []map[string]any{
		{"conn": id, "sql": "DROP TABLE users", "mode": "read"},
		{"conn": id, "sql": "DROP TABLE users", "mode": "write"},
		{"conn": id, "sql": "DROP TABLE users", "mode": "write", "confirm_db": "other_db"},
		{"conn": id, "sql": "DELETE FROM users", "mode": "write"},
		{"conn": id, "sql": "SELECT 1", "mode": "rw"},
	}
	for _, body := range blocked {
		code, out := s.do(t, http.MethodPost, "/api/query", body)
		if code != http.StatusBadRequest {
			t.Errorf("%v 应被拒（400），实际 %d %v", body, code, out)
		}
	}
	if calls := fr.callsFor("mysql"); len(calls) != 0 {
		t.Fatalf("被拒的语句不能真的执行，却产生了 %d 次 mysql 调用", len(calls))
	}

	// 只读查询放行
	code, out := s.do(t, http.MethodPost, "/api/query", map[string]any{"conn": id, "sql": "SELECT 1", "mode": "read"})
	if code != http.StatusOK || out["ok"] != true {
		t.Fatalf("只读查询应成功: %d %v", code, out)
	}
	if out["mode"] != levelRead {
		t.Errorf("应标记为 read 级别，实际 %v", out["mode"])
	}

	// 写模式 + 输入库名才会执行破坏性语句
	code, out = s.do(t, http.MethodPost, "/api/query", map[string]any{
		"conn": id, "sql": "DROP TABLE users", "mode": "write", "confirm_db": "app_db",
	})
	if code != http.StatusOK || out["ok"] != true {
		t.Fatalf("确认后的 DROP 应执行: %d %v", code, out)
	}
	if out["mode"] != levelDestructive {
		t.Errorf("破坏性语句应记为 destructive，实际 %v", out["mode"])
	}
	calls := fr.callsFor("mysql")
	if calls[len(calls)-1].Stdin != "DROP TABLE users;\n" {
		t.Errorf("实际执行的语句不对: %q", calls[len(calls)-1].Stdin)
	}
}

// TestQueryOnlyFirstStatementSent 守「只执行第一条」：
// 分号后面的内容不能进入子进程的 stdin（进了就有被执行的可能）。
func TestQueryOnlyFirstStatementSent(t *testing.T) {
	s, fr := newTestEnv(t)
	id := createTestConn(t, s)

	code, out := s.do(t, http.MethodPost, "/api/query", map[string]any{
		"conn": id, "sql": "SELECT 1; DROP TABLE users", "mode": "read",
	})
	if code != http.StatusOK || out["ok"] != true {
		t.Fatalf("只执行第一条应成功: %d %v", code, out)
	}
	calls := fr.callsFor("mysql")
	stdin := calls[len(calls)-1].Stdin
	if stdin != "SELECT 1;\n" {
		t.Fatalf("喂给 mysql 的应是第一条语句，实际 %q", stdin)
	}
	if strings.Contains(strings.ToUpper(stdin), "DROP") {
		t.Fatalf("被忽略的语句居然进了子进程: %q", stdin)
	}
	warns, _ := out["warnings"].([]any)
	found := false
	for _, w := range warns {
		if s, _ := w.(string); strings.Contains(s, "只执行了第一条") {
			found = true
		}
	}
	if !found {
		t.Errorf("应提示「只执行了第一条」，实际 %v", warns)
	}
}

// TestQueryTruncatesAt500Rows 守行数上限：超出要标记 truncated。
func TestQueryTruncatesAt500Rows(t *testing.T) {
	s, fr := newTestEnv(t)
	id := createTestConn(t, s)
	var b strings.Builder
	b.WriteString("id\n")
	for i := 0; i < 640; i++ {
		b.WriteString("1\n")
	}
	fr.setMySQLOut(b.String())

	code, out := s.do(t, http.MethodPost, "/api/query", map[string]any{"conn": id, "sql": "SELECT id FROM t", "mode": "read"})
	if code != http.StatusOK {
		t.Fatalf("查询失败: %d %v", code, out)
	}
	if out["truncated"] != true {
		t.Errorf("超过 500 行应标记 truncated: %v", out)
	}
	rows, _ := out["rows"].([]any)
	if len(rows) != maxQueryRows {
		t.Errorf("应只返回 %d 行，实际 %d", maxQueryRows, len(rows))
	}
	if got, _ := out["row_count"].(float64); int(got) != maxQueryRows {
		t.Errorf("row_count 应为 %d，实际 %v", maxQueryRows, out["row_count"])
	}
}

// TestQuerySQLFailureIsNotHTTPError 守「数据库报错 = 200 + ok:false」：
// 页面要把数据库的原话显示给用户，而不是一个笼统的 500。
func TestQuerySQLFailureIsNotHTTPError(t *testing.T) {
	s, fr := newTestEnv(t)
	id := createTestConn(t, s)
	fr.setMySQLFailure(1, "ERROR 1146 (42S02): Table 'app_db.nope' doesn't exist")

	code, out := s.do(t, http.MethodPost, "/api/query", map[string]any{"conn": id, "sql": "SELECT * FROM nope", "mode": "read"})
	if code != http.StatusOK {
		t.Fatalf("SQL 报错应是 200，实际 %d %v", code, out)
	}
	if out["ok"] != false {
		t.Errorf("应标记 ok=false: %v", out)
	}
	msg, _ := out["error"].(string)
	if !strings.Contains(msg, "1146") {
		t.Errorf("应把数据库的原话回给页面: %q", msg)
	}
}

func TestSchemaBrowsing(t *testing.T) {
	s, fr := newTestEnv(t)
	id := createTestConn(t, s)
	fr.runFn["mysql"] = func(req execRequest) (execResult, error) {
		b, _ := io.ReadAll(req.Stdin)
		sql := string(b)
		switch {
		case strings.HasPrefix(sql, "SHOW DATABASES"):
			return execResult{Stdout: []byte("Database\napp_db\nmysql\ninformation_schema\n")}, nil
		case strings.HasPrefix(sql, "SHOW TABLES FROM app_db"):
			return execResult{Stdout: []byte("Tables_in_app_db\nusers\norders\n")}, nil
		case strings.HasPrefix(sql, "SHOW COLUMNS FROM users FROM app_db"):
			return execResult{Stdout: []byte("Field\tType\tNull\tKey\tDefault\tExtra\nid\tint(11)\tNO\tPRI\tNULL\tauto_increment\n")}, nil
		}
		return execResult{}, nil
	}

	code, out := s.do(t, http.MethodGet, "/api/schema?conn="+id, nil)
	if code != http.StatusOK {
		t.Fatalf("列库失败: %d %v", code, out)
	}
	dbs, _ := out["databases"].([]any)
	if len(dbs) != 3 {
		t.Fatalf("应有 3 个库，实际 %d: %v", len(dbs), out)
	}
	sys, _ := dbs[1].(map[string]any)
	if sys["system"] != true {
		t.Errorf("mysql 库应标记为系统库: %v", dbs[1])
	}

	code, out = s.do(t, http.MethodGet, "/api/schema?conn="+id+"&db=app_db", nil)
	if code != http.StatusOK {
		t.Fatalf("列表失败: %d %v", code, out)
	}
	tables, _ := out["tables"].([]any)
	if len(tables) != 2 {
		t.Fatalf("应有 2 张表，实际 %v", out["tables"])
	}

	code, out = s.do(t, http.MethodGet, "/api/schema?conn="+id+"&db=app_db&table=users", nil)
	if code != http.StatusOK {
		t.Fatalf("列字段失败: %d %v", code, out)
	}
	cols, _ := out["columns"].([]any)
	if len(cols) != 1 {
		t.Fatalf("应有 1 个字段，实际 %v", out["columns"])
	}
	col, _ := cols[0].(map[string]any)
	if col["name"] != "id" || col["type"] != "int(11)" || col["key"] != "PRI" {
		t.Errorf("字段解析错误: %v", col)
	}

	// 库名/表名必须过白名单（注意 query 里的 ; 要编码，否则 net/url 会直接丢弃这一对参数）
	for _, q := range []string{
		"/api/schema?conn=" + id + "&db=app_db%3Bdrop",
		"/api/schema?conn=" + id + "&db=app_db&table=users%60",
	} {
		if code, out := s.do(t, http.MethodGet, q, nil); code != http.StatusBadRequest {
			t.Errorf("%s 应被拒（400），实际 %d %v", q, code, out)
		}
	}
}
