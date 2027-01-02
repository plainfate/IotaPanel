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
	"os"
	"path/filepath"
	"testing"
)

// TestLoadConfigCorruptFileUsesDefaults 验证配置文件损坏时不会静默覆盖原文件，
// 而是记录错误并用默认开关启动（只读/写默认开启，shell 默认关闭）。
func TestLoadConfigCorruptFileUsesDefaults(t *testing.T) {
	home := t.TempDir()
	dir := t.TempDir()
	path := filepath.Join(dir, configFileName)
	bad := "admin_password: [broken\n"
	if err := os.WriteFile(path, []byte(bad), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := loadConfig(home, dir)
	if !cfg.EnableRead || !cfg.EnableWrite {
		t.Fatalf("损坏配置应按默认值开启读写工具，实际 read=%v write=%v", cfg.EnableRead, cfg.EnableWrite)
	}
	if cfg.AllowShell {
		t.Fatal("损坏配置不应默认开启 allow_shell")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != bad {
		t.Fatalf("损坏配置不应被自动覆盖，实际内容: %q", raw)
	}
}
