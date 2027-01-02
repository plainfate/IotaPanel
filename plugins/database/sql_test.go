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
	"fmt"
	"strings"
	"testing"
)

// TestAnalyzeSQLReadOnlyWhitelist 守「默认只读」：
// 白名单里的语句必须放行，否则默认模式连看一眼都做不到。
func TestAnalyzeSQLReadOnlyWhitelist(t *testing.T) {
	for _, sql := range []string{
		"SELECT 1",
		"select * from users",
		"  SELECT 1  ",
		"SHOW TABLES",
		"show databases",
		"DESC users",
		"DESCRIBE users",
		"EXPLAIN SELECT 1",
		"/* 只是注释 */ SELECT 1",
		"-- 行注释\nSELECT 1",
		"# 另一种注释\nSELECT 1",
		"(SELECT 1) UNION (SELECT 2)",
	} {
		plan, err := analyzeSQL(sql)
		if err != nil {
			t.Fatalf("%q 解析失败: %v", sql, err)
		}
		if !plan.ReadOnly {
			t.Errorf("%q 应该判为只读（首关键字 %q）", sql, plan.Keyword)
		}
	}
}

// TestAnalyzeSQLNonReadOnly 写类语句不能被判成只读。
func TestAnalyzeSQLNonReadOnly(t *testing.T) {
	for _, sql := range []string{
		"INSERT INTO t VALUES (1)",
		"CREATE TABLE t (id int)",
		"REPLACE INTO t VALUES (1)",
		"DROP TABLE t",
		"CALL cleanup()",
	} {
		plan, err := analyzeSQL(sql)
		if err != nil {
			t.Fatalf("%q 解析失败: %v", sql, err)
		}
		if plan.ReadOnly {
			t.Errorf("%q 不能判为只读", sql)
		}
	}
}

// TestAnalyzeSQLDestructive 破坏性语句（DROP/TRUNCATE/DELETE/UPDATE/ALTER）必须被识别出来。
func TestAnalyzeSQLDestructive(t *testing.T) {
	for _, sql := range []string{
		"DROP TABLE users",
		"drop database app_db",
		"TRUNCATE TABLE users",
		"DELETE FROM users WHERE id = 1",
		"UPDATE users SET name = 'x'",
		"ALTER TABLE users ADD COLUMN c int",
	} {
		plan, err := analyzeSQL(sql)
		if err != nil {
			t.Fatalf("%q 解析失败: %v", sql, err)
		}
		if !plan.Destructive {
			t.Errorf("%q 应该判为破坏性语句（首关键字 %q）", sql, plan.Keyword)
		}
	}
}

// TestAnalyzeSQLOnlyFirstStatement 守设计稿 §3.4：只执行第一条语句，
// 分号后面的内容既不能被执行，也要让调用方知道「忽略过」。
func TestAnalyzeSQLOnlyFirstStatement(t *testing.T) {
	cases := []struct {
		in       string
		stmt     string
		more     bool
		readOnly bool
	}{
		{"SELECT 1; DROP TABLE x", "SELECT 1", true, true},
		{"SELECT 1;DROP TABLE x", "SELECT 1", true, true},
		{"SELECT 1;\nDROP TABLE x", "SELECT 1", true, true},
		{"SELECT ';' AS a; SELECT 2", "SELECT ';' AS a", true, true},
		{`SELECT "a;b" FROM t; DELETE FROM t`, `SELECT "a;b" FROM t`, true, true},
		{"SELECT 1; -- 只有注释", "SELECT 1", false, true},
		{"SELECT 1;", "SELECT 1", false, true},
		{"SELECT 1", "SELECT 1", false, true},
		{"SELECT * FROM `t;x`; DROP TABLE t", "SELECT * FROM `t;x`", true, true},
	}
	for _, c := range cases {
		plan, err := analyzeSQL(c.in)
		if err != nil {
			t.Fatalf("%q 解析失败: %v", c.in, err)
		}
		if plan.Statement != c.stmt {
			t.Errorf("%q 的第一条语句应为 %q，实际 %q", c.in, c.stmt, plan.Statement)
		}
		if plan.More != c.more {
			t.Errorf("%q 的 more 应为 %v，实际 %v", c.in, c.more, plan.More)
		}
		if plan.ReadOnly != c.readOnly {
			t.Errorf("%q 的 readonly 应为 %v", c.in, c.readOnly)
		}
	}
}

