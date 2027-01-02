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
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

const testSecret = "test-jwt-secret-0123456789"

// TestEncryptDecryptRoundTrip 守密码加解密：密文与明文必须能互相还原。
func TestEncryptDecryptRoundTrip(t *testing.T) {
	enc, err := encryptPassword(testSecret, "p@ss w0rd\"'\\")
	if err != nil {
		t.Fatalf("加密失败: %v", err)
	}
	if strings.Contains(enc, "p@ss") {
		t.Fatalf("密文里不能出现明文: %s", enc)
	}
	got, err := decryptPassword(testSecret, enc)
	if err != nil {
		t.Fatalf("解密失败: %v", err)
	}
	if got != "p@ss w0rd\"'\\" {
		t.Fatalf("解密结果不对: %q", got)
	}
	// nonce 每次随机：同一密码两次保存的密文必须不同，
	// 否则「密文相同 = 密码没变」就成了可观察信息
	enc2, err := encryptPassword(testSecret, "p@ss w0rd\"'\\")
	if err != nil {
		t.Fatal(err)
	}
	if enc == enc2 {
		t.Fatalf("两次加密结果相同，nonce 没有随机化")
	}
	// 换密钥解不开
	if _, err := decryptPassword("other-secret", enc); err == nil {
		t.Fatalf("换了 JWT_SECRET 本应解不开")
	}
	// 密文被截断也不能 panic
	if _, err := decryptPassword(testSecret, "YWJj"); err == nil {
		t.Fatalf("被截断的密文应报错")
	}
}

// TestEncryptWithoutJWTSecret 守「读不到 JWT_SECRET 就拒绝」，绝不能退回明文。
func TestEncryptWithoutJWTSecret(t *testing.T) {
	if _, err := encryptPassword("", "x"); !errors.Is(err, errNoJWTSecret) {
		t.Fatalf("缺 JWT_SECRET 时应返回 errNoJWTSecret，实际 %v", err)
	}
	if _, err := decryptPassword("", "whatever"); !errors.Is(err, errNoJWTSecret) {
		t.Fatalf("缺 JWT_SECRET 时解密也应返回 errNoJWTSecret，实际 %v", err)
	}
}

// TestSaveConfigNeverWritesPlaintext 守落盘形态：文件里只有 password_enc。
func TestSaveConfigNeverWritesPlaintext(t *testing.T) {
	s, _ := newTestEnv(t)
	enc, err := encryptPassword(testSecret, "sup3r-secret")
	if err != nil {
		t.Fatal(err)
	}
	conns := []Connection{{
		ID: "c1", Name: "本地 root", Engine: engineMySQL, Host: "127.0.0.1", Port: 3306,
		User: "root", Database: "app_db", Charset: "utf8mb4",
		Password: "sup3r-secret", PasswordSet: true, enc: enc,
	}}
	if err := s.saveConfig(Config{SystemEnabled: true, Connections: conns}); err != nil {
		t.Fatalf("保存配置失败: %v", err)
	}
	raw, err := os.ReadFile(s.configPath())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "sup3r-secret") {
		t.Fatalf("config.yaml 里出现了明文密码:\n%s", raw)
	}
	if !strings.Contains(string(raw), "password_enc:") {
		t.Fatalf("config.yaml 里缺 password_enc 字段:\n%s", raw)
	}
	if !strings.Contains(string(raw), "engine: mysql") {
		t.Fatalf("engine 字段应该固定写入 mysql（PostgreSQL 预留位）:\n%s", raw)
	}
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(s.configPath())
		if err != nil {
			t.Fatal(err)
		}
		if perm := fi.Mode().Perm(); perm != 0o600 {
			t.Fatalf("配置文件权限应为 0600，实际 %o", perm)
		}
	}

	cfg, err := s.loadConfig()
	if err != nil {
		t.Fatalf("回读配置失败: %v", err)
	}
	if len(cfg.Connections) != 1 {
		t.Fatalf("回读连接数不对: %d", len(cfg.Connections))
	}
	if got := cfg.Connections[0].Password; got != "sup3r-secret" {
		t.Fatalf("回读的密码解密不对: %q", got)
	}
}

// TestLegacyPlaintextPasswordMigrated 守旧格式兼容：
// 手写/历史配置里的明文 password 读得进来，并在启动时被就地加密。
func TestLegacyPlaintextPasswordMigrated(t *testing.T) {
	s, _ := newTestEnv(t)
	if err := os.MkdirAll(filepath.Dir(s.configPath()), 0o755); err != nil {
		t.Fatal(err)
	}
	legacy := `system_enabled: true
connections:
  - id: old1
    name: 老配置
    host: 127.0.0.1
    port: 3306
    user: root
    password: legacy-plain-pass
`
	if err := os.WriteFile(s.configPath(), []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	// 迁移前：明文能读出来（不然升级的一瞬间连接就废了）
	cfg, err := s.loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Connections[0].Password != "legacy-plain-pass" {
		t.Fatalf("旧格式明文应可读，实际 %q", cfg.Connections[0].Password)
	}

	s.migratePlaintextPasswords()

	raw, err := os.ReadFile(s.configPath())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "legacy-plain-pass") {
		t.Fatalf("迁移后明文应已消失:\n%s", raw)
	}
	if !strings.Contains(string(raw), "password_enc:") {
		t.Fatalf("迁移后应写入 password_enc:\n%s", raw)
	}
	cfg, err = s.loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Connections[0].Password != "legacy-plain-pass" {
		t.Fatalf("迁移后仍应能解出原密码，实际 %q", cfg.Connections[0].Password)
	}
}

