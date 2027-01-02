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

// TestLoadConfigFile 验证配置文件缺失、损坏、正常三种情况：
// 缺失由调用方决定是否写默认；损坏必须返回错误，不能静默当默认值。
func TestLoadConfigFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")

	if _, exists, err := loadConfigFile(path); err != nil || exists {
		t.Fatalf("缺失文件应返回 exists=false, err=nil，实际 exists=%v err=%v", exists, err)
	}

	if err := os.WriteFile(path, []byte("listen: [bad\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, exists, err := loadConfigFile(path); err == nil || !exists {
		t.Fatalf("损坏文件应返回 err != nil 且 exists=true，实际 exists=%v err=%v", exists, err)
	}

	if err := os.WriteFile(path, []byte("mode: selfsigned\nlisten: \":9443\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, exists, err := loadConfigFile(path)
	if err != nil || !exists {
		t.Fatalf("正常文件读取失败: exists=%v err=%v", exists, err)
	}
	if cfg.Mode != "selfsigned" || cfg.Listen != ":9443" {
		t.Fatalf("配置读取结果不对: mode=%q listen=%q", cfg.Mode, cfg.Listen)
	}
}
