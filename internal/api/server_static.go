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

// Package api 提供面板 REST API 与前端页面路由。
package api

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"net/http"
	"strings"

	"iotapanel/internal/embed"
)

// sha256Hex 计算字符串的 SHA-256 十六进制（会话令牌指纹）。
func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// writeJSON 统一输出 JSON 响应（设置 Content-Type + 状态码）。
func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

// serveFile 从内嵌资源中读取并输出一个前端页面文件。
func (s *Server) serveFile(w http.ResponseWriter, r *http.Request, name string) {
	data, err := fs.ReadFile(embed.Web, "web/"+name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", mimeType(name))
	if strings.HasSuffix(name, ".html") {
		// 页面上有版本号、用户名、插件列表等即时信息；缓存住会让人以为「改了配置没生效」
		w.Header().Set("Cache-Control", "no-store")
	}
	w.Write(data)
}

// mimeType 按扩展名返回 Content-Type（内嵌资源没有系统 MIME 推断）。
func mimeType(name string) string {
	switch {
	case len(name) > 5 && name[len(name)-5:] == ".html":
		return "text/html; charset=utf-8"
	case len(name) > 4 && name[len(name)-4:] == ".css":
		return "text/css; charset=utf-8"
	case len(name) > 3 && name[len(name)-3:] == ".js":
		return "application/javascript; charset=utf-8"
	case len(name) > 5 && name[len(name)-5:] == ".json":
		return "application/json; charset=utf-8"
	case len(name) > 4 && name[len(name)-4:] == ".ico":
		return "image/x-icon"
	default:
		return "application/octet-stream"
	}
}

func (s *Server) handleUI(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.NotFound(w, r)
		return
	}
	configured, _ := s.db.HasAdmin()
	p := r.URL.Path

	// 明文 + 全网卡监听时，首次进主界面或登录页先要求确认一次风险。
	// 只拦这两个页面：向导与 API 不受影响，否则连令牌都填不了。
	if p == "/" || p == "/login" || p == "/login/" {
		if s.needsInsecureAck(r) {
			s.serveInsecureNotice(w, r, p)
			return
		}
	}

	switch p {
	case "/setup", "/setup/":
		if configured {
			http.Redirect(w, r, "/", http.StatusFound)
			return
		}
		s.serveFile(w, r, "setup.html")
	case "/login", "/login/":
		if !configured {
			http.Redirect(w, r, "/setup", http.StatusFound)
			return
		}
		if s.loggedIn(r) {
			http.Redirect(w, r, "/", http.StatusFound)
			return
		}
		s.serveFile(w, r, "login.html")
	case "/":
		if !configured {
			http.Redirect(w, r, "/setup", http.StatusFound)
			return
		}
		if !s.loggedIn(r) {
			http.Redirect(w, r, "/login", http.StatusFound)
			return
		}
		s.serveFile(w, r, "index.html")
	default:
		// 静态资源 /css/app.css 等
		sub, err := fs.Sub(embed.Web, "web")
		if err != nil {
			http.NotFound(w, r)
			return
		}
		http.FileServer(http.FS(sub)).ServeHTTP(w, r)
	}
}
