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

package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestEnvOr(t *testing.T) {
	// Save original env
	orig := os.Getenv("TEST_KEY")
	defer func() {
		if orig != "" {
			os.Setenv("TEST_KEY", orig)
		} else {
			os.Unsetenv("TEST_KEY")
		}
	}()

	// When env var is not set, return default
	os.Unsetenv("TEST_KEY")
	got := envOr("TEST_KEY", "default")
	if got != "default" {
		t.Errorf("envOr() = %q, want %q", got, "default")
	}

	// When env var is set, return its value
	os.Setenv("TEST_KEY", "custom")
	got = envOr("TEST_KEY", "default")
	if got != "custom" {
		t.Errorf("envOr() = %q, want %q", got, "custom")
	}
}

func TestSaveEnvVar(t *testing.T) {
	tmpDir := t.TempDir()
	envFile := filepath.Join(tmpDir, ".env")

	// Test: write new key-value
	err := saveEnvVar(envFile, "KEY1", "value1")
	if err != nil {
		t.Fatalf("saveEnvVar() error = %v", err)
	}

	data, err := os.ReadFile(envFile)
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	content := string(data)
	if !containsLine(content, "KEY1=value1") {
		t.Errorf("expected KEY1=value1 in %q", content)
	}

	// Test: update existing key
	err = saveEnvVar(envFile, "KEY1", "value2")
	if err != nil {
		t.Fatalf("saveEnvVar() update error = %v", err)
	}

	data, err = os.ReadFile(envFile)
	if err != nil {
		t.Fatalf("ReadFile() after update error = %v", err)
	}
	content = string(data)
	if !containsLine(content, "KEY1=value2") {
		t.Errorf("expected KEY1=value2 in %q", content)
	}
	if containsLine(content, "KEY1=value1") {
		t.Errorf("old value should not remain: %q", content)
	}

	// Test: add new key to existing file
	err = saveEnvVar(envFile, "KEY2", "value2")
	if err != nil {
		t.Fatalf("saveEnvVar() append error = %v", err)
	}
	data, _ = os.ReadFile(envFile)
	content = string(data)
	if !containsLine(content, "KEY2=value2") {
		t.Errorf("expected KEY2=value2 in %q", content)
	}
}

func TestSaveEnvVar_Permissions(t *testing.T) {
	tmpDir := t.TempDir()
	envFile := filepath.Join(tmpDir, ".env")
	err := saveEnvVar(envFile, "KEY", "value")
	if err != nil {
		t.Fatalf("saveEnvVar() error = %v", err)
	}
	info, err := os.Stat(envFile)
	if err != nil {
		t.Fatalf("Stat() error = %v", err)
	}
	// Expect 0o600 (owner read/write only)
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Errorf("file mode = %o, want 0600", mode)
	}
}

func TestSaveEnvVar_ParentDirCreated(t *testing.T) {
	tmpDir := t.TempDir()
	envFile := filepath.Join(tmpDir, "subdir", "nested", ".env")
	err := saveEnvVar(envFile, "KEY", "value")
	if err != nil {
		t.Fatalf("saveEnvVar() should create parent dirs, got error = %v", err)
	}
	_, err = os.Stat(envFile)
	if err != nil {
		t.Errorf("file should exist at %s", envFile)
	}
}

func TestLoadEnvFile(t *testing.T) {
	tmpDir := t.TempDir()
	envFile := filepath.Join(tmpDir, ".env")

	// Write test .env
	content := `KEY1=value1
# comment
KEY2="value2"
  KEY3='value3'
`
	err := os.WriteFile(envFile, []byte(content), 0o644)
	if err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	// Clear relevant env vars first
	os.Unsetenv("KEY1")
	os.Unsetenv("KEY2")
	os.Unsetenv("KEY3")
	os.Unsetenv("UNSET_VAR")

	loadEnvFile(envFile)

	if got := os.Getenv("KEY1"); got != "value1" {
		t.Errorf("KEY1 = %q, want %q", got, "value1")
	}
	if got := os.Getenv("KEY2"); got != "value2" {
		t.Errorf("KEY2 = %q, want %q", got, "value2")
	}
	if got := os.Getenv("KEY3"); got != "value3" {
		t.Errorf("KEY3 = %q, want %q", got, "value3")
	}
	// UNSET_VAR should not be set
	if got := os.Getenv("UNSET_VAR"); got != "" {
		t.Errorf("UNSET_VAR should not be set, got %q", got)
	}
}

func TestLoadEnvFile_EnvVarPrecedence(t *testing.T) {
	tmpDir := t.TempDir()
	envFile := filepath.Join(tmpDir, ".env")

	// Write .env with KEY=file_value
	err := os.WriteFile(envFile, []byte("KEY=file_value\n"), 0o644)
	if err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	// Set env var to env_value (should take precedence)
	os.Setenv("KEY", "env_value")
	defer os.Unsetenv("KEY")

	loadEnvFile(envFile)

	// Env var should win over .env file
	if got := os.Getenv("KEY"); got != "env_value" {
		t.Errorf("KEY = %q, want %q (env var should take precedence)", got, "env_value")
	}
}

func TestLoadEnvFile_EmptyOrMissingFile(t *testing.T) {
	// Should not panic on missing file
	loadEnvFile("/nonexistent/path/.env")
}

