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
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"gopkg.in/yaml.v3"
)

//go:embed web
var webFS embed.FS

type Manifest struct {
	Name    string `yaml:"name"`
	Title   string `yaml:"title"`
	Version string `yaml:"version"`
}

// Config 插件配置（运行期形态；磁盘形态见 fileConfig）。
//
// AdminPassword 是解密后的内存值：yaml 标签故意写成 "-"，
// 这样即使将来有人误用 yaml.Marshal(cfg) 也绝不会把明文密码写进任何文件。
type Config struct {
	PanelAddr     string `yaml:"-" json:"panel_addr"`     // 面板地址（写操作调用其 API）
	AdminUser     string `yaml:"-" json:"admin_user"`     // 面板管理员用户名
	AdminPassword string `yaml:"-" json:"admin_password"` // 面板管理员密码（仅内存持有，落盘走 admin_password_enc）
	AllowShell    bool   `yaml:"-" json:"allow_shell"`    // 是否开放 run_command（高危，默认关）
	EnableRead    bool   `yaml:"-" json:"enable_read"`    // 只读工具开关（默认开）
	EnableWrite   bool   `yaml:"-" json:"enable_write"`   // 写操作 plugin_action 开关（默认开）
}

// fileConfig 是 config.yaml 的磁盘形态。
// 之所以和 Config 分开：明文密码字段必须在「读」时兼容旧版本、在「写」时永远不产出，
// 同一个结构体做不到只读不写，分开后 admin_password 只能被 Unmarshal 填进来。
type fileConfig struct {
	PanelAddr        string `yaml:"panel_addr"`
	AdminUser        string `yaml:"admin_user"`
	AdminPassword    string `yaml:"admin_password,omitempty"`     // 旧字段：只读，写出时永远为空
	AdminPasswordEnc string `yaml:"admin_password_enc,omitempty"` // base64(nonce||密文+tag)，AES-256-GCM
	AllowShell       bool   `yaml:"allow_shell"`
	EnableRead       bool   `yaml:"enable_read"`
	EnableWrite      bool   `yaml:"enable_write"`
}

const defaultConfig = `# mcp-agent 配置（写操作需要面板管理员凭据）
panel_addr: 127.0.0.1:8787
admin_user: admin
# 管理员密码：插件保存时自动改用下面这条加密字段（密钥来自 $PANEL_HOME/etc/.env 的 JWT_SECRET）。
# 手写明文 admin_password 仍被接受，但插件启动或下次保存配置时会立即加密迁移并删掉明文。
admin_password: ""
enable_read: true
enable_write: true
# 高危：设为 true 后开放 run_command（AI 可直接执行 shell 命令）
allow_shell: false
`

const (
	// configFileName 配置文件名，读写两侧共用，避免出现 "config.yml" 之类的分叉。
	configFileName = "config.yaml"
	// passwordKeyLabel 参与密钥派生：把「这份密钥只用于本配置的密码」写进派生输入，
	// 将来换标签就是换一代密钥，不会和面板其它用途的密钥混用。
	passwordKeyLabel = "mcp-agent-config-v1"
)

// errNoJWTSecret 表示无法加密管理员密码。
// 文案里刻意不带任何密码内容：它既会回给配置页，也会写进插件日志。
var errNoJWTSecret = errors.New("读不到面板 JWT_SECRET（$PANEL_HOME/etc/.env），已拒绝以明文保存管理员密码；请先启动一次面板生成该文件，或先在配置里清空管理员密码")

