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

// mcp-agent：MCP 服务器插件（读 + 写）。
// AI 客户端经 HTTP POST /mcp（JSON-RPC 2.0，Authorization: Bearer <token>）连接。
// 工具：
//
//	只读：get_status / list_plugins / get_logs / get_metrics
//	写操作（需面板管理员凭据，见 config.yaml）：plugin_action（start/stop/restart/keepalive）
//	高危（默认关闭）：run_command（config.yaml 设 allow_shell: true 才可用）
package main

import (
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

//go:embed web
var webFS embed.FS

const (
	// configFileName 配置文件名，读写两侧共用，避免出现 "config.yml" 之类的分叉。
	configFileName = "config.yaml"
	// passwordKeyLabel 参与密钥派生：把「这份密钥只用于本配置的密码」写进派生输入，
	// 将来换标签就是换一代密钥，不会和面板其它用途的密钥混用。
	passwordKeyLabel = "mcp-agent-config-v1"
)

func main() {
	home := os.Getenv("PANEL_HOME")
	if home == "" {
		home = "/data/panel"
	}
	dir := filepath.Join(home, "etc", "mcp-agent")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		log.Printf("[mcp-agent] 创建配置目录失败: %v", err)
	}
	token, err := loadToken(dir)
	if err != nil {
		log.Fatalf("[mcp-agent] 生成访问令牌失败: %v", err)
	}
	// 旧版本把面板管理员密码明文写在 config.yaml 里：启动时就地迁移成密文，
	// 不等「用户下次点保存」——手工改过配置的机器可能一年都不会再点那次保存。
	migratePlaintextPassword(home, dir)
	cfg := loadConfig(home, dir)

	pc := &panelClient{addr: cfg.PanelAddr, user: cfg.AdminUser, pass: cfg.AdminPassword, client: &http.Client{Timeout: 10 * time.Second}}

	port := os.Getenv("PLUGIN_PORT")
	if port == "" {
		port = "19006"
	}
	bind := envOr("PLUGIN_BIND", "127.0.0.1")
	mux := newMux(token, home, dir, cfg, pc)
	srv := &http.Server{Addr: bind + ":" + port, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		log.Printf("[mcp-agent] 就绪: %s（侧边栏「MCP Agent」查看连接信息；写操作可用: %v）", srv.Addr, cfg.AdminPassword != "")
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Printf("[mcp-agent] 服务异常: %v", err)
		}
	}()
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	<-sig
	if err := srv.Close(); err != nil {
		log.Printf("[mcp-agent] 关闭 HTTP 服务失败: %v", err)
	}
}

// newMux 组装全部路由，单独抽出来是为了让「哪些端点受回环限制」能被测试直接验证，
// 而不是只能靠读 main() 的注册顺序去猜。
// 分界线：配置页与 /api/config（读、写配置）都回显令牌/凭据，必须过 requireLoopback；
// /mcp 只认 Bearer 令牌，且要被网关之外的 MCP 客户端访问，所以不加回环限制。
func newMux(token, home, dir string, cfg Config, pc *panelClient) *http.ServeMux {
	mux := http.NewServeMux()
	// 必须精确匹配根路径。`GET /` 是前缀通配，会把 /mcp、/foo 等一切 GET 都落到配置页上，
	// 而配置页里有 Bearer 令牌——网关一旦放开 GET（0.3.15 就先放开过），
	// 未授权者 GET 一次 /p/mcp-agent/mcp 就能读走令牌，再用它 POST /mcp 拿到全部工具。
	// {$} 只匹配 "/" 本身，GET /mcp 因此落到方法层的 405，响应体不含任何页面内容。
	mux.HandleFunc("GET /{$}", requireLoopback(pageHandler(token)))
	// /mcp 只注册 POST：MCP Streamable HTTP 的入口就是 POST（JSON-RPC），
	// GET/DELETE 没有任何需要，多注册一个方法就等于多一个可能被路由到页面处理器的入口。
	mux.HandleFunc("POST /mcp", func(w http.ResponseWriter, r *http.Request) { mcpHandler(w, r, token, home, cfg, pc) })

	mux.HandleFunc("GET /api/config", requireLoopback(func(w http.ResponseWriter, r *http.Request) {
		if !checkBearer(r, token) {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "无效令牌"})
			return
		}
		c := readStoredConfig(home, dir)
		// 掩码回显：不返回明文密码，仅返回是否已设置
		writeJSON(w, http.StatusOK, map[string]any{
			"panel_addr": c.PanelAddr, "admin_user": c.AdminUser,
			"admin_password": "", "password_set": c.AdminPassword != "",
			"enable_read": c.EnableRead, "enable_write": c.EnableWrite, "allow_shell": c.AllowShell,
		})
	}))
	// 保存配置同样是敏感操作（能改面板凭据、能打开 allow_shell），必须和读取同级
	mux.HandleFunc("POST /api/config", requireLoopback(func(w http.ResponseWriter, r *http.Request) {
		if !checkBearer(r, token) {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "无效令牌"})
			return
		}
		var c Config
		if err := json.NewDecoder(r.Body).Decode(&c); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式错误"})
			return
		}
		// 空密码 = 保持原值（前端掩码回显，不回传明文），由 saveConfig 内部继承
		if err := saveConfig(home, dir, c); err != nil {
			// 错误串由 saveConfig 保证不含密码明文，落日志与回前端都是同一份安全文案
			log.Printf("[mcp-agent] 保存配置失败: %v", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		log.Printf("[mcp-agent] 配置已保存，重启插件生效")
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	}))
	return mux
}