func TestAnalyzeSQLEmpty(t *testing.T) {
	for _, sql := range []string{"", "   ", ";", "-- 只有注释", "/* 只有注释 */"} {
		if _, err := analyzeSQL(sql); err == nil {
			t.Errorf("%q 应该报「空语句」，却通过了", sql)
		}
	}
}

// TestAnalyzeSQLReadModeBypass 守两个「首关键字合法但会写」的旁路：
// EXPLAIN ANALYZE 会真的执行语句，SELECT ... INTO OUTFILE 会往服务器写文件。
func TestAnalyzeSQLReadModeBypass(t *testing.T) {
	for _, sql := range []string{
		"EXPLAIN ANALYZE SELECT * FROM users",
		"explain analyze delete from users",
		"SELECT * FROM users INTO OUTFILE '/tmp/users.txt'",
		"SELECT id INTO DUMPFILE '/tmp/x' FROM users",
	} {
		plan, err := analyzeSQL(sql)
		if err != nil {
			t.Fatalf("%q 解析失败: %v", sql, err)
		}
		if plan.ReadOnly {
			t.Errorf("%q 不该判为只读（首关键字 %q）", sql, plan.Keyword)
		}
		if plan.Reason == "" {
			t.Errorf("%q 应给出「为什么不算只读」的原因", sql)
		}
		if _, err := authorizeQuery(plan, modeRead, "app_db", ""); err == nil {
			t.Errorf("%q 在只读模式下应被拒", sql)
		}
	}
	// 普通的 EXPLAIN / SELECT 不受影响
	for _, sql := range []string{"EXPLAIN SELECT 1", "SELECT 'anal yze' FROM t"} {
		plan, err := analyzeSQL(sql)
		if err != nil {
			t.Fatalf("%q 解析失败: %v", sql, err)
		}
		if !plan.ReadOnly {
			t.Errorf("%q 应仍是只读", sql)
		}
	}
}