func main() {
	home := os.Getenv("PANEL_HOME")
	if home == "" {
		home = "/data/panel"
	}
	dir := filepath.Join(home, "etc", "mcp-agent")
	os.MkdirAll(dir, 0o755)
	token := loadToken(dir)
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
	_ = srv.Close()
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

func loadToken(dir string) string {
	p := filepath.Join(dir, "token")
	if b, err := os.ReadFile(p); err == nil && len(strings.TrimSpace(string(b))) >= 16 {
		return strings.TrimSpace(string(b))
	}
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	tok := hex.EncodeToString(b)
	// 写盘失败必须留痕：否则每次重启都会重新生成令牌，而用户不知道令牌在哪。
	if err := os.WriteFile(p, []byte(tok+"\n"), 0o600); err != nil {
		log.Printf("[mcp-agent] 生成访问令牌失败（%s 不可写）: %v", p, err)
		return tok
	}
	// 只记录路径，不打印令牌值：插件日志可经面板 API 查看（0644），
	// 在这里明文输出等于把 Bearer 令牌二次泄露给任何能看日志的人。
	log.Printf("[mcp-agent] 已生成访问令牌并保存到 %s（令牌值只在「MCP Agent」配置页显示）", p)
	return tok
}

func loadConfig(home, dir string) Config {
	p := filepath.Join(dir, configFileName)
	raw, err := os.ReadFile(p)
	if err != nil {
		_ = os.WriteFile(p, []byte(defaultConfig), 0o600)
		_ = os.Chmod(p, 0o600) // 文件已存在时 WriteFile 不改权限，旧版本可能留下过宽权限
		raw = []byte(defaultConfig)
		log.Printf("[mcp-agent] 已生成默认配置: %s（填 admin_password 启用写操作）", p)
	}
	var fc fileConfig
	_ = yaml.Unmarshal(raw, &fc)
	cfg := configFromFile(home, fc)
	// 兼容旧配置：文件里没有开关字段时默认开启（避免升级后工具全关）
	if !bytes.Contains(raw, []byte("enable_read")) {
		cfg.EnableRead = true
	}
	if !bytes.Contains(raw, []byte("enable_write")) {
		cfg.EnableWrite = true
	}
	return cfg
}

// readStoredConfig 供 GET /api/config 回显使用：绝不创建/改写文件（读接口不该有副作用），
// 也不因文件损坏而报错——回显不到就等于「还没配置」，页面会提示去填写。
func readStoredConfig(home, dir string) Config {
	fc, err := readFileConfig(filepath.Join(dir, configFileName))
	if err != nil {
		return Config{}
	}
	return configFromFile(home, fc)
}

// readFileConfig 读取 config.yaml 的磁盘形态；文件不存在时返回零值而不是错误。
func readFileConfig(path string) (fileConfig, error) {
	var fc fileConfig
	b, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fc, nil
		}
		return fc, err
	}
	if err := yaml.Unmarshal(b, &fc); err != nil {
		return fileConfig{}, err
	}
	return fc, nil
}

// configFromFile 把磁盘形态解成运行期配置，并在这里完成「密文优先、旧明文兼容」。
// 解密失败绝不能静默变成空密码：那会让用户以为凭据已配好，实际写操作永远 401，
// 而日志里又什么都不说。所以每种失败都留一条可诊断的痕（但不含任何密码内容）。
func configFromFile(home string, fc fileConfig) Config {
	cfg := Config{
		PanelAddr:   fc.PanelAddr,
		AdminUser:   fc.AdminUser,
		AllowShell:  fc.AllowShell,
		EnableRead:  fc.EnableRead,
		EnableWrite: fc.EnableWrite,
	}
	if cfg.PanelAddr == "" {
		cfg.PanelAddr = "127.0.0.1:8787"
	}
	switch {
	case fc.AdminPasswordEnc != "":
		secret := panelJWTSecret(home)
		if secret == "" {
			log.Printf("[mcp-agent] 管理员密码是加密存储，但读不到 JWT_SECRET（%s）：写操作不可用（不会退回明文）", panelEnvPath(home))
			return cfg
		}
		pw, err := decryptAdminPassword(secret, fc.AdminPasswordEnc)
		if err != nil {
			log.Printf("[mcp-agent] 管理员密码解密失败: %v；请在配置页重新保存密码", err)
			return cfg
		}
		cfg.AdminPassword = pw
	case fc.AdminPassword != "":
		cfg.AdminPassword = fc.AdminPassword
		log.Printf("[mcp-agent] config.yaml 里是旧格式明文管理员密码，下次保存配置（或下次启动）时会自动加密迁移")
	}
	return cfg
}

