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

// HTTPS 网关插件：在面板前面终结 TLS（自签 / 已有证书 / Let's Encrypt ACME），
// 把流量反代回面板的 HTTP 端口，让面板无需内置 TLS 即可获得 HTTPS 访问。
//
// 通过面板侧边栏「HTTPS 网关」菜单进入配置页（插件端口 /p/https-front/），
// 保存配置后插件自动重启生效；TLS 启动失败时进程保持存活，方便改配置。
//
// 使用前提（写入 <安装目录>/etc/.env）：
//
//	LISTEN_ADDR=127.0.0.1:8787   # 面板只监听本机，本插件作为唯一对外入口
//	PANEL_TRUST_PROXY=1          # 信任本插件的 X-Forwarded-*（Secure cookie/HSTS/CSRF）
//
// 配置：<安装目录>/etc/https-front/config.yaml（配置页保存后由插件自动写回）
// 参考实现：Caddy / golang.org/x/crypto/acme/autocert 的 ACME 处理方式。
package main

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// readPanelEnv 读取面板 etc/.env 的键值（供状态页展示监听/信任配置）。
func readPanelEnv(home string) map[string]string {
	out := map[string]string{}
	data, err := os.ReadFile(filepath.Join(home, "etc", ".env"))
	if err != nil {
		return out
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if k, v, ok := strings.Cut(line, "="); ok {
			out[strings.TrimSpace(k)] = strings.Trim(strings.TrimSpace(v), `"'`)
		}
	}
	return out
}

// setPanelEnv 更新面板 etc/.env 中的键，保留其他行与注释；文件不存在则创建。
func setPanelEnv(home string, kv map[string]string) error {
	path := filepath.Join(home, "etc", ".env")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	var out []string
	updated := map[string]bool{}
	if data, err := os.ReadFile(path); err == nil {
		for _, ln := range strings.Split(string(data), "\n") {
			key := ""
			trimmed := strings.TrimSpace(ln)
			if !strings.HasPrefix(trimmed, "#") {
				if k, _, ok := strings.Cut(trimmed, "="); ok {
					key = strings.TrimSpace(k)
				}
			}
			if v, ok := kv[key]; ok {
				out = append(out, key+"="+v)
				updated[key] = true
				continue
			}
			out = append(out, ln)
		}
	}
	for k, v := range kv {
		if !updated[k] {
			out = append(out, k+"="+v)
		}
	}
	return os.WriteFile(path, []byte(strings.Join(out, "\n")+"\n"), 0o600)
}

// panelExposed 探测面板是否在非回环网卡上可达（HTTP 对外暴露）。
// 逐个尝试连接本机非回环 IPv4 地址上的面板端口，任一成功即判定暴露。
func panelExposed(panelAddr string) bool {
	_, port, err := net.SplitHostPort(panelAddr)
	if err != nil || port == "" {
		return false
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return false
	}
	for _, a := range addrs {
		ipn, ok := a.(*net.IPNet)
		if !ok {
			continue
		}
		ip := ipn.IP.To4()
		if ip == nil || ip.IsLoopback() {
			continue
		}
		conn, err := net.DialTimeout("tcp", net.JoinHostPort(ip.String(), port), 500*time.Millisecond)
		if err == nil {
			conn.Close()
			return true
		}
	}
	return false
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

// newDiagnosticID 生成可 grep 的短诊断编号：前缀是秒级时间戳（方便按时间定位日志），
// 后缀是随机字节（同一秒内的并发 502 不会撞号，否则编号就失去了唯一定位能力）。
func newDiagnosticID() string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		// 随机源不可用时退化为纳秒时间戳：宁可编号变长，也要保证能和日志对上
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return time.Now().Format("20060102150405") + "-" + fmt.Sprintf("%x", b[:])
}

// absPathRe 匹配「出现的绝对路径」：Unix 以 / 开头，Windows 以盘符开头。
// 前面的边界字符组是刻意的：不要求边界的话，https://host/path 这类 URL 里的
// //host/path 会被当成路径裁掉，反而毁掉 ACME 报错里的有效信息。
// 边界字符里故意不含 ":"，否则 "https://…" 的 "://" 会被当路径起点。
var absPathRe = regexp.MustCompile(`(^|[\s"'=(（\[<])((?:[A-Za-z]:)?[\\/][^\s"'()\[\]<>]*)`)

// redactPaths 把文案里的绝对路径裁成「相对插件目录 / 文件名」的形态：
//
//	open /data/panel/etc/https-front/cert.pem: ...  → open cert.pem: ...
//	open /etc/letsencrypt/live/x/fullchain.pem: ... → open fullchain.pem: ...
//
// 为什么需要它：tls_error 与配置 API 的错误会显示在浏览器上，面板安装目录、
// certbot 的 live 目录布局都属于不必要的暴露面；排障看日志即可，那里保留完整路径。
// 已知局限：路径按空白断词，安装目录名里含空格时只会裁掉空格前的部分（日志仍完整）。
func redactPaths(msg, home, dir string) string {
	if msg == "" {
		return ""
	}
	return absPathRe.ReplaceAllStringFunc(msg, func(m string) string {
		prefix, path := splitPathPrefix(m)
		core, tail := splitTrailingPunct(path)
		return prefix + displayPath(core, home, dir) + tail
	})
}

// splitPathPrefix 把正则里的边界字符与路径本体分开（^ 分支命中时没有边界字符）。
func splitPathPrefix(m string) (prefix, path string) {
	switch {
	case m == "":
		return "", ""
	case m[0] == '/' || m[0] == '\\':
		return "", m
	case len(m) >= 3 && m[1] == ':' && (m[2] == '/' || m[2] == '\\'):
		return "", m // 盘符路径：没有边界字符
	default:
		return m[:1], m[1:]
	}
}

// splitTrailingPunct 剥掉路径末尾粘着的标点（错误串常见 "…/cert.pem:"），
// 否则冒号会被当成文件名的一部分，裁出来的名字就没法看了。
func splitTrailingPunct(p string) (core, tail string) {
	i := len(p)
	for i > 0 && strings.ContainsRune(`:,;)]}`, rune(p[i-1])) {
		i--
	}
	return p[:i], p[i:]
}

// displayPath 把绝对路径变成对外可展示的形态：
// 插件目录内 → 相对插件目录（cert.pem）；面板目录内 → 相对面板目录（etc/.env）；
// 其余 → 只留文件名。
func displayPath(p, home, dir string) string {
	for _, root := range []string{dir, home} {
		if root == "" {
			continue
		}
		// Rel 会做 Clean 与分隔符归一化，Windows/Linux 两种写法都能处理
		rel, err := filepath.Rel(root, p)
		if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		return rel
	}
	return filepath.Base(p)
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
