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
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// ---------- 假执行层 ----------
//
// 本机是 Windows，没有 mysql/mysqldump/systemctl/apt-get。
// 测试里所有系统命令都走这个假实现：既验证「生成了什么命令」，
// 又保证跑测试永远不会真的安装/启停/备份一个真数据库。

const fakeMySQLVersion = "mysql  Ver 15.1 Distrib 10.11.6-MariaDB, for debian-linux-gnu (x86_64)"

type fakeCall struct {
	Name  string
	Args  []string
	Stdin string
}

type fakeRunner struct {
	mu    sync.Mutex
	bin   map[string]bool
	calls []fakeCall

	runFn    map[string]func(execRequest) (execResult, error)
	streamFn map[string]func(execRequest, io.Writer) (execResult, error)

	mysqlOut  string
	mysqlCode int
	mysqlErr  string

	units  []string
	active bool

	// clock 让备份文件名可控（同一个时间戳会互相覆盖）
	clock *fakeClock
}

type fakeClock struct {
	t time.Time
}

func (c *fakeClock) now() time.Time { return c.t }

func (c *fakeClock) advance(d time.Duration) { c.t = c.t.Add(d) }

func newFakeRunner() *fakeRunner {
	return &fakeRunner{
		bin: map[string]bool{
			"mysql": true, "mariadb": true, "mysqldump": true,
			"systemctl": true, "apt-get": true, "ss": true,
		},
		runFn:    map[string]func(execRequest) (execResult, error){},
		streamFn: map[string]func(execRequest, io.Writer) (execResult, error){},
		mysqlOut: "1\n",
	}
}

func (f *fakeRunner) LookPath(name string) (string, bool) {
	if f.bin[name] {
		return "/usr/bin/" + name, true
	}
	return "", false
}

func (f *fakeRunner) record(c fakeCall) {
	f.mu.Lock()
	f.calls = append(f.calls, c)
	f.mu.Unlock()
}

func (f *fakeRunner) Run(ctx context.Context, req execRequest) (execResult, error) {
	var stdinBytes []byte
	if req.Stdin != nil {
		stdinBytes, _ = io.ReadAll(req.Stdin)
	}
	stdin := string(stdinBytes)
	req.Stdin = bytes.NewReader(stdinBytes) // 让分派函数也能读一遍
	f.record(fakeCall{Name: req.Name, Args: append([]string(nil), req.Args...), Stdin: stdin})

	base := filepath.Base(req.Name)
	// 探测版本是每个环境查询都会做的事，先统一处理掉，别让用例里的分派函数再操心
	for _, a := range req.Args {
		if a == "--version" {
			return execResult{Stdout: []byte(fakeMySQLVersion)}, nil
		}
	}
	if fn := f.runFn[base]; fn != nil {
		return fn(req)
	}
	switch base {
	case "mysql", "mariadb":
		f.mu.Lock()
		out, code, errText := f.mysqlOut, f.mysqlCode, f.mysqlErr
		f.mu.Unlock()
		return execResult{Stdout: []byte(out), Stderr: []byte(errText), ExitCode: code}, nil
	case "systemctl":
		return f.systemctl(req), nil
	}
	return execResult{}, nil
}

func (f *fakeRunner) Stream(ctx context.Context, req execRequest, out io.Writer) (execResult, error) {
	f.record(fakeCall{Name: req.Name, Args: append([]string(nil), req.Args...)})
	if fn := f.streamFn[filepath.Base(req.Name)]; fn != nil {
		return fn(req, out)
	}
	return execResult{}, nil
}

func (f *fakeRunner) systemctl(req execRequest) execResult {
	if len(req.Args) == 0 {
		return execResult{}
	}
	switch req.Args[0] {
	case "list-unit-files":
		var b strings.Builder
		for _, u := range f.units {
			b.WriteString(u + " enabled enabled\n")
		}
		return execResult{Stdout: []byte(b.String())}
	case "is-active":
		if f.active {
			return execResult{Stdout: []byte("active\n")}
		}
		return execResult{Stdout: []byte("inactive\n"), ExitCode: 3}
	}
	return execResult{}
}

func (f *fakeRunner) setMySQLOut(out string) {
	f.mu.Lock()
	f.mysqlOut, f.mysqlCode, f.mysqlErr = out, 0, ""
	f.mu.Unlock()
}

func (f *fakeRunner) setMySQLFailure(code int, stderr string) {
	f.mu.Lock()
	f.mysqlOut, f.mysqlCode, f.mysqlErr = "", code, stderr
	f.mu.Unlock()
}

func (f *fakeRunner) callsFor(name string) []fakeCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []fakeCall
	for _, c := range f.calls {
		if filepath.Base(c.Name) == name {
			out = append(out, c)
		}
	}
	return out
}

// ---------- 测试环境 ----------

func newTestEnv(t *testing.T) (*server, *fakeRunner) {
	t.Helper()
	home := t.TempDir()
	mustWriteFile(t, filepath.Join(home, "etc", ".env"), "JWT_SECRET="+testSecret+"\n")
	fr := newFakeRunner()
	clock := &fakeClock{t: time.Date(2026, 11, 30, 22, 15, 0, 0, time.Local)}
	fr.clock = clock
	s := newServer(fr, home)
	s.now = clock.now
	return s, fr
}

func mustWriteFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// do 打一次 HTTP 请求，返回状态码与解析后的 JSON。
func (s *server) do(t *testing.T, method, path string, body any) (int, map[string]any) {
	t.Helper()
	code, raw := s.doRaw(t, method, path, body)
	out := map[string]any{}
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &out)
	}
	return code, out
}