// saveConfig 把运行期配置写回 config.yaml：明文密码字段永远不会被写出。
// 返回的 error 保证不含密码明文（它既进日志也回给配置页）。
func saveConfig(home, dir string, c Config) error {
	p := filepath.Join(dir, configFileName)
	old, err := readFileConfig(p)
	if err != nil {
		// 现有文件解析不了时拒绝覆盖：整份重写会把用户手写的字段（很可能包括密码）一起抹掉
		return fmt.Errorf("现有配置文件无法解析，已拒绝覆盖（请先修好 %s）: %w", configFileName, err)
	}
	out := fileConfig{
		PanelAddr:   c.PanelAddr,
		AdminUser:   c.AdminUser,
		AllowShell:  c.AllowShell,
		EnableRead:  c.EnableRead,
		EnableWrite: c.EnableWrite,
	}
	switch {
	case c.AdminPassword != "":
		enc, err := encryptAdminPassword(panelJWTSecret(home), c.AdminPassword)
		if err != nil {
			return err
		}
		out.AdminPasswordEnc = enc
	case old.AdminPasswordEnc != "":
		// 页面拿不到明文（掩码回显），空密码表示「保持不变」：原样继承密文，
		// 不重新加密——每次 nonce 都不同，无谓的重加密只会让 diff 变噪音。
		out.AdminPasswordEnc = old.AdminPasswordEnc
	case old.AdminPassword != "":
		// 旧格式明文：借这次保存完成迁移；没有密钥就拒绝，绝不把明文再写一遍
		enc, err := encryptAdminPassword(panelJWTSecret(home), old.AdminPassword)
		if err != nil {
			return err
		}
		out.AdminPasswordEnc = enc
		log.Printf("[mcp-agent] 已将旧格式明文管理员密码迁移为密文（config.yaml 不再含 admin_password）")
	}
	data, err := yaml.Marshal(&out)
	if err != nil {
		return fmt.Errorf("序列化配置失败: %w", err)
	}
	if err := os.WriteFile(p, data, 0o600); err != nil {
		return fmt.Errorf("写入失败: %w", err)
	}
	_ = os.Chmod(p, 0o600) // 老文件可能是 0644：WriteFile 不会收紧已存在文件的权限
	return nil
}

// migratePlaintextPassword 启动时把旧版本留下的明文管理员密码就地加密。
// 迁移失败（例如缺 JWT_SECRET）只告警不删除：删掉等于把写操作凭据弄丢，
// 而留着的明文风险已远小于「用户以为配好了实际全废」。
func migratePlaintextPassword(home, dir string) {
	p := filepath.Join(dir, configFileName)
	fc, err := readFileConfig(p)
	if err != nil || fc.AdminPassword == "" {
		return
	}
	enc, err := encryptAdminPassword(panelJWTSecret(home), fc.AdminPassword)
	if err != nil {
		log.Printf("[mcp-agent] 明文管理员密码暂未迁移（%v）：明文仍留在 %s 里，请尽快处理", err, configFileName)
		return
	}
	fc.AdminPasswordEnc = enc
	fc.AdminPassword = "" // omitempty：字段值为空，写盘后这一行就消失了
	data, err := yaml.Marshal(&fc)
	if err != nil {
		log.Printf("[mcp-agent] 明文管理员密码迁移失败（序列化）: %v", err)
		return
	}
	if err := os.WriteFile(p, data, 0o600); err != nil {
		log.Printf("[mcp-agent] 明文管理员密码迁移失败（写入）: %v", err)
		return
	}
	_ = os.Chmod(p, 0o600)
	log.Printf("[mcp-agent] 已把 config.yaml 里的明文管理员密码迁移为 admin_password_enc（AES-256-GCM），明文已从磁盘移除")
}

// panelEnvPath 集中面板环境文件路径，避免各处各写一份（错一个目录就静默读不到 JWT_SECRET）。
func panelEnvPath(home string) string {
	return filepath.Join(home, "etc", ".env")
}

// panelJWTSecret 读取面板 .env 里的 JWT_SECRET（与面板核心同一份密钥来源）。
func panelJWTSecret(home string) string {
	return readEnv(panelEnvPath(home))["JWT_SECRET"]
}