func loadToken(dir string) (string, error) {
	p := filepath.Join(dir, "token")
	if b, err := os.ReadFile(p); err == nil && len(strings.TrimSpace(string(b))) >= 16 {
		return strings.TrimSpace(string(b)), nil
	}
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("生成访问令牌失败: %w", err)
	}
	tok := hex.EncodeToString(b)
	// 写盘失败必须留痕：否则每次重启都会重新生成令牌，而用户不知道令牌在哪。
	if err := os.WriteFile(p, []byte(tok+"\n"), 0o600); err != nil {
		log.Printf("[mcp-agent] 生成访问令牌失败（%s 不可写）: %v", p, err)
		return tok, nil
	}
	// 只记录路径，不打印令牌值：插件日志可经面板 API 查看（0644），
	// 在这里明文输出等于把 Bearer 令牌二次泄露给任何能看日志的人。
	log.Printf("[mcp-agent] 已生成访问令牌并保存到 %s（令牌值只在「MCP Agent」配置页显示）", p)
	return tok, nil
}

// isLoopbackAddr 判断 HTTP 对端是否为回环地址。
// 配置页与 /api/config 会把令牌/凭据明文回显给请求方，光靠「默认绑定 127.0.0.1」不够：
// 一旦有人把 PLUGIN_BIND 改成 0.0.0.0，同网段任意进程都能读到令牌并直接拿到写操作权限。
// 面板网关是从 127.0.0.1 反向代理过来的，所以正常使用不受影响。
//
// 这里必须 fail closed：解析不出 IP（空串、unix socket、主机名）一律按非本机处理。
// 也不要把这段简化成 strings.HasPrefix(remoteAddr, "127.0.0.1")：
// 网关转发时对端可能写成 [::ffff:127.0.0.1]:port 或 [::1]:port（IPv4-mapped IPv6 / IPv6 回环），
// 前缀判断会把这两种合法的本机请求误杀；而 "127.0.0.1.example.com" 这类写法反而会被放过。
func isLoopbackAddr(remoteAddr string) bool {
	host := remoteAddr
	if h, _, err := net.SplitHostPort(remoteAddr); err == nil {
		host = h
	}
	host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	// IPv6 链路本地地址带 zone（fe80::1%eth0），ParseIP 不认 zone，先剥掉再判
	if i := strings.LastIndex(host, "%"); i >= 0 {
		host = host[:i]
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// requireLoopback 把「只允许本机对端」包成中间件，供配置页与 /api/config 共用。
// 单独一层是为了让新加的端点不会再漏掉校验：只要注册时套上它，读写都会被挡住；
// 同时把 403 的文案/日志集中在一处，避免两个 handler 各写一套。
func requireLoopback(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !isLoopbackAddr(r.RemoteAddr) {
			// 拒绝原因进日志：这类请求通常意味着 PLUGIN_BIND 被改成了对外地址
			log.Printf("[mcp-agent] 拒绝非本机访问 %s %s（对端 %s）", r.Method, r.URL.Path, r.RemoteAddr)
			w.Header().Set("Cache-Control", "no-store")
			http.Error(w, "仅允许本机访问（面板通过本机回环代理访问）", http.StatusForbidden)
			return
		}
		next(w, r)
	}
}

func pageHandler(token string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		data, err := webFS.ReadFile("web/index.html")
		if err != nil {
			http.Error(w, "页面缺失", http.StatusInternalServerError)
			return
		}
		// 页面里只有 __TOKEN__ 一个占位符，且只出现在文本节点中（由 JS 读 textContent），
		// 因此任何一个字符都无法跳出 HTML 上下文。即便如此仍做 HTML 转义：
		// 令牌当前是 hex，但 token 文件允许手工填写，不能假设它永远安全。
		// 注意：不要把这个值拼进 <script> 的字符串字面量里——HTML 转义对脚本上下文无效。
		out := strings.ReplaceAll(string(data), "__TOKEN__", html.EscapeString(token))
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		// 页面内含访问令牌，禁止任何中间层缓存
		w.Header().Set("Cache-Control", "no-store")
		w.Write([]byte(out))
	}
}