// TestAuthorizeQuery 是「默认只读 + 写模式显式切换 + 破坏性语句输入库名」的核心断言。
func TestAuthorizeQuery(t *testing.T) {
	read, err := analyzeSQL("SELECT 1")
	if err != nil {
		t.Fatal(err)
	}
	drop, err := analyzeSQL("DROP TABLE users")
	if err != nil {
		t.Fatal(err)
	}
	insert, err := analyzeSQL("INSERT INTO t VALUES (1)")
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name    string
		plan    sqlPlan
		mode    string
		db      string
		confirm string
		want    string
		wantErr bool
	}{
		{"不传 mode 视为只读", read, "", "", "", levelRead, false},
		{"显式只读", read, "read", "app_db", "", levelRead, false},
		{"只读模式下写语句被拒", insert, "read", "app_db", "", "", true},
		{"只读模式下 DROP 被拒", drop, "read", "app_db", "app_db", "", true},
		{"写模式下普通写语句", insert, "write", "app_db", "", levelWrite, false},
		{"写模式下 DROP 缺库名确认", drop, "write", "app_db", "", "", true},
		{"写模式下 DROP 确认库名不对", drop, "write", "app_db", "other_db", "", true},
		{"写模式下 DROP 确认库名正确", drop, "write", "app_db", "app_db", levelDestructive, false},
		{"没选库时破坏性语句被拒", drop, "write", "", "app_db", "", true},
		{"mode 传了怪值", read, "rw", "app_db", "", "", true},
	}
	for _, c := range cases {
		got, err := authorizeQuery(c.plan, c.mode, c.db, c.confirm)
		if c.wantErr {
			if err == nil {
				t.Errorf("%s：应该被拒，却放行了（level=%s）", c.name, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s：不该被拒，却报了 %v", c.name, err)
			continue
		}
		if got != c.want {
			t.Errorf("%s：级别应为 %s，实际 %s", c.name, c.want, got)
		}
	}
}

// TestIsIdent 守标识符白名单：库名/表名会被拼进 SQL 文本，只能白名单字符集。
func TestIsIdent(t *testing.T) {
	valid := []string{"users", "app_db", "db1", "a$b", "_tmp", "TABLE_2026"}
	for _, s := range valid {
		if !isIdent(s) {
			t.Errorf("%q 应该通过标识符校验", s)
		}
	}
	invalid := []string{
		"", "users;drop table x", "`users`", "users--", "a b", "app-db",
		"../x", "users'", `users"`, "üser", "users\n", strings.Repeat("a", 65),
	}
	for _, s := range invalid {
		if isIdent(s) {
			t.Errorf("%q 不该通过标识符校验", s)
		}
	}
}

// TestMysqlArgs 守「参数化、不拼 shell、密码不进命令行」。
func TestMysqlArgs(t *testing.T) {
	c := Connection{Host: "127.0.0.1", Port: 3306, User: "root", Password: "s3cr3t-pw", Charset: "utf8mb4"}
	args := mysqlArgs(c, "/run/iota/cred-1.cnf", "app_db", false)
	got := strings.Join(args, " ")
	for _, want := range []string{
		"--defaults-extra-file=/run/iota/cred-1.cnf", "--batch", "--raw",
		"--default-character-set=utf8mb4", "-h 127.0.0.1", "-P 3306", "-u root", "-D app_db",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("参数里缺 %q，实际: %s", want, got)
		}
	}
	if strings.Contains(got, "s3cr3t-pw") {
		t.Errorf("密码不能出现在命令行参数里: %s", got)
	}
	// --defaults-extra-file 必须第一个：客户端只在这个位置读它
	if !strings.HasPrefix(args[0], "--defaults-extra-file=") {
		t.Errorf("--defaults-extra-file 必须是第一个参数: %v", args)
	}
	if strings.Contains(got, "--skip-column-names") {
		t.Errorf("用户查询需要表头，不该带 --skip-column-names: %s", got)
	}
	// 内部探测不要表头
	internal := strings.Join(mysqlArgs(c, "/x.cnf", "", true), " ")
	if !strings.Contains(internal, "--skip-column-names") {
		t.Errorf("内部探测应带 --skip-column-names: %s", internal)
	}
	if strings.Contains(internal, "-D ") {
		t.Errorf("没指定库时不该带 -D: %s", internal)
	}
	t.Logf("mysql %s  (stdin = 单条 SQL)", got)
}

// TestQuoteOptionValue 守临时凭据文件的转义：
// 密码里一个引号就能往 my.cnf 里塞新配置项。
func TestQuoteOptionValue(t *testing.T) {
	cases := map[string]string{
		`simple`:     `"simple"`,
		`p"w`:        `"p\"w"`,
		`back\slash`: `"back\\slash"`,
		`a"b\c`:      `"a\"b\\c"`,
	}
	for in, want := range cases {
		if got := quoteOptionValue(in); got != want {
			t.Errorf("quoteOptionValue(%q) = %s，期望 %s", in, got, want)
		}
	}
}