// deriveConfigKey 由 JWT_SECRET 派生 AES-256 密钥。
// 必须走哈希而不是截断/补齐：JWT_SECRET 长度由面板决定（当前是 64 字符 hex），
// 直接切片会得到长度不足或含结构弱点的密钥；SHA-256 让任意长度输入都得到 32 字节。
// 前缀标签是域分离：同一个 JWT_SECRET 在别处派生的密钥不会与本配置通用。
func deriveConfigKey(jwtSecret string) []byte {
	sum := sha256.Sum256([]byte(passwordKeyLabel + jwtSecret))
	return sum[:]
}

// encryptAdminPassword 加密管理员密码：AES-256-GCM，输出 base64(nonce||密文+tag)。
// nonce 每次随机并随密文一起存：同一密码两次保存的密文不同，避免「密文相同=密码没变」这种观察。
func encryptAdminPassword(jwtSecret, plain string) (string, error) {
	if jwtSecret == "" {
		return "", errNoJWTSecret
	}
	block, err := aes.NewCipher(deriveConfigKey(jwtSecret))
	if err != nil {
		return "", fmt.Errorf("初始化加密算法失败: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", fmt.Errorf("初始化 GCM 失败: %w", err)
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		// nonce 复用会直接毁掉 GCM 的安全性，随机数取不到就只能失败
		return "", fmt.Errorf("生成随机 nonce 失败: %w", err)
	}
	sealed := gcm.Seal(nonce, nonce, []byte(plain), nil)
	return base64.StdEncoding.EncodeToString(sealed), nil
}

// decryptAdminPassword 解开 encryptAdminPassword 的结果。
// 错误串只说明「哪一步不对」，绝不带密文或明文内容：它最终会进日志，而日志可被面板 API 读走。
func decryptAdminPassword(jwtSecret, encoded string) (string, error) {
	if jwtSecret == "" {
		return "", errNoJWTSecret
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encoded))
	if err != nil {
		return "", errors.New("密文不是合法的 base64（配置可能被手工改坏）")
	}
	block, err := aes.NewCipher(deriveConfigKey(jwtSecret))
	if err != nil {
		return "", fmt.Errorf("初始化加密算法失败: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", fmt.Errorf("初始化 GCM 失败: %w", err)
	}
	if len(raw) < gcm.NonceSize()+gcm.Overhead() {
		return "", errors.New("密文长度不足（配置可能被截断）")
	}
	nonce, ct := raw[:gcm.NonceSize()], raw[gcm.NonceSize():]
	plain, err := gcm.Open(nil, nonce, ct, nil)
	if err != nil {
		return "", errors.New("解密失败（JWT_SECRET 可能已更换，或配置被篡改）")
	}
	return string(plain), nil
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

type panelClient struct {
	addr, user, pass string
	client           *http.Client

	// cookie 是面板会话，会被并发的 MCP 请求同时读写：不加锁在 -race 下直接报竞态，
	// 更实际的问题是并发重登互相覆盖，刚拿到的会话立刻被另一路作废。
	// addr/user/pass 只在启动时赋值，之后只读，所以不纳入锁。
	mu     sync.Mutex
	cookie string
}

// session 返回可用的面板会话 cookie。
// stale 是调用方手上的旧 cookie（通常来自 401）：若此时 cookie 已被别人换掉，直接复用，
// 避免 20 个并发请求打出 20 次登录。整段持锁意味着同一时刻只有一个 goroutine 真正登录，
// 其余在这里等待并复用它的结果。
func (p *panelClient) session(stale string) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cookie != "" && p.cookie != stale {
		return p.cookie, nil
	}
	if p.pass == "" {
		// 没配凭据时保持旧行为：不带 cookie 匿名调用，由面板自己回 401
		return p.cookie, nil
	}
	if err := p.loginLocked(); err != nil {
		return "", err
	}
	return p.cookie, nil
}

// loginLocked 真正发起登录；调用方必须已持有 p.mu。
func (p *panelClient) loginLocked() error {
	body, _ := json.Marshal(map[string]any{"username": p.user, "password": p.pass, "api": true})
	resp, err := p.client.Post("http://"+p.addr+"/api/login", "application/json", bytes.NewReader(body))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("面板登录失败 HTTP %d（检查 admin_user/admin_password）", resp.StatusCode)
	}
	p.cookie = ""
	for _, c := range resp.Cookies() {
		if c.Name == "mp_session" {
			p.cookie = c.Value
		}
	}
	if p.cookie == "" {
		return fmt.Errorf("面板未返回会话 cookie")
	}
	return nil
}

