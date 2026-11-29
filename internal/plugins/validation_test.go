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

package plugins

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestValidName 验证插件名白名单：这是路径穿越与目录覆盖的第一道闸门。
func TestValidName(t *testing.T) {
	ok := []string{"hello", "file-manager", "mcp-agent", "a", "a1", "a.b", "a_b", "x-1.2.3"}
	bad := []string{
		"", ".", "..", "../etc", "a/b", `a\b`, "/abs", "A-Upper",
		"-lead", ".hidden", "名字", "a b", "a\x00b",
		strings.Repeat("a", 65),
	}
	for _, n := range ok {
		if !ValidName(n) {
			t.Errorf("ValidName(%q) 应为 true", n)
		}
	}
	for _, n := range bad {
		if ValidName(n) {
			t.Errorf("ValidName(%q) 应为 false", n)
		}
	}
}

// TestLoadManifestValidation 验证 manifest 的各类非法输入被拒绝。
func TestLoadManifestValidation(t *testing.T) {
	write := func(t *testing.T, dir, content string) {
		t.Helper()
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "manifest.yaml"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("合法插件", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "good-plugin")
		write(t, dir, "name: good-plugin\ncommand: bin/good-plugin\nbind: 127.0.0.1\n")
		mf, err := LoadManifest(dir)
		if err != nil {
			t.Fatalf("合法 manifest 被拒绝: %v", err)
		}
		if mf.Name != "good-plugin" || mf.Title != "good-plugin" {
			t.Errorf("解析结果不符: %+v", mf)
		}
	})

	t.Run("目录名与 name 不一致", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "dir-name")
		write(t, dir, "name: other-name\ncommand: bin/x\n")
		if _, err := LoadManifest(dir); err == nil {
			t.Fatal("name 与目录名不一致时应拒绝")
		}
	})

	t.Run("command 路径穿越", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "evil")
		write(t, dir, "name: evil\ncommand: ../../bin/sh\n")
		if _, err := LoadManifest(dir); err == nil {
			t.Fatal("command 含 .. 时应拒绝")
		}
	})

	t.Run("command 绝对路径", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "evil2")
		write(t, dir, "name: evil2\ncommand: /bin/sh\n")
		if _, err := LoadManifest(dir); err == nil {
			t.Fatal("command 为绝对路径时应拒绝")
		}
	})

	t.Run("插件名非法", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "Bad_Name")
		write(t, dir, "name: Bad_Name\ncommand: bin/x\n")
		if _, err := LoadManifest(dir); err == nil {
			t.Fatal("非法插件名应拒绝")
		}
	})

	t.Run("bind 含端口", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "with-port")
		write(t, dir, "name: with-port\ncommand: bin/x\nbind: \"127.0.0.1; rm -rf /\"\n")
		if _, err := LoadManifest(dir); err == nil {
			t.Fatal("非法 bind 应拒绝")
		}
	})
}

// TestParseManifestStrict 验证远程安装时的「包名与 manifest 一致」校验。
func TestParseManifestStrict(t *testing.T) {
	data := []byte("name: file-manager\ncommand: bin/file-manager\n")
	if _, err := ParseManifestStrict(data, "file-manager"); err != nil {
		t.Fatalf("一致的包名应通过: %v", err)
	}
	// 恶意包：顶层目录叫 evil，却自称 file-manager，企图覆盖官方插件
	if _, err := ParseManifestStrict(data, "evil"); err == nil {
		t.Fatal("包名与 manifest 不一致时必须拒绝（防覆盖同名插件）")
	}
}

// TestTailFile 验证日志尾部读取：只取末尾若干行，且不整文件载入。
func TestTailFile(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "x.log")
	var sb strings.Builder
	for i := 0; i < 1000; i++ {
		sb.WriteString("line-")
		sb.WriteString(strings.Repeat("x", i%7))
		if i < 999 {
			sb.WriteString("\n")
		}
	}
	if err := os.WriteFile(p, []byte(sb.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	got, err := TailFile(p, 5, 64<<10)
	if err != nil {
		t.Fatalf("读取失败: %v", err)
	}
	lines := strings.Split(got, "\n")
	if len(lines) != 5 {
		t.Fatalf("应返回 5 行，实际 %d 行: %q", len(lines), got)
	}
	if !strings.HasPrefix(lines[len(lines)-1], "line-") {
		t.Errorf("末行内容异常: %q", lines[len(lines)-1])
	}

	// 不存在的文件应返回错误而不是空串
	if _, err := TailFile(filepath.Join(dir, "nope.log"), 5, 1024); err == nil {
		t.Error("不存在的文件应返回错误")
	}

	// 空文件返回空串
	empty := filepath.Join(dir, "empty.log")
	if err := os.WriteFile(empty, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if s, err := TailFile(empty, 5, 1024); err != nil || s != "" {
		t.Errorf("空文件应返回空串，实际 %q, err=%v", s, err)
	}
}
