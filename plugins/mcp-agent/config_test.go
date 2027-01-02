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
	"encoding/base64"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// TestAdminPasswordEncryptRoundTrip 加密→解密往返，并验证密文形态与失败路径。
func TestAdminPasswordEncryptRoundTrip(t *testing.T) {
	const plain = "p@ss w0rd-中文-!@#$%^&*"
	enc, err := encryptAdminPassword(testJWTSecret, plain)
	if err != nil {
		t.Fatalf("加密失败: %v", err)
	}
	if strings.Contains(enc, "p@ss") || strings.Contains(enc, "中文") {
		t.Fatalf("密文里出现了明文片段: %s", enc)
	}
	raw, err := base64.StdEncoding.DecodeString(enc)
	if err != nil {
		t.Fatalf("密文必须是 base64: %v", err)
	}
	// nonce(12) + 密文 + tag(16)，空密码也至少 28 字节
	if len(raw) < 12+16 {
		t.Fatalf("密文长度不足（应含 nonce 与 tag），got %d", len(raw))
	}
	got, err := decryptAdminPassword(testJWTSecret, enc)
	if err != nil || got != plain {
		t.Fatalf("往返失败: got %q err=%v", got, err)
	}

	// nonce 随机：同一密码两次加密必须不同（否则密文相等就等价于「密码没变」这一信息）
	if enc2, err := encryptAdminPassword(testJWTSecret, plain); err != nil || enc2 == enc {
		t.Fatalf("nonce 必须随机，两次密文不能相同（err=%v）", err)
	}
	// 换密钥必须解不开，否则密文就等同明文
	if _, err := decryptAdminPassword("another-secret", enc); err == nil {
		t.Fatalf("换 JWT_SECRET 不应能解开旧密文")
	}
	// 篡改任何一个字符都必须被 GCM 拒绝
	tampered := []byte(enc)
	if tampered[0] == 'A' {
		tampered[0] = 'B'
	} else {
		tampered[0] = 'A'
	}
	if _, err := decryptAdminPassword(testJWTSecret, string(tampered)); err == nil {
		t.Fatalf("被篡改的密文不应解得开")
	}
	// 没有 JWT_SECRET：拒绝加密（绝不降级成明文）
	if _, err := encryptAdminPassword("", plain); !errors.Is(err, errNoJWTSecret) {
		t.Fatalf("缺 JWT_SECRET 应返回 errNoJWTSecret，got %v", err)
	}
	if _, err := decryptAdminPassword("", enc); !errors.Is(err, errNoJWTSecret) {
		t.Fatalf("缺 JWT_SECRET 应返回 errNoJWTSecret，got %v", err)
	}
}