// api 调用面板 API；401 时自动重新登录重试一次。
func (p *panelClient) api(method, path, body string) (int, []byte, error) {
	do := func(cookie string) (int, []byte, error) {
		var rd io.Reader
		if body != "" {
			rd = strings.NewReader(body)
		}
		req, err := http.NewRequest(method, "http://"+p.addr+path, rd)
		if err != nil {
			return 0, nil, err
		}
		if cookie != "" {
			req.Header.Set("Cookie", "mp_session="+cookie)
		}
		resp, err := p.client.Do(req)
		if err != nil {
			return 0, nil, err
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, b, nil
	}
	cookie, _ := p.session("")
	code, b, err := do(cookie)
	if err == nil && code == http.StatusUnauthorized && p.pass != "" {
		// 把用过的 cookie 作为 stale 传进去：别的 goroutine 已经换过就直接复用，不再登录
		if fresh, lerr := p.session(cookie); lerr == nil {
			return do(fresh)
		}
	}
	return code, b, err
}

// ---- MCP ----

func toolDefs() []map[string]any {
	return []map[string]any{
		{"name": "get_status", "description": "面板总体状态：管理员、插件数、运行中插件、监听配置", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{}}},
		{"name": "list_plugins", "description": "列出已安装插件（名称/标题/版本/是否运行）", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{}}},
		{"name": "get_logs", "description": "读取面板核心日志末尾（lines 默认 80）", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"lines": map[string]any{"type": "number"}}}},
		{"name": "get_metrics", "description": "系统资源：CPU 负载、内存、磁盘、进程数", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{}}},
		{"name": "plugin_action", "description": "控制插件进程：action=start|stop|restart|keepalive，keepalive 需 enabled 布尔", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"plugin": map[string]any{"type": "string"}, "action": map[string]any{"type": "string", "enum": []string{"start", "stop", "restart", "keepalive"}}, "enabled": map[string]any{"type": "boolean"}}}},
		{"name": "run_command", "description": "执行 shell 命令（需 config.yaml 设 allow_shell: true；高危）", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"command": map[string]any{"type": "string"}}}},
	}
}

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
		resp["result"] = map[string]any{"protocolVersion": "2024-11-05", "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]any{"name": "iotapanel-mcp", "version": "0.2.0"}}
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

func callTool(name string, args map[string]any, home string, cfg Config, pc *panelClient) (string, error) {
	readTools := map[string]bool{"get_status": true, "list_plugins": true, "get_logs": true, "get_metrics": true}
	if readTools[name] && !cfg.EnableRead {
		return "", fmt.Errorf("只读工具已关闭（可在配置页开启）")
	}
	if name == "plugin_action" && !cfg.EnableWrite {
		return "", fmt.Errorf("写操作已关闭（可在配置页开启）")
	}
	switch name {
	case "get_status":
		// 面板数据文件属于内部实现细节，这里只做「尽力读取 + 明确告警」：
		// 解析失败时绝不能静默返回 0，否则运维会把「文件损坏」误判成「没有用户/插件」。
		var warns []string
		users, plugins, err := countPanelData(filepath.Join(home, "data", "panel.json"))
		if err != nil {
			// 包装后的 os 错误里带着绝对路径，落进 warns 就会被回给 MCP 客户端
			warns = append(warns, "panel.json: "+trimHomePath(home, err.Error()))
		}
		running, err := countRunning(filepath.Join(home, "etc", "port-map.json"))
		if err != nil {
			warns = append(warns, "port-map.json: "+trimHomePath(home, err.Error()))
		}
		env := readEnv(filepath.Join(home, "etc", ".env"))
		out := fmt.Sprintf("panel_home=%s\nlisten_addr=%s\nadmin_created=%v\nplugins_installed=%d\nplugins_running=%d\ntrust_proxy=%s",
			home, env["LISTEN_ADDR"], users > 0, plugins, running, env["PANEL_TRUST_PROXY"])
		if len(warns) > 0 {
			out += "\n\n[warn] 以下数据读取失败，上面的计数可能为 0 或偏小：\n- " + strings.Join(warns, "\n- ")
		}
		return out, nil
	case "list_plugins":
		entries, err := os.ReadDir(filepath.Join(home, "plugins"))
		if err != nil {
			return "", fmt.Errorf("读取插件目录失败: %s", trimHomePath(home, err.Error()))
		}
		pm, pmErr := readPortMap(filepath.Join(home, "etc", "port-map.json"))
		var out []string
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			mf := Manifest{}
			if b, err := os.ReadFile(filepath.Join(home, "plugins", e.Name(), "manifest.yaml")); err == nil {
				_ = yaml.Unmarshal(b, &mf)
			}
			_, running := pm[e.Name()]
			out = append(out, fmt.Sprintf("- %s (%s v%s) running=%v", e.Name(), mf.Title, mf.Version, running))
		}
		sort.Strings(out)
		if pmErr != nil {
			// running 全部是 false 时最容易被误读成「插件都没跑」，必须点明原因
			out = append([]string{"# 警告: port-map.json 读取失败（" + trimHomePath(home, pmErr.Error()) + "），下面的 running 状态不可信"}, out...)
		}
		return strings.Join(out, "\n"), nil
	case "get_logs":
		lines := 80
		if n, ok := args["lines"].(float64); ok && n > 0 {
			lines = int(n)
		}
		return readLogTail(filepath.Join(home, "logs", "panel.log"), lines)
	case "get_metrics":
		// 采集脚本按平台区分：Unix 的 uptime/free/df 在 Windows 上不存在，
		// 用 cmd 跑只会拿到一堆 "不是内部或外部命令"。
		text, err := runMetrics()
		if err != nil {
			return text, err
		}
		return text, nil
	case "plugin_action":
		if cfg.AdminPassword == "" {
			return "", fmt.Errorf("写操作未启用：请先在 %s 填写 admin_password", trimHomePath(home, filepath.Join(home, "etc", "mcp-agent", "config.yaml")))
		}
		plugin, _ := args["plugin"].(string)
		action, _ := args["action"].(string)
		if plugin == "" {
			return "", fmt.Errorf("缺少 plugin")
		}
		var body string
		switch action {
		case "start", "stop", "restart":
		case "keepalive":
			enabled, _ := args["enabled"].(bool)
			b, _ := json.Marshal(map[string]any{"enabled": enabled})
			body = string(b)
		default:
			return "", fmt.Errorf("action 需为 start/stop/restart/keepalive")
		}
		code, b, err := pc.api("POST", "/api/plugins/"+url.PathEscape(plugin)+"/"+action, body)
		if err != nil {
			return "", err
		}
		if code != http.StatusOK {
			return "", fmt.Errorf("面板返回 HTTP %d: %s", code, strings.TrimSpace(string(b)))
		}
		return strings.TrimSpace(string(b)), nil
	case "run_command":
		if !cfg.AllowShell {
			return "", fmt.Errorf("run_command 未启用：config.yaml 设 allow_shell: true（高危操作请谨慎）")
		}
		cmd, _ := args["command"].(string)
		if cmd == "" {
			return "", fmt.Errorf("缺少 command")
		}
		text, err := runShell(cmd)
		if err != nil {
			if text != "" && !strings.HasSuffix(text, "\n") {
				text += "\n"
			}
			text += fmt.Sprintf("[exit %v]", err)
		}
		return text, nil
	}
	return "", fmt.Errorf("未知工具: %s", name)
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

// readLogTail 返回日志文件最后 want 行，最多只读文件尾部 maxLogTailBytes 字节。
// 不能整文件读：panel.log 会长期追加到 GB 级，os.ReadFile 一次性分配整个文件大小的内存，
// 插件（本来就跑在面板里）会被直接 OOM 掉，而且我们只取末尾几十行，读全量纯属浪费。
// 文件不存在属于正常状态（刚装好还没写过日志），返回说明文字而不是内部错误。
func readLogTail(path string, want int) (string, error) {
	if want <= 0 {
		want = 80
	}
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "日志文件尚不存在：" + filepath.Base(path) + "（面板还没有写入过日志）", nil
		}
		return "", err
	}
	defer f.Close()

	st, err := f.Stat()
	if err != nil {
		return "", err
	}
	size := st.Size()
	if size == 0 {
		return "日志文件为空：" + filepath.Base(path) + "（面板还没有写入过日志）", nil
	}
	readLen := size
	fromTail := false
	if readLen > maxLogTailBytes {
		readLen = maxLogTailBytes
		// 相对文件尾做负偏移，避免知道整个文件有多大就得先读前面
		if _, err := f.Seek(-readLen, io.SeekEnd); err != nil {
			return "", err
		}
		fromTail = true
	}
	buf := make([]byte, readLen)
	// io.ReadFull：Stat 与 Read 之间日志可能被截断/轮转，短读按已有内容处理即可
	if _, err := io.ReadFull(f, buf); err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return "", err
	}
	all := strings.Split(strings.TrimRight(string(buf), "\n"), "\n")
	// 从文件中间起读时，第一行是被截断的残行，丢掉它，免得回一份半截日志
	if fromTail && len(all) > 0 {
		all = all[1:]
	}
	if len(all) > want {
		all = all[len(all)-want:]
	}
	return strings.Join(all, "\n"), nil
}

