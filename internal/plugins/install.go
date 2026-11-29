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
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// CatalogItem 商城条目（来自内嵌官方插件包）。
type CatalogItem struct {
	Name        string `json:"name"`
	Title       string `json:"title"`
	Version     string `json:"version"`
	Author      string `json:"author"`
	Description string `json:"description"`
	Language    string `json:"language"`
	Installed   bool   `json:"installed"`
}

// ListCatalog 枚举内嵌插件目录中的 manifest.yaml。
func ListCatalog(emb fs.FS) ([]CatalogItem, error) {
	dirs, err := fs.ReadDir(emb, "plugins")
	if err != nil {
		return nil, err
	}
	items := []CatalogItem{}
	for _, d := range dirs {
		if !d.IsDir() {
			continue
		}
		data, err := fs.ReadFile(emb, path.Join("plugins", d.Name(), "manifest.yaml"))
		if err != nil {
			continue
		}
		var mf Manifest
		if err := yaml.Unmarshal(data, &mf); err != nil {
			continue
		}
		items = append(items, CatalogItem{
			Name: mf.Name, Title: mf.Title, Version: mf.Version,
			Author: mf.Author, Description: mf.Description, Language: mf.Language,
		})
	}
	return items, nil
}

// CatalogContains 判断内嵌插件包中是否存在该插件。
func CatalogContains(emb fs.FS, name string) bool {
	_, err := fs.Stat(emb, path.Join("plugins", name, "manifest.yaml"))
	return err == nil
}

// InstallFromEmbed 将内嵌插件包完整复制到 PANEL_HOME/plugins/<name>。
//
// 原子性：先解到 home/tmp 下的临时目录，全部成功后再替换正式目录；替换时把旧目录
// 改名成备份，替换失败就还原。旧实现是「先 RemoveAll 再解压」，中途失败（磁盘满、
// 权限变化、压缩包损坏）会把可用版本清空，而数据库里仍标着「已安装」，
// 插件从此起不来，用户只能手动删目录重装。
func InstallFromEmbed(emb fs.FS, home, name string) error {
	base := path.Join("plugins", name)
	if _, err := fs.Stat(emb, path.Join(base, "manifest.yaml")); err != nil {
		return fmt.Errorf("插件包不存在: %s", name)
	}
	pluginsDir := filepath.Join(home, "plugins")
	if err := os.MkdirAll(pluginsDir, 0o755); err != nil {
		return err
	}
	// 临时目录放在 home/tmp（与 plugins/ 同级）：必须在同一文件系统上，
	// rename 才能是原子的；也不能放 plugins/ 里，否则会被「拷贝即安装」的扫描误登记成插件。
	tmpRoot := filepath.Join(home, "tmp")
	if err := os.MkdirAll(tmpRoot, 0o755); err != nil {
		return err
	}
	tmpDir, err := os.MkdirTemp(tmpRoot, "install-"+name+"-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir) // 成功路径上 tmpDir 已被 rename 走，这里只清理失败残留

	if err := extractPlugin(emb, base, tmpDir, name); err != nil {
		return err
	}
	dest := filepath.Join(pluginsDir, name)
	backup := ""
	if _, statErr := os.Stat(dest); statErr == nil {
		backup = filepath.Join(tmpRoot, "backup-"+name+"-"+strconv.FormatInt(time.Now().UnixNano(), 36))
		if err := os.Rename(dest, backup); err != nil {
			return fmt.Errorf("备份旧版本失败（未做任何改动）: %w", err)
		}
	}
	if err := os.Rename(tmpDir, dest); err != nil {
		if backup != "" {
			_ = os.Rename(backup, dest) // 回滚：宁可回到旧版本，也不留下半个插件
		}
		return fmt.Errorf("安装插件失败（已回滚）: %w", err)
	}
	if backup != "" {
		_ = os.RemoveAll(backup)
	}
	return nil
}

// extractPlugin 把内嵌的插件目录树解到 target 目录，并按 manifest 精确赋执行权限。
// name 是插件名：临时目录叫 install-xxx-123，与 manifest 里的 name 不同，
// 因此这里必须用 LoadManifestIn（显式指定期望名），不能用 LoadManifest（它要求目录名==name）。
func extractPlugin(emb fs.FS, base, target, name string) error {
	err := fs.WalkDir(emb, base, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, relErr := filepath.Rel(filepath.FromSlash(base), filepath.FromSlash(p))
		if relErr != nil {
			return relErr
		}
		dst := filepath.Join(target, rel)
		if d.IsDir() {
			return os.MkdirAll(dst, 0o755)
		}
		data, err := fs.ReadFile(emb, p)
		if err != nil {
			return err
		}
		// 内嵌的插件二进制以 .gz 存储（build.sh 压缩），安装时解压
		if strings.HasPrefix(strings.TrimPrefix(p, base), "/bin/") && strings.HasSuffix(p, ".gz") {
			gr, err := gzip.NewReader(bytes.NewReader(data))
			if err != nil {
				return fmt.Errorf("解压插件二进制失败: %w", err)
			}
			raw, err := io.ReadAll(gr)
			gr.Close()
			if err != nil {
				return err
			}
			data = raw
			dst = strings.TrimSuffix(dst, ".gz")
		}
		return os.WriteFile(dst, data, 0o644)
	})
	if err != nil {
		return err
	}
	// 只给 manifest 声明的入口文件加执行权限。
	// 旧实现把 bin/ 下所有文件一律 0755：多给权限既无必要，
	// 也让「插件目录里被人塞了脚本」这件事更容易被利用。
	//
	// 这里的失败必须显式处理：漏了这一步，Linux 上插件会以 0644 落盘，
	// 启动时报 "permission denied"，而界面上只看到一个没头没尾的 502。
	mf, err := LoadManifestIn(target, name)
	if err != nil {
		return fmt.Errorf("读取插件清单失败: %w", err)
	}
	if mf.Command != "" {
		entry := filepath.Join(target, filepath.FromSlash(mf.Command))
		if _, statErr := os.Stat(entry); statErr != nil {
			return fmt.Errorf("插件入口 %s 不在安装包内: %w", mf.Command, statErr)
		}
		if err := os.Chmod(entry, 0o755); err != nil {
			return fmt.Errorf("设置插件入口执行权限失败: %w", err)
		}
	}
	return nil
}

// Uninstall 停止并删除插件目录。
func (m *Manager) Uninstall(name string) error {
	_ = m.Stop(name)
	dir := filepath.Join(m.Home, "plugins", name)
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	return nil
}
