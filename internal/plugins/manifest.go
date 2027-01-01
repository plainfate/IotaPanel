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

// Package plugins 实现插件生命周期管理：
// 冷启动、端口认领、空闲退出、保活、安装/卸载。
package plugins

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

// validNameRe 是插件名的白名单：小写字母数字开头，仅含小写字母、数字、点、下划线与连字符。
// 插件名会拼进文件路径与 URL 路径段，必须严格限定字符集，
// 否则 "%2e%2e%2f" 之类的解码结果可穿出插件目录（路径穿越）。
var validNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// ValidName 判断插件名是否合法（白名单校验）。
func ValidName(name string) bool {
	return validNameRe.MatchString(name)
}

// validBindRe 限定绑定地址：IP 或主机名，不允许含端口与空白。
var validBindRe = regexp.MustCompile(`^[0-9A-Za-z\.\-:]{1,64}$`)

// validCommand 判断入口路径是否安全：必须是插件目录内的相对路径，
// 不允许绝对路径、盘符、上跳（..）与反斜杠穿越。
func validCommand(cmd string) bool {
	if cmd == "" {
		return false
	}
	if strings.HasPrefix(cmd, "/") || strings.HasPrefix(cmd, `\`) {
		return false
	}
	if filepath.IsAbs(cmd) || filepath.VolumeName(cmd) != "" {
		return false
	}
	clean := filepath.Clean(cmd)
	if clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return false
	}
	return !strings.Contains(clean, "..")
}

// Manifest 是插件元信息文件 manifest.yaml 的结构。
type Manifest struct {
	Name          string   `yaml:"name"`
	Title         string   `yaml:"title"`
	TitleEn       string   `yaml:"title_en"` // 英文标题（可选；面板语言为英文时优先展示）
	Version       string   `yaml:"version"`
	Author        string   `yaml:"author"`
	Description   string   `yaml:"description"`
	DescriptionEn string   `yaml:"description_en"` // 英文描述（可选）
	Language      string   `yaml:"language"`
	Bind          string   `yaml:"bind"`    // 默认 127.0.0.1
	Command       string   `yaml:"command"` // 相对插件目录的可执行入口，如 bin/file-manager
	Args          []string `yaml:"args"`
	Keepalive     bool     `yaml:"keepalive"` // 安装时默认保活
	Auth          string   `yaml:"auth"`      // "" = 需面板登录；"none" = 免面板登录（插件自鉴权，如 MCP /mcp 端点）
	Menus         []Menu   `yaml:"menus"`
}

type Menu struct {
	Title   string `yaml:"title" json:"title"`
	TitleEn string `yaml:"title_en" json:"title_en,omitempty"` // 英文菜单名（可选）
	Icon    string `yaml:"icon" json:"icon"`
	Path    string `yaml:"path" json:"path"`       // 插件侧路由，如 /
	Section string `yaml:"section" json:"section"` // 侧边栏分组，如 tools / system
}

// LoadManifest 从插件安装目录读取并校验 manifest.yaml。
// 校验要点：
//   - name 必须合法，且与所在目录名一致（否则数据库键与文件路径会各说各话）
//   - command 必须是插件目录内的相对路径（禁止 ../ 与绝对路径）
//   - bind 只允许地址，不含端口
func LoadManifest(dir string) (*Manifest, error) {
	data, err := os.ReadFile(filepath.Join(dir, "manifest.yaml"))
	if err != nil {
		return nil, fmt.Errorf("读取 manifest.yaml 失败: %w", err)
	}
	return parseManifest(data, filepath.Base(filepath.Clean(dir)))
}

// ParseManifestStrict 校验一段 manifest 字节内容，并额外要求其 name 等于 expectName。
// 供「远程插件包安装」在落盘前先做一次内存校验。
func ParseManifestStrict(data []byte, expectName string) (*Manifest, error) {
	return parseManifest(data, expectName)
}

// LoadManifestIn 从 dir 读取 manifest.yaml，并要求其 name 等于 expectName。
// 供临时解压目录（目录名与插件名不同）在替换前做最终校验。
func LoadManifestIn(dir, expectName string) (*Manifest, error) {
	data, err := os.ReadFile(filepath.Join(dir, "manifest.yaml"))
	if err != nil {
		return nil, fmt.Errorf("读取 manifest.yaml 失败: %w", err)
	}
	return parseManifest(data, expectName)
}

// parseManifest 解析并校验 manifest 内容。
// expectName 非空时要求 manifest 的 name 与之相同（用于「包内顶层目录名」一致性校验）。
func parseManifest(data []byte, expectName string) (*Manifest, error) {
	var mf Manifest
	if err := yaml.Unmarshal(data, &mf); err != nil {
		return nil, fmt.Errorf("解析 manifest.yaml 失败: %w", err)
	}
	if mf.Name == "" {
		return nil, fmt.Errorf("manifest.yaml 缺少 name")
	}
	if !ValidName(mf.Name) {
		return nil, fmt.Errorf("插件名不合法（仅允许小写字母、数字、点、下划线与连字符）: %s", mf.Name)
	}
	// 目录名与 name 不一致时拒绝加载：安装、卸载、日志、端口映射全部以目录名为准，
	// 两者不一致会造成「显示已装但起不来」「保活写到不存在的记录」等怪象。
	if expectName != "" && expectName != "." && expectName != mf.Name {
		return nil, fmt.Errorf("manifest 的 name(%s) 与插件目录名(%s) 不一致", mf.Name, expectName)
	}
	if mf.Command == "" {
		return nil, fmt.Errorf("manifest.yaml 缺少 command")
	}
	if !validCommand(mf.Command) {
		return nil, fmt.Errorf("command 必须是插件目录内的相对路径: %s", mf.Command)
	}
	if mf.Bind == "" {
		mf.Bind = "127.0.0.1"
	}
	if !validBindRe.MatchString(mf.Bind) {
		return nil, fmt.Errorf("bind 地址不合法: %s", mf.Bind)
	}
	if mf.Title == "" {
		mf.Title = mf.Name
	}
	return &mf, nil
}