// trimHomePath 把错误串里的 PANEL_HOME 绝对路径裁成相对形态（如 etc/panel.json）。
// 绝对路径只该留在插件日志里：MCP 客户端是外部程序/AI，把面板安装位置送出去
// 等于额外泄漏一份内部布局（也方便它按图索骥去探测别的文件）。
func trimHomePath(home, s string) string {
	if home == "" || s == "" {
		return s
	}
	cleaned := filepath.Clean(home)
	if cleaned == "" || cleaned == "." || cleaned == string(filepath.Separator) {
		return s
	}
	// home 可能以原生分隔符或正斜杠的形式出现在消息里。
	// 只处理「后面还跟着路径」或「被空白/引号收尾」的出现：
	// 无条件替换会把同级目录（/data/panel2）也切掉，反而让消息不可读。
	for _, prefix := range []string{cleaned, filepath.ToSlash(cleaned)} {
		for _, sep := range []string{string(filepath.Separator), "/"} {
			s = strings.ReplaceAll(s, prefix+sep, "")
		}
		for _, tail := range []string{" ", "\"", "'", "\n", "\t", ":", ","} {
			s = strings.ReplaceAll(s, prefix+tail, tail)
		}
		s = strings.TrimSuffix(s, prefix)
	}
	return s
}