// TestLegacyPlaintextPasswordMigratesOnSave 旧格式明文配置：仍能读取并正常工作，
// 保存一次后变成 admin_password_enc，明文字段与明文都从磁盘上消失。
func TestLegacyPlaintextPasswordMigratesOnSave(t *testing.T) {
	home, dir := t.TempDir(), t.TempDir()
	writeTestEnv(t, home, testJWTSecret)
	const plain = "OldPlain-Pa55!"
	cfgYAML := "panel_addr: 127.0.0.1:8787\nadmin_user: admin\nadmin_password: \"" + plain + "\"\nenable_read: true\nenable_write: true\n"
	if err := os.WriteFile(filepath.Join(dir, configFileName), []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := loadConfig(home, dir)
	if cfg.AdminPassword != plain {
		t.Fatalf("旧明文配置必须能正常读取，got %q", cfg.AdminPassword)
	}

	// 页面保存时 admin_password 回传空串 = 保持原密码
	if err := saveConfig(home, dir, Config{PanelAddr: cfg.PanelAddr, AdminUser: cfg.AdminUser, EnableRead: true, EnableWrite: true}); err != nil {
		t.Fatalf("保存失败: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, configFileName))
	if err != nil {
		t.Fatal(err)
	}
	saved := string(raw)
	if strings.Contains(saved, plain) {
		t.Fatalf("明文密码仍留在磁盘上:\n%s", saved)
	}
	if regexp.MustCompile(`(?m)^admin_password:`).MatchString(saved) {
		t.Fatalf("明文字段 admin_password 应被删除:\n%s", saved)
	}
	if !strings.Contains(saved, "admin_password_enc:") {
		t.Fatalf("应写入加密字段 admin_password_enc:\n%s", saved)
	}
	if cfg2 := loadConfig(home, dir); cfg2.AdminPassword != plain {
		t.Fatalf("迁移后密码必须仍可用，got %q", cfg2.AdminPassword)
	}

	// 再次空密码保存：密文应原样继承（nonce 随机，重加密只会让文件无谓变化）
	before := saved
	if err := saveConfig(home, dir, Config{PanelAddr: cfg.PanelAddr, AdminUser: cfg.AdminUser, EnableRead: true, EnableWrite: true}); err != nil {
		t.Fatalf("二次保存失败: %v", err)
	}
	raw2, _ := os.ReadFile(filepath.Join(dir, configFileName))
	encOf := func(s string) string {
		m := regexp.MustCompile(`(?m)^admin_password_enc: (.+)$`).FindStringSubmatch(s)
		if m == nil {
			t.Fatalf("没找到 admin_password_enc: %s", s)
		}
		return strings.TrimSpace(m[1])
	}
	if encOf(before) != encOf(string(raw2)) {
		t.Fatalf("空密码保存不应重新加密（密文应保持不变）")
	}
}

// TestMigratePlaintextAtStartup 手工改过 config.yaml 的机器不该一直留着明文：启动即迁移。
func TestMigratePlaintextAtStartup(t *testing.T) {
	home, dir := t.TempDir(), t.TempDir()
	writeTestEnv(t, home, testJWTSecret)
	const plain = "StartupPlain-Pa55!"
	cfgYAML := "panel_addr: 127.0.0.1:8787\nadmin_user: admin\nadmin_password: \"" + plain + "\"\n"
	if err := os.WriteFile(filepath.Join(dir, configFileName), []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	migratePlaintextPassword(home, dir)

	raw, err := os.ReadFile(filepath.Join(dir, configFileName))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), plain) || regexp.MustCompile(`(?m)^admin_password:`).MatchString(string(raw)) {
		t.Fatalf("启动迁移后磁盘上仍有明文密码:\n%s", raw)
	}
	if !strings.Contains(string(raw), "admin_password_enc:") {
		t.Fatalf("启动迁移后应有 admin_password_enc:\n%s", raw)
	}
	if cfg := loadConfig(home, dir); cfg.AdminPassword != plain {
		t.Fatalf("迁移后密码必须仍可用，got %q", cfg.AdminPassword)
	}
	// 迁移后再次启动不应改动文件（幂等）
	again, _ := os.ReadFile(filepath.Join(dir, configFileName))
	migratePlaintextPassword(home, dir)
	third, _ := os.ReadFile(filepath.Join(dir, configFileName))
	if string(again) != string(third) {
		t.Fatalf("第二次启动不应再次改动配置")
	}
}

// TestSavePasswordRefusedWithoutJWTSecret 读不到 JWT_SECRET 时必须明确拒绝保存密码：
// 既不静默写明文，也不让密码出现在错误串或日志里。
func TestSavePasswordRefusedWithoutJWTSecret(t *testing.T) {
	home, dir := t.TempDir(), t.TempDir() // 故意没有 etc/.env
	const plain = "NoSecretPa55!"

	var logBuf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&logBuf)
	defer log.SetOutput(old)

	err := saveConfig(home, dir, Config{PanelAddr: "127.0.0.1:8787", AdminUser: "admin", AdminPassword: plain})
	if err == nil {
		t.Fatalf("没有 JWT_SECRET 时必须拒绝保存管理员密码")
	}
	if !strings.Contains(err.Error(), "JWT_SECRET") {
		t.Fatalf("错误应点明缺少 JWT_SECRET: %v", err)
	}
	if strings.Contains(err.Error(), plain) {
		t.Fatalf("错误串泄漏了明文密码: %v", err)
	}
	if strings.Contains(logBuf.String(), plain) {
		t.Fatalf("日志泄漏了明文密码: %s", logBuf.String())
	}
	if b, rerr := os.ReadFile(filepath.Join(dir, configFileName)); rerr == nil && strings.Contains(string(b), plain) {
		t.Fatalf("拒绝保存后磁盘上不应出现明文密码:\n%s", b)
	}
}

// TestEncryptedConfigWithoutSecretDegrades 加密配置 + 缺 JWT_SECRET：解不出密码可以接受，
// 但必须留下可诊断的日志（不能静默变成「没配密码」）。
func TestEncryptedConfigWithoutSecretDegrades(t *testing.T) {
	home, dir := t.TempDir(), t.TempDir() // 没有 etc/.env
	enc, err := encryptAdminPassword(testJWTSecret, "some-password")
	if err != nil {
		t.Fatal(err)
	}
	cfgYAML := "panel_addr: 127.0.0.1:8787\nadmin_user: admin\nadmin_password_enc: \"" + enc + "\"\n"
	if err := os.WriteFile(filepath.Join(dir, configFileName), []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	var logBuf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&logBuf)
	defer log.SetOutput(old)

	cfg := loadConfig(home, dir)
	if cfg.AdminPassword != "" {
		t.Fatalf("缺 JWT_SECRET 时不应解出密码")
	}
	if !strings.Contains(logBuf.String(), "JWT_SECRET") {
		t.Fatalf("降级必须写日志说明原因: %s", logBuf.String())
	}
	if strings.Contains(logBuf.String(), "some-password") {
		t.Fatalf("日志泄漏了密码: %s", logBuf.String())
	}
}

// TestConfigAPIMasksPasswordAndWritesCiphertext 配置 API 契约：读是掩码，写盘是密文，
// 响应体与磁盘都不出现明文密码。
func TestConfigAPIMasksPasswordAndWritesCiphertext(t *testing.T) {
	token := "testtoken1234567890"
	home, dir := t.TempDir(), t.TempDir()
	writeTestEnv(t, home, testJWTSecret)
	const plain = "ApiPa55-中文!"
	// 先摆一份旧格式明文配置，模拟线上老机器
	cfgYAML := "panel_addr: 127.0.0.1:8787\nadmin_user: admin\nadmin_password: \"oldplain\"\n"
	if err := os.WriteFile(filepath.Join(dir, configFileName), []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	mux := newMux(token, home, dir, Config{EnableRead: true, EnableWrite: true}, nil)

	call := func(method, body string) *httptest.ResponseRecorder {
		var rd io.Reader
		if body != "" {
			rd = strings.NewReader(body)
		}
		req := httptest.NewRequest(method, "/api/config", rd)
		req.RemoteAddr = "127.0.0.1:40000"
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	rec := call("GET", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/config 应 200，got %d", rec.Code)
	}
	if body := rec.Body.String(); strings.Contains(body, "oldplain") || !strings.Contains(body, `"password_set":true`) {
		t.Fatalf("读配置只能掩码回显，got %s", body)
	}

	rec = call("POST", `{"panel_addr":"127.0.0.1:8787","admin_user":"admin","admin_password":"`+plain+`","enable_read":true,"enable_write":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/config 应 200，got %d (%s)", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), plain) {
		t.Fatalf("保存响应泄漏了明文密码: %s", rec.Body.String())
	}
	raw, err := os.ReadFile(filepath.Join(dir, configFileName))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), plain) || strings.Contains(string(raw), "oldplain") {
		t.Fatalf("磁盘上仍有明文密码:\n%s", raw)
	}
	if !strings.Contains(string(raw), "admin_password_enc:") {
		t.Fatalf("磁盘上应有加密字段:\n%s", raw)
	}
	if rec := call("GET", ""); strings.Contains(rec.Body.String(), plain) {
		t.Fatalf("回读仍泄漏明文: %s", rec.Body.String())
	}
}

// TestSaveConfigRefusesToClobberBrokenFile 现有配置解析不了时不能整份重写：
// 那会把用户手写的字段（很可能就是密码）一起抹掉，比报错更糟。
func TestSaveConfigRefusesToClobberBrokenFile(t *testing.T) {
	home, dir := t.TempDir(), t.TempDir()
	writeTestEnv(t, home, testJWTSecret)
	p := filepath.Join(dir, configFileName)
	const broken = "panel_addr: [这行不是合法 yaml\nadmin_password: \"keep-me\"\n"
	if err := os.WriteFile(p, []byte(broken), 0o600); err != nil {
		t.Fatal(err)
	}
	err := saveConfig(home, dir, Config{PanelAddr: "127.0.0.1:8787", AdminPassword: "new-pw"})
	if err == nil || !strings.Contains(err.Error(), "无法解析") {
		t.Fatalf("解析不了的旧配置应拒绝覆盖，got %v", err)
	}
	b, rerr := os.ReadFile(p)
	if rerr != nil {
		t.Fatal(rerr)
	}
	if string(b) != broken {
		t.Fatalf("拒绝保存时不应改动原文件:\n%s", b)
	}
}

// TestConfigStructNeverMarshalsPlaintextPassword 兜底：运行期结构体被拿去 yaml.Marshal 时
// 也不能写出明文密码（yaml 标签是 "-"），防止将来有人加了别的落盘路径又把它漏出去。
func TestConfigStructNeverMarshalsPlaintextPassword(t *testing.T) {
	const plain = "MustNeverAppear-Pa55!"
	b, err := yaml.Marshal(Config{PanelAddr: "127.0.0.1:8787", AdminUser: "admin", AdminPassword: plain})
	if err != nil {
		t.Fatalf("序列化失败: %v", err)
	}
	if strings.Contains(string(b), plain) || strings.Contains(string(b), "password") {
		t.Fatalf("运行期配置不应把密码写进 yaml:\n%s", b)
	}
}