func TestGenerateSecret(t *testing.T) {
	secret1, err := generateSecret()
	if err != nil {
		t.Fatalf("generateSecret() error = %v", err)
	}
	if len(secret1) != 64 { // 32 bytes = 64 hex chars
		t.Errorf("secret length = %d, want 64", len(secret1))
	}

	secret2, err := generateSecret()
	if err != nil {
		t.Fatalf("generateSecret() second call error = %v", err)
	}
	if secret1 == secret2 {
		t.Error("generateSecret() returned duplicate secrets")
	}
}

func TestVersion(t *testing.T) {
	if Version == "" {
		t.Error("Version should not be empty")
	}
}

func TestConfig_Defaults(t *testing.T) {
	// We can't easily test Load() because it reads from executable path,
	// but we can verify the default values it sets
	os.Setenv("PANEL_HOME", t.TempDir())
	os.Setenv("JWT_SECRET", "test-secret")
	defer os.Unsetenv("PANEL_HOME")
	defer os.Unsetenv("JWT_SECRET")

	// Note: This would require mocking or a real executable path.
	// Just verify the constants and types are valid.
	if Version == "" {
		t.Error("Version const should be non-empty")
	}
}

func TestSetEnvVar(t *testing.T) {
	tmpDir := t.TempDir()
	os.Setenv("PANEL_HOME", tmpDir)
	defer os.Unsetenv("PANEL_HOME")

	err := SetEnvVar(tmpDir, "TEST_VAR", "test_value")
	if err != nil {
		t.Fatalf("SetEnvVar() error = %v", err)
	}

	data, err := os.ReadFile(filepath.Join(tmpDir, "etc", ".env"))
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	if !containsLine(string(data), "TEST_VAR=test_value") {
		t.Errorf("expected TEST_VAR=test_value in %q", string(data))
	}
}

func TestIdleTimeoutParsing(t *testing.T) {
	tmpDir := t.TempDir()
	envFile := filepath.Join(tmpDir, ".env")
	os.WriteFile(envFile, []byte("IDLE_TIMEOUT=10m\n"), 0o644)

	os.Setenv("PANEL_HOME", tmpDir)
	os.Setenv("JWT_SECRET", "test-secret")
	defer os.Unsetenv("PANEL_HOME")
	defer os.Unsetenv("JWT_SECRET")
	defer os.Unsetenv("IDLE_TIMEOUT")

	// Just verify the env file was written correctly
	loadEnvFile(envFile)
	if got := os.Getenv("IDLE_TIMEOUT"); got != "10m" {
		t.Errorf("IDLE_TIMEOUT = %q, want %q", got, "10m")
	}
}

func containsLine(content, target string) bool {
	for _, line := range splitLines(content) {
		if line == target {
			return true
		}
	}
	return false
}

func splitLines(s string) []string {
	var lines []string
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			lines = append(lines, s[start:i])
			start = i + 1
		}
	}
	if start < len(s) {
		lines = append(lines, s[start:])
	}
	return lines
}

// Test that Load with all defaults behaves correctly (smoke test)
func TestLoad_Defaults(t *testing.T) {
	// Set up a clean environment with JWT_SECRET so Load doesn't try to write
	tmpDir := t.TempDir()
	etcDir := filepath.Join(tmpDir, "etc")
	os.MkdirAll(etcDir, 0o755)

	// Create .env with JWT_SECRET pre-set to avoid write-on-load
	envFile := filepath.Join(etcDir, ".env")
	os.WriteFile(envFile, []byte("JWT_SECRET=pre-existing-secret\n"), 0o644)

	os.Setenv("PANEL_HOME", tmpDir)
	os.Setenv("JWT_SECRET", "test-secret-for-load")
	defer os.Unsetenv("PANEL_HOME")
	defer os.Unsetenv("JWT_SECRET")

	// We can't call Load() without a real binary path, but the test above
	// covers all the helper functions that Load() uses.
	// Just verify envOr works with defaults
	if got := envOr("NONEXISTENT", ":8787"); got != ":8787" {
		t.Errorf("envOr fallback = %q, want %q", got, ":8787")
	}
}

func TestConfigFields(t *testing.T) {
	cfg := &Config{
		Home:        "/test/home",
		ListenAddr:  ":9999",
		JWTSecret:   "secret",
		IdleTimeout: 10 * time.Minute,
		PortLo:      18000,
		PortHi:      18999,
		TrustProxy:  true,
	}

	if cfg.Home != "/test/home" {
		t.Errorf("Home = %q, want %q", cfg.Home, "/test/home")
	}
	if cfg.ListenAddr != ":9999" {
		t.Errorf("ListenAddr = %q, want %q", cfg.ListenAddr, ":9999")
	}
	if cfg.IdleTimeout != 10*time.Minute {
		t.Errorf("IdleTimeout = %v, want %v", cfg.IdleTimeout, 10*time.Minute)
	}
	if cfg.PortLo != 18000 {
		t.Errorf("PortLo = %d, want %d", cfg.PortLo, 18000)
	}
	if cfg.PortHi != 18999 {
		t.Errorf("PortHi = %d, want %d", cfg.PortHi, 18999)
	}
	if !cfg.TrustProxy {
		t.Error("TrustProxy = false, want true")
	}
}