// cappedBuffer 限制捕获的输出量，超出部分丢弃并标记截断。
// 始终返回「全部写入成功」：返回短写会让子进程收到 EPIPE 提前结束，
// 那样得到的只是残缺结果，而不是明确的「已截断」提示。
type cappedBuffer struct {
	buf       bytes.Buffer
	max       int
	truncated bool
}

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

// runOutput 执行命令并返回合并后的 stdout/stderr（受上限约束），ctx 到期即杀掉进程。
func runOutput(ctx context.Context, cmd *exec.Cmd) (string, error) {
	out := &cappedBuffer{max: maxCommandOutput}
	cmd.Stdout = out
	cmd.Stderr = out
	// 让 ctx 到期/取消时按平台杀掉整棵进程树（Unix 进程组 / Windows taskkill /T），
	// 而不是只打死 sh、cmd 本身，把孙进程留成孤儿。必须在 Run 之前挂上。
	prepareCommand(cmd)
	// 子进程可能再派生孙进程（如 cmd /c 拉起的程序）并继承 stdout 管道，
	// 只杀直接子进程时 Run 会一直等管道关闭。WaitDelay 在 ctx 结束后强制放弃等待，
	// 保证超时是「确定在超时附近返回」，而不是等到底层命令自己跑完。
	cmd.WaitDelay = 2 * time.Second
	err := cmd.Run()
	if ctx.Err() == context.DeadlineExceeded {
		// 明确区分「超时被杀」和「命令自己返回非零」，否则 AI 客户端会误判失败原因
		err = fmt.Errorf("命令超时（超过 %s）: %w", commandTimeout, err)
	}
	text := out.buf.String()
	if out.truncated {
		text += fmt.Sprintf("\n[输出超过 %d 字节，已截断]", maxCommandOutput)
	}
	return text, err
}