// TestParseBatch 守 TSV 解析（--batch 下 \t 分列、\n 分行）。
func TestParseBatch(t *testing.T) {
	out := "id\tname\temail\n1\talice\ta@example.com\n2\tbob\t\n"
	cols, rows, truncated, mismatch := parseBatch(out, true)
	if strings.Join(cols, ",") != "id,name,email" {
		t.Fatalf("列名解析错误: %v", cols)
	}
	if len(rows) != 2 {
		t.Fatalf("行数应为 2，实际 %d: %v", len(rows), rows)
	}
	if rows[0][1] != "alice" {
		t.Errorf("取值错误: %v", rows[0])
	}
	if rows[1][2] != "" {
		t.Errorf("空字段应保留为空串: %v", rows[1])
	}
	if truncated || mismatch {
		t.Errorf("正常结果不该标记 truncated/mismatch")
	}

	// 没有表头（--skip-column-names）
	_, rows2, _, _ := parseBatch("app_db\nmysql\n", false)
	if len(rows2) != 2 {
		t.Errorf("无表头时应有 2 行，实际 %d", len(rows2))
	}

	// 空输出（写语句没有任何结果）
	cols3, rows3, _, _ := parseBatch("", true)
	if len(cols3) != 0 || len(rows3) != 0 {
		t.Errorf("空输出应解析成空结果: %v %v", cols3, rows3)
	}

	// 超过 500 行要截断并标记
	var b strings.Builder
	b.WriteString("n\n")
	for i := 0; i < maxQueryRows+137; i++ {
		fmt.Fprintf(&b, "%d\n", i)
	}
	_, big, truncated2, _ := parseBatch(b.String(), true)
	if len(big) != maxQueryRows {
		t.Errorf("应只保留 %d 行，实际 %d", maxQueryRows, len(big))
	}
	if !truncated2 {
		t.Errorf("超过上限必须标记 truncated")
	}

	// 字段数不一致（--raw 下值里带制表符）要给出告警
	_, _, _, mismatch2 := parseBatch("a\tb\n1\t2\t3\n", true)
	if !mismatch2 {
		t.Errorf("列数不匹配时应标记 mismatch")
	}
}

// TestMysqlVersionParsing 守版本号解析（环境条要显示人看得懂的版本）。
func TestMysqlVersionParsing(t *testing.T) {
	mariadb := "mysql  Ver 15.1 Distrib 10.11.6-MariaDB, for debian-linux-gnu (x86_64) using  EditLine wrapper"
	if got := parseClientVersion(mariadb); got != "10.11.6-MariaDB" {
		t.Errorf("MariaDB 版本解析错误: %q", got)
	}
	oracle := "mysql  Ver 8.0.36 for Linux on x86_64 (MySQL Community Server - GPL)"
	if got := parseClientVersion(oracle); got != "8.0.36" {
		t.Errorf("MySQL 版本解析错误: %q", got)
	}
	if got := parseClientVersion("garbage"); got != "" {
		t.Errorf("认不出来时应返回空串，实际 %q", got)
	}
}

func TestParseUnitFiles(t *testing.T) {
	text := `mariadb.service                         enabled         enabled
mysql.service                           alias           -
mysql@.service                          disabled        enabled
nginx.service                           enabled         enabled
mysqld.service                          disabled        disabled
`
	got := parseUnitFiles(text)
	want := []string{"mariadb.service", "mysql.service", "mysqld.service"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("服务名解析错误: %v，期望 %v", got, want)
	}
}

func TestParseListenPort(t *testing.T) {
	withProcess := `State  Recv-Q Send-Q Local Address:Port Peer Address:Port Process
LISTEN 0      151          127.0.0.1:3306      0.0.0.0:*    users:(("mariadbd",pid=911,fd=21))
LISTEN 0      128            0.0.0.0:22        0.0.0.0:*
`
	if got := parseListenPort(withProcess); got != 3306 {
		t.Errorf("ss -ltnp 端口解析错误: %d", got)
	}
	if got := parseListenPort("LISTEN 0 128 0.0.0.0:22 0.0.0.0:*\nLISTEN 0 151 :::3306 :::*\n"); got != 3306 {
		t.Errorf("退回 3306 的判断失败: %d", got)
	}
	if got := parseListenPort("LISTEN 0 128 0.0.0.0:22 0.0.0.0:*\n"); got != 0 {
		t.Errorf("没有数据库端口时应返回 0，实际 %d", got)
	}
}

func TestParseDatadirConf(t *testing.T) {
	conf := "# 注释里的 datadir = /nonexistent\ndatadir = /data/mysql\n"
	if got := parseDatadirConf(conf); got != "/data/mysql" {
		t.Errorf("datadir 解析错误: %q", got)
	}
	if got := parseDatadirConf("port = 3306\n"); got != "" {
		t.Errorf("没有 datadir 时应返回空串，实际 %q", got)
	}
}