func (s *server) doRaw(t *testing.T, method, path string, body any) (int, []byte) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rdr = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, rdr)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	s.routes().ServeHTTP(rec, req)
	return rec.Code, rec.Body.Bytes()
}

// createTestConn 建一条连接并返回它的 id（默认库 app_db）。
func createTestConn(t *testing.T, s *server) string {
	t.Helper()
	code, out := s.do(t, http.MethodPost, "/api/connections", map[string]any{
		"name": "本地 root", "host": "127.0.0.1", "port": 3306,
		"user": "root", "password": "s3cr3t-pw", "database": "app_db", "charset": "utf8mb4",
	})
	if code != http.StatusOK {
		t.Fatalf("建连接失败: %d %v", code, out)
	}
	id, _ := out["id"].(string)
	if id == "" {
		conn, _ := out["connection"].(map[string]any)
		id, _ = conn["id"].(string)
	}
	if id == "" {
		t.Fatalf("响应里没有连接 id: %v", out)
	}
	return id
}

// ---------- 连接管理 ----------

func TestConnectionCRUDViaHTTP(t *testing.T) {
	s, fr := newTestEnv(t)
	id := createTestConn(t, s)

	code, out := s.do(t, http.MethodGet, "/api/connections", nil)
	if code != http.StatusOK {
		t.Fatalf("列连接失败: %d", code)
	}
	conns, _ := out["connections"].([]any)
	if len(conns) != 1 {
		t.Fatalf("应有 1 条连接，实际 %d", len(conns))
	}
	first, _ := conns[0].(map[string]any)
	if first["password_set"] != true {
		t.Errorf("应回显 password_set=true: %v", first)
	}
	raw := mustReadFile(t, s.configPath())
	if strings.Contains(raw, "s3cr3t-pw") {
		t.Fatalf("config.yaml 里出现了明文密码:\n%s", raw)
	}

	// 测试连接：假 runner 返回 "1\n"
	code, out = s.do(t, http.MethodPost, "/api/connections/"+id+"/test", nil)
	if code != http.StatusOK || out["ok"] != true {
		t.Fatalf("连接测试应成功: %d %v", code, out)
	}
	calls := fr.callsFor("mysql")
	last := calls[len(calls)-1]
	if last.Stdin != "SELECT 1;\n" {
		t.Errorf("连接测试应执行 SELECT 1，实际 stdin=%q", last.Stdin)
	}
	if strings.Contains(strings.Join(last.Args, " "), "s3cr3t-pw") {
		t.Errorf("密码不能出现在命令行: %v", last.Args)
	}

	// 改连接但不动密码：密文应原样保留
	before := encOf(t, s, id)
	code, out = s.do(t, http.MethodPut, "/api/connections/"+id, map[string]any{
		"name": "本地 root（改名）", "host": "127.0.0.1", "port": 3306,
		"user": "root", "password": "", "database": "app_db", "charset": "utf8mb4",
	})
	if code != http.StatusOK {
		t.Fatalf("改连接失败: %d %v", code, out)
	}
	if after := encOf(t, s, id); after != before {
		t.Errorf("没改密码时不该重新加密（否则处处 diff 噪音）: %q -> %q", before, after)
	}

	code, _ = s.do(t, http.MethodDelete, "/api/connections/"+id, nil)
	if code != http.StatusOK {
		t.Fatalf("删连接失败: %d", code)
	}
	_, out = s.do(t, http.MethodGet, "/api/connections", nil)
	conns, _ = out["connections"].([]any)
	if len(conns) != 0 {
		t.Fatalf("删完应为空，实际 %d", len(conns))
	}
}

// TestCreateConnectionRejectedWithoutJWTSecret 守「读不到 JWT_SECRET 就拒绝保存」。
func TestCreateConnectionRejectedWithoutJWTSecret(t *testing.T) {
	home := t.TempDir() // 故意没有 etc/.env
	s := newServer(newFakeRunner(), home)

	code, out := s.do(t, http.MethodPost, "/api/connections", map[string]any{
		"name": "本地 root", "user": "root", "password": "must-not-land",
	})
	if code != http.StatusBadRequest {
		t.Fatalf("缺 JWT_SECRET 应 400，实际 %d %v", code, out)
	}
	msg, _ := out["error"].(string)
	if !strings.Contains(msg, "JWT_SECRET") {
		t.Errorf("错误文案要指明是 JWT_SECRET 的问题: %q", msg)
	}
	// 拒绝保存 = 连文件都不该被创建/写入密码
	if _, err := os.Stat(s.configPath()); err == nil {
		raw := mustReadFile(t, s.configPath())
		if strings.Contains(raw, "must-not-land") {
			t.Fatalf("拒绝保存却把明文写盘了:\n%s", raw)
		}
	}
}

func encOf(t *testing.T, s *server, id string) string {
	t.Helper()
	_, fc, err := readFileConfig(s.configPath())
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range fc.Connections {
		if c.ID == id {
			return c.PasswordEnc
		}
	}
	t.Fatalf("配置里找不到连接 %s", id)
	return ""
}

func mustReadFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// ---------- 查询 ----------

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

// ---------- 库表浏览 ----------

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

// ---------- 备份 / 恢复 ----------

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

// ---------- 环境（安装 / 启停 / 降级） ----------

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

// ---------- 审计 ----------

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