// shellCommand 按平台选择 shell：Windows 没有 sh，用 cmd /c 执行等价脚本。
func shellCommand(ctx context.Context, script string) *exec.Cmd {
	if runtime.GOOS == "windows" {
		return exec.CommandContext(ctx, "cmd", "/c", script)
	}
	return exec.CommandContext(ctx, "sh", "-c", script)
}

// runShell 在平台默认 shell 中执行脚本，带超时与输出上限。
func runShell(script string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), commandTimeout)
	defer cancel()
	return runOutput(ctx, shellCommand(ctx, script))
}

// runMetrics 采集系统资源；按平台选择命令，避免在 Windows/macOS 上跑 Linux 专属工具。
func runMetrics() (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), commandTimeout)
	defer cancel()
	return runOutput(ctx, metricsCommand(ctx))
}

func metricsCommand(ctx context.Context) *exec.Cmd {
	switch runtime.GOOS {
	case "windows":
		// PowerShell 是 Windows 自带组件，不依赖 WMI 工具是否安装
		script := `$os = Get-CimInstance Win32_OperatingSystem; ` +
			`"uptime(分钟): " + [int](((Get-Date) - $os.LastBootUpTime).TotalMinutes); ` +
			`"内存总量(MB): " + [int]($os.TotalVisibleMemorySize / 1024) + "  可用(MB): " + [int]($os.FreePhysicalMemory / 1024); ` +
			`(Get-PSDrive -PSProvider FileSystem | Where-Object { $_.Used -ne $null } | ForEach-Object { $_.Name + ": 已用 " + [int]($_.Used / 1GB) + "GB / 可用 " + [int]($_.Free / 1GB) + "GB" }) -join "; "; ` +
			`"processes=" + (Get-Process).Count`
		return exec.CommandContext(ctx, "powershell", "-NoProfile", "-NonInteractive", "-Command", script)
	case "darwin":
		// macOS 没有 free，用 vm_stat 代替
		return exec.CommandContext(ctx, "sh", "-c",
			"uptime; vm_stat | head -5; df -h / | tail -1; echo processes=$(ps -e | wc -l)")
	default:
		return exec.CommandContext(ctx, "sh", "-c",
			"uptime; free -m | head -2; df -h / | tail -1; echo processes=$(ps -e --no-headers | wc -l)")
	}
}

// countPanelData 统计面板主数据里的用户/插件数量。
// panel.json 属于面板内部结构，字段随时可能变化，所以把「读失败/解析失败」原样返回，
// 让调用方能在输出里说明「读不到」，而不是让 0 冒充真实结果。
func countPanelData(path string) (users, plugins int, err error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, 0, fmt.Errorf("读取 %s 失败: %w", filepath.Base(path), err)
	}
	var d struct {
		Users   []any `json:"users"`
		Plugins []any `json:"plugins"`
	}
	if err := json.Unmarshal(data, &d); err != nil {
		return 0, 0, fmt.Errorf("解析 %s 失败（内部结构可能已变更）: %w", filepath.Base(path), err)
	}
	return len(d.Users), len(d.Plugins), nil
}

// countRunning 统计 port-map.json 条目数（运行中的插件端口）。
func countRunning(path string) (int, error) {
	m, err := readPortMap(path)
	if err != nil {
		return 0, err
	}
	return len(m), nil
}

// readPortMap 读取端口映射；文件不存在视为「还没有插件在跑」而不是错误。
func readPortMap(path string) (map[string]any, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return map[string]any{}, nil
		}
		return nil, fmt.Errorf("读取 %s 失败: %w", filepath.Base(path), err)
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("解析 %s 失败（内部结构可能已变更）: %w", filepath.Base(path), err)
	}
	if m == nil {
		m = map[string]any{}
	}
	return m, nil
}

func readEnv(p string) map[string]string {
	out := map[string]string{}
	if b, err := os.ReadFile(p); err == nil {
		for _, ln := range strings.Split(string(b), "\n") {
			ln = strings.TrimSpace(ln)
			if ln == "" || strings.HasPrefix(ln, "#") {
				continue
			}
			if k, v, ok := strings.Cut(ln, "="); ok {
				out[strings.TrimSpace(k)] = strings.Trim(strings.TrimSpace(v), `"'`)
			}
		}
	}
	return out
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