// ---- 面板 API 客户端（写操作）----

// ---- MCP ----

// checkBearer 恒定时间比较 Authorization: Bearer <token>。
func checkBearer(r *http.Request, token string) bool {
	want := []byte("Bearer " + token)
	got := []byte(r.Header.Get("Authorization"))
	return len(want) == len(got) && subtle.ConstantTimeCompare(want, got) == 1
}

func mcpHandler(w http.ResponseWriter, r *http.Request, token, home string, cfg Config, pc *panelClient) {
	if !checkBearer(r, token) {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"jsonrpc": "2.0", "error": map[string]any{"code": -32001, "message": "无效的访问令牌"}})
		return
	}
	var req struct {
		ID     any            `json:"id"`
		Method string         `json:"method"`
		Params map[string]any `json:"params"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"jsonrpc": "2.0", "error": map[string]any{"code": -32700, "message": "解析失败"}})
		return
	}
	resp := map[string]any{"jsonrpc": "2.0"}
	switch req.Method {
	case "initialize":
		resp["result"] = map[string]any{"protocolVersion": "2024-11-05", "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]any{"name": "iotapanel-mcp", "version": "0.1.1"}}
	case "notifications/initialized", "notifications/cancelled", "shutdown":
		if req.ID == nil {
			return
		}
		resp["result"] = map[string]any{}
	case "ping":
		resp["result"] = map[string]any{}
	case "tools/list":
		resp["result"] = map[string]any{"tools": toolDefs()}
	case "tools/call":
		name, _ := req.Params["name"].(string)
		args, _ := req.Params["arguments"].(map[string]any)
		text, err := callTool(name, args, home, cfg, pc)
		if err != nil {
			// 完整错误（含绝对路径）只留在插件日志里；回给 MCP 客户端的错误串必须裁掉 PANEL_HOME
			log.Printf("[mcp-agent] 工具 %s 调用失败: %v", name, err)
			resp["error"] = map[string]any{"code": -32602, "message": trimHomePath(home, err.Error())}
		} else {
			resp["result"] = map[string]any{"content": []map[string]any{{"type": "text", "text": text}}, "isError": false}
		}
	default:
		resp["error"] = map[string]any{"code": -32601, "message": "未知方法: " + req.Method}
	}
	if req.ID != nil {
		resp["id"] = req.ID
		writeJSON(w, http.StatusOK, resp)
	}
}

const (
	// commandTimeout 单条外部命令的硬超时：卡死（等待 stdin、死锁）的命令不能把插件一起拖住。
	commandTimeout = 30 * time.Second
	// maxCommandOutput 单次捕获上限（1MB）：刷屏命令（yes、cat 大文件）不能吃满插件内存。
	maxCommandOutput = 1 << 20
	// maxLogTailBytes 读日志尾部时的单次上限（512KB）。
	// 线上 panel.log 涨到 GB 级很常见，整文件 ReadFile 会让插件内存瞬间翻几倍并被打爆；
	// 而 get_logs 只需要末尾几十行，所以从文件尾定长读取即可。
	maxLogTailBytes = 512 << 10
)

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if remain := b.max - b.buf.Len(); remain > 0 {
		if len(p) > remain {
			b.buf.Write(p[:remain])
			b.truncated = true
		} else {
			b.buf.Write(p)
		}
	} else if len(p) > 0 {
		b.truncated = true
	}
	return len(p), nil
}
