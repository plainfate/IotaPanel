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
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// TestToolRegistry 保证注册表里的每个工具都有实现、名字唯一，
// 且 tools/list 的输出与注册表顺序一致。
func TestToolRegistry(t *testing.T) {
	seen := make(map[string]bool, len(mcpTools))
	for _, tool := range mcpTools {
		if tool.name == "" {
			t.Fatal("工具注册表里存在空名字")
		}
		if seen[tool.name] {
			t.Fatalf("工具名重复: %s", tool.name)
		}
		seen[tool.name] = true
		if tool.description == "" {
			t.Fatalf("工具 %s 缺少描述", tool.name)
		}
		if tool.run == nil {
			t.Fatalf("工具 %s 缺少实现", tool.name)
		}
		if tool.inputSchema["type"] != "object" {
			t.Fatalf("工具 %s 的 inputSchema 不是 object", tool.name)
		}
	}

	defs := toolDefs()
	if len(defs) != len(mcpTools) {
		t.Fatalf("tools/list 返回 %d 个工具，注册表有 %d 个", len(defs), len(mcpTools))
	}
	for i, def := range defs {
		if def["name"] != mcpTools[i].name {
			t.Fatalf("tools/list 第 %d 项是 %v，注册表是 %s", i, def["name"], mcpTools[i].name)
		}
		if def["description"] != mcpTools[i].description {
			t.Fatalf("工具 %s 的描述与注册表不一致", mcpTools[i].name)
		}
	}
}

// TestServerVersionMatchesManifest 防止 MCP serverInfo.version 与插件版本再次漂移。
func TestServerVersionMatchesManifest(t *testing.T) {
	raw, err := os.ReadFile("manifest.yaml")
	if err != nil {
		t.Fatalf("读取 manifest.yaml 失败: %v", err)
	}
	var mf struct {
		Version string `yaml:"version"`
	}
	if err := yaml.Unmarshal(raw, &mf); err != nil {
		t.Fatalf("解析 manifest.yaml 失败: %v", err)
	}
	if mf.Version == "" {
		t.Fatal("manifest.yaml 缺少 version")
	}

	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize"}`))
	req.Header.Set("Authorization", "Bearer test-token")
	rec := httptest.NewRecorder()
	mcpHandler(rec, req, "test-token", t.TempDir(), Config{}, nil)

	var resp struct {
		Result struct {
			ServerInfo struct {
				Version string `json:"version"`
			} `json:"serverInfo"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("解析 initialize 响应失败: %v（body=%s）", err, rec.Body.String())
	}
	if resp.Result.ServerInfo.Version != mf.Version {
		t.Fatalf("serverInfo.version=%q，manifest.yaml version=%q", resp.Result.ServerInfo.Version, mf.Version)
	}
}