// TestMigrationKeepsPlaintextWithoutSecret 守「缺 JWT_SECRET 时不删明文」：
// 删掉等于把凭据弄丢，而留着的风险小于「用户以为配好了其实全废」。
func TestMigrationKeepsPlaintextWithoutSecret(t *testing.T) {
	home := t.TempDir()
	s := newServer(newFakeRunner(), home) // 故意不写 etc/.env
	if err := os.MkdirAll(filepath.Dir(s.configPath()), 0o755); err != nil {
		t.Fatal(err)
	}
	legacy := "connections:\n  - id: old1\n    name: 老配置\n    host: 127.0.0.1\n    port: 3306\n    user: root\n    password: keep-me\n"
	if err := os.WriteFile(s.configPath(), []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	s.migratePlaintextPasswords()
	raw, err := os.ReadFile(s.configPath())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "keep-me") {
		t.Fatalf("没有 JWT_SECRET 时不该动明文（否则凭据就丢了）:\n%s", raw)
	}
}

// TestSystemEnabledDefaultsOnWhenKeyMissing 守默认值：
// 老配置里没有 system_enabled 这个键时按「开启」处理，别让升级悄悄关掉能力。
func TestSystemEnabledDefaultsOnWhenKeyMissing(t *testing.T) {
	s, _ := newTestEnv(t)
	if err := os.MkdirAll(filepath.Dir(s.configPath()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.configPath(), []byte("connections: []\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := s.loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.SystemEnabled {
		t.Fatalf("缺 system_enabled 键时应默认开启")
	}
	if err := s.mutateConfig(func(c *Config) error { c.SystemEnabled = false; return nil }); err != nil {
		t.Fatal(err)
	}
	cfg, err = s.loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.SystemEnabled {
		t.Fatalf("显式写 false 后应读回 false")
	}
}

// TestConnectionViewOmitsPassword 守「接口永不回显明文」：连字段都不该存在。
func TestConnectionViewOmitsPassword(t *testing.T) {
	c := Connection{
		ID: "c1", Name: "本地", Engine: engineMySQL, Host: "127.0.0.1", Port: 3306,
		User: "root", Charset: "utf8mb4", Password: "hidden-pw", PasswordSet: true,
	}
	b, err := json.Marshal(c.view())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "hidden-pw") {
		t.Fatalf("视图里出现了明文密码: %s", b)
	}
	if !strings.Contains(string(b), `"password_set":true`) {
		t.Fatalf("视图应只给出 password_set: %s", b)
	}
	// 直接编码 Connection 也不该带出明文（没有 json tag 就没有字段）
	b2, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b2), "hidden-pw") {
		t.Fatalf("Connection 编码泄露了明文密码: %s", b2)
	}
}

// TestValidateConnection 守输入校验：把明显写错的字段当场拦住。
func TestValidateConnection(t *testing.T) {
	base := connectionInput{Name: "本地", Host: "127.0.0.1", Port: 3306, User: "root", Database: "app_db", Charset: "utf8mb4"}

	c := base
	c.Name = ""
	if _, err := validateConnection(c); err == nil {
		t.Errorf("空名字应被拒")
	}

	c = base
	c.Port = 70000
	if _, err := validateConnection(c); err == nil {
		t.Errorf("端口越界应被拒")
	}

	c = base
	c.Engine = "postgres"
	if _, err := validateConnection(c); err == nil {
		t.Errorf("非 mysql 引擎应被拒（PostgreSQL 只在接口层预留）")
	}

	c = base
	c.Password = "line1\nline2"
	if _, err := validateConnection(c); err == nil {
		t.Errorf("密码含换行应被拒（会破坏临时凭据文件格式）")
	}

	c = base
	c.Database = "app-db"
	if _, err := validateConnection(c); err == nil {
		t.Errorf("库名含连字符应被拒（标识符白名单 ^[A-Za-z0-9_$]+$）")
	}

	c = base
	c.Host = "--socket=/tmp/x"
	if _, err := validateConnection(c); err == nil {
		t.Errorf("主机以 - 开头应被拒")
	}

	c = base
	c.User = ""
	if _, err := validateConnection(c); err == nil {
		t.Errorf("空用户名应被拒")
	}

	// 正常输入：补默认值
	c = connectionInput{Name: "本地", User: "root"}
	got, err := validateConnection(c)
	if err != nil {
		t.Fatalf("正常输入不该被拒: %v", err)
	}
	if got.Port != defaultPort || got.Host != "127.0.0.1" || got.Charset != defaultCharset || got.Engine != engineMySQL {
		t.Fatalf("默认值补齐不对: %+v", got)
	}
}
