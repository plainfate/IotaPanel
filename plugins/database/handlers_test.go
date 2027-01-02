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
	"bytes"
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

// ---------- 库表浏览 ----------

// ---------- 备份 / 恢复 ----------

// ---------- 环境（安装 / 启停 / 降级） ----------

// ---------- 审计 ----------
