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

package api

// 商城扩展：远程 URL 安装插件（流程：下载 → 哈希校验 → 解压 → 原子替换 → 注册）。
//
// 安全边界（务必保持）：这条路径本质上是「一次 HTTP 请求换取本机代码执行」——
// 下载来的插件会被核心 exec 成同级进程。因此：
//   - 明文 HTTP 下载必须带 SHA256（否则易被中间人投毒）；
//   - 拒绝私网/回环/链路本地地址（防 SSRF 打到云元数据、内网服务）；
//   - 限制重定向次数，且每次跳转同样经过地址校验；
//   - 包内顶层目录名必须与 manifest 的 name 一致（防覆盖同名官方插件）；
//   - 先解压到临时目录，校验通过后再原子替换，失败不破坏已装版本。

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"iotapanel/internal/db"
	"iotapanel/internal/plugins"
)

const (
	// maxRemotePluginSize 远程插件包大小上限（64MB，防恶意大包）
	maxRemotePluginSize = 64 << 20
	// maxRedirects 允许的最大重定向次数
	maxRedirects = 3
	// maxPluginUnpackBytes 插件包解压后总大小上限（防 gzip 炸弹把磁盘写满）
	maxPluginUnpackBytes = 256 << 20
)

// handleStoreInstallURL 从 URL 下载插件包（.tar.gz，内含 <插件名>/manifest.yaml），
// 可选 SHA256 校验，解压后注册到面板（无需重启）。
// 请求体: {"url": "https://.../my-plugin.tar.gz", "sha256": "可选校验值"}
func (s *Server) handleStoreInstallURL(w http.ResponseWriter, r *http.Request) {
	var req struct {
		URL    string `json:"url"`
		SHA256 string `json:"sha256"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.URL == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "缺少插件包下载地址"})
		return
	}
	u, err := url.Parse(req.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "仅支持 http/https 且需带主机名的下载地址"})
		return
	}
	// 明文 HTTP 且未提供哈希：拒绝（下载物随后会被执行，不能靠运气）
	wantHash := strings.ToLower(strings.TrimSpace(req.SHA256))
	warning := ""
	if wantHash == "" {
		if u.Scheme != "https" {
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error": "使用 http 明文地址安装插件时必须提供 SHA256 校验值（否则插件包可能被中间人篡改）",
			})
			return
		}
		warning = "未提供 SHA256 校验值，已安装但无法验证包完整性；生产环境建议填写校验值"
	}
	if wantHash != "" {
		if _, err := hex.DecodeString(wantHash); err != nil || len(wantHash) != 64 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "SHA256 校验值格式不正确（应为 64 位十六进制）"})
			return
		}
	}

	// 1. 准备临时目录；下载到临时文件，边下边算 SHA256（不把整包读进内存）。
	pluginRoot := filepath.Join(s.cfg.Home, "plugins")
	if err := os.MkdirAll(pluginRoot, 0o755); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	tmpRoot := filepath.Join(s.cfg.Home, "tmp")
	if err := os.MkdirAll(tmpRoot, 0o755); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	tmpDir, err := os.MkdirTemp(tmpRoot, "install-remote-")
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "创建临时目录失败: " + err.Error()})
		return
	}
	// 任何一步失败都要清掉临时目录（临时目录不在 plugins/ 下，不会被插件扫描误认）
	defer func() {
		if err := os.RemoveAll(tmpDir); err != nil {
			s.log.Warn("清理安装临时目录失败", "path", tmpDir, "err", err)
		}
	}()

	pkgWriter, err := os.CreateTemp(tmpRoot, "download-remote-")
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "创建临时文件失败: " + err.Error()})
		return
	}
	pkgPath := pkgWriter.Name()
	pkgClosed := false
	defer func() {
		if !pkgClosed {
			if err := pkgWriter.Close(); err != nil {
				s.log.Warn("关闭下载临时文件失败", "err", err)
			}
		}
	}()
	defer func() {
		if err := os.Remove(pkgPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			s.log.Warn("清理下载临时文件失败", "path", pkgPath, "err", err)
		}
	}()

	client := newSafeHTTPClient(60 * time.Second)
	httpReq, err := http.NewRequestWithContext(r.Context(), http.MethodGet, req.URL, nil)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "下载失败: " + err.Error()})
		return
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "下载失败: " + err.Error()})
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": fmt.Sprintf("下载失败: HTTP %d", resp.StatusCode)})
		return
	}
	hasher := sha256.New()
	n, err := io.Copy(io.MultiWriter(pkgWriter, hasher), io.LimitReader(resp.Body, maxRemotePluginSize+1))
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "读取下载内容失败: " + err.Error()})
		return
	}
	if n > maxRemotePluginSize {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": fmt.Sprintf("插件包过大（超过 %d MB）", maxRemotePluginSize>>20),
		})
		return
	}
	if err := pkgWriter.Close(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "关闭下载文件失败: " + err.Error()})
		return
	}
	pkgClosed = true
	if wantHash != "" && hex.EncodeToString(hasher.Sum(nil)) != wantHash {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "SHA256 校验失败，包可能被篡改或下载不完整"})
		return
	}

	// 2. 解压到临时目录（从磁盘流式读，不把整包读进内存）
	pkgReader, err := os.Open(pkgPath)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "打开下载文件失败: " + err.Error()})
		return
	}
	defer pkgReader.Close()

	name, err := unpackPluginPackageTo(pkgReader, tmpDir)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "插件包解析失败: " + err.Error()})
		return
	}
	if !plugins.ValidName(name) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "包内插件名不合法: " + name})
		return
	}
	// 直接从落盘结果校验 manifest：名字必须与顶层目录一致，
	// 否则恶意包可自称 file-manager 去覆盖同名官方插件目录
	mf, err := plugins.LoadManifestIn(tmpDir, name)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "manifest 校验失败: " + err.Error()})
		return
	}
	// 只给 manifest 声明的入口文件加执行位（其余文件保持 0644）
	if mf.Command != "" {
		entry := filepath.Join(tmpDir, filepath.FromSlash(mf.Command))
		if _, statErr := os.Stat(entry); statErr == nil {
			if err := os.Chmod(entry, 0o755); err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "设置插件入口执行权限失败: " + err.Error()})
				return
			}
		}
	}

	// 3. 原子替换文件并登记数据库；任何一步失败都回滚到旧版本。
	if err := s.registerRemotePlugin(name, mf, tmpDir, pluginRoot, req.URL, wantHash != ""); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	out := map[string]any{"ok": true, "plugin": name, "version": mf.Version}
	if warning != "" {
		out["warning"] = warning
	}
	writeJSON(w, http.StatusOK, out)
}

// registerRemotePlugin 把已经校验过的插件目录原子替换到 plugins/<name>，
// 再登记数据库。文件替换成功后若数据库写入失败，会删除新版本并恢复旧版本。
// 调用方负责临时目录的清理；成功时 tmpDir 已被重命名为正式目录。
func (s *Server) registerRemotePlugin(name string, mf *plugins.Manifest, tmpDir, pluginRoot, rawURL string, shaVerified bool) error {
	s.installMu.Lock()
	defer s.installMu.Unlock()

	dest := filepath.Join(pluginRoot, name)
	backup := ""
	if _, err := os.Stat(dest); err == nil {
		backup = dest + ".bak-" + time.Now().Format("20060102150405")
		if err := os.Rename(dest, backup); err != nil {
			return fmt.Errorf("备份旧版本失败: %w", err)
		}
	}
	if err := os.Rename(tmpDir, dest); err != nil {
		if backup != "" {
			if rbErr := os.Rename(backup, dest); rbErr != nil {
				return fmt.Errorf("安装失败: %w（回滚旧版本失败: %v）", err, rbErr)
			}
		}
		return fmt.Errorf("安装失败: %w", err)
	}

	existingKeepalive := false
	if _, installed := s.db.GetPlugin(name); installed {
		existingKeepalive = s.db.IsKeepalive(name)
	}
	if err := s.db.UpsertPlugin(db.PluginRecord{
		Name: mf.Name, Title: mf.Title, Version: mf.Version,
		Author: mf.Author, Description: mf.Description,
		InstalledAt: db.Now(), Source: "remote",
	}); err != nil {
		if rmErr := os.RemoveAll(dest); rmErr != nil {
			s.log.Error("安装回滚：删除新版本失败", "plugin", name, "err", rmErr)
		}
		if backup != "" {
			if rbErr := os.Rename(backup, dest); rbErr != nil {
				s.log.Error("安装回滚：恢复旧版本失败", "plugin", name, "err", rbErr)
			}
		}
		return err
	}
	if err := s.db.SetKeepalive(name, existingKeepalive || mf.Keepalive); err != nil {
		s.log.Warn("设置插件保活失败", "plugin", name, "err", err)
	}
	if backup != "" {
		if err := os.RemoveAll(backup); err != nil {
			s.log.Warn("清理旧版本备份失败", "plugin", name, "backup", backup, "err", err)
		}
	}
	s.log.Info("plugin installed from URL", "plugin", name, "version", mf.Version,
		"url", redactURL(rawURL), "sha256_verified", shaVerified)
	return nil
}

// redactURL 去掉 URL 中的用户信息、查询串和片段，避免把令牌写进日志。
func redactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	u.User = nil
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}

// isBlockedAddr 判断目标地址是否属于禁止访问的范围（防 SSRF）。
// 面板常部署在云主机上，169.254.169.254 这类元数据地址一旦可达即可泄露凭据。
func isBlockedAddr(ip net.IP) bool {
	if ip == nil {
		return true
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsUnspecified() ||
		ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() {
		return true
	}
	// 0.0.0.0/8：IsUnspecified 只覆盖 0.0.0.0 本身
	if len(ip.To4()) == 4 && ip.To4()[0] == 0 {
		return true
	}
	return false
}

// newSafeHTTPClient 返回一个禁止访问内网地址的 HTTP 客户端。
//
// 关键在于校验「实际拨号的 IP」而非 URL 里的主机名：
// 域名可解析到 127.0.0.1，只在字符串层面校验域名是防不住的。
func newSafeHTTPClient(timeout time.Duration) *http.Client {
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	transport := &http.Transport{
		Proxy: nil, // 不遵循环境变量里的代理，避免被指向内网
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
			if err != nil {
				return nil, err
			}
			if len(ips) == 0 {
				return nil, fmt.Errorf("域名无法解析: %s", host)
			}
			for _, ip := range ips {
				if isBlockedAddr(ip.IP) {
					return nil, fmt.Errorf("拒绝连接内网/保留地址: %s -> %s", host, ip.IP)
				}
			}
			// 用已校验的地址直连，避免二次解析结果不同（DNS rebinding 窗口）
			return dialer.DialContext(ctx, network, net.JoinHostPort(ips[0].IP.String(), port))
		},
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxRedirects {
				return errors.New("重定向次数过多")
			}
			// 跳转后的目标同样不得是内网地址
			if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
				return errors.New("重定向目标协议不合法")
			}
			return nil
		},
	}
}

// unpackPluginPackageTo 把 gzip+tar 插件包流式解压到 target 目录，返回插件名（包内顶层目录名）。
//
// 为什么流式落盘而不是先解到内存：旧实现把整包解进 map[string][]byte 再写盘，
// 单个插件包里可能有大二进制，全量读入内存与「堆上限 48MB」的极简目标直接冲突
// （原先 256MB 的解压上限足以把面板直接打爆）。
func unpackPluginPackageTo(r io.Reader, target string) (string, error) {
	gr, err := gzip.NewReader(r)
	if err != nil {
		return "", fmt.Errorf("不是有效的 gzip 压缩包: %w", err)
	}
	defer gr.Close()
	tr := tar.NewReader(gr)

	topDir := ""
	total := int64(0)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", err
		}
		// 规整路径，防目录穿越
		clean := path.Clean(filepath.ToSlash(hdr.Name))
		if clean == "." {
			continue
		}
		if clean == ".." || strings.HasPrefix(clean, "../") ||
			strings.HasPrefix(clean, "/") || strings.Contains(clean, ":") {
			return "", fmt.Errorf("非法路径: %s", hdr.Name)
		}
		parts := strings.SplitN(clean, "/", 2)
		if len(parts) < 2 {
			continue // 顶层散文件忽略
		}
		if topDir == "" {
			topDir = parts[0]
		} else if parts[0] != topDir {
			return "", fmt.Errorf("包内存在多个顶层目录")
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			continue
		case tar.TypeReg:
			// 正常文件，继续
		default:
			// 只认普通文件：符号链接、硬链接、设备文件都可能被用来穿透目录或挂载特殊文件
			return "", fmt.Errorf("包内包含不支持的文件类型（%q）: %s", hdr.Typeflag, hdr.Name)
		}
		if hdr.Size > maxRemotePluginSize {
			return "", fmt.Errorf("包内文件 %s 超过单文件上限（%d MB）", parts[1], maxRemotePluginSize>>20)
		}
		dst := filepath.Join(target, filepath.FromSlash(parts[1]))
		if !pathWithin(target, dst) {
			return "", fmt.Errorf("非法路径: %s", hdr.Name)
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return "", err
		}
		f, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			return "", err
		}
		n, copyErr := io.Copy(f, io.LimitReader(tr, maxRemotePluginSize+1))
		if closeErr := f.Close(); copyErr == nil {
			copyErr = closeErr
		}
		if copyErr != nil {
			return "", copyErr
		}
		if n > maxRemotePluginSize {
			return "", fmt.Errorf("包内文件 %s 超过单文件上限（%d MB）", parts[1], maxRemotePluginSize>>20)
		}
		total += n
		if total > maxPluginUnpackBytes {
			return "", fmt.Errorf("插件包解压后总大小超过上限（%d MB）", maxPluginUnpackBytes>>20)
		}
	}
	if topDir == "" {
		return "", fmt.Errorf("包内未找到插件目录")
	}
	if _, err := os.Stat(filepath.Join(target, "manifest.yaml")); err != nil {
		return "", fmt.Errorf("插件目录缺少 manifest.yaml")
	}
	return topDir, nil
}

// pathWithin 判断 child 是否位于 parent 目录之内（防 ../ 穿越）。
func pathWithin(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
