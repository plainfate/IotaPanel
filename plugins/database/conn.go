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

// database 插件：MySQL / MariaDB 的安装启停、连接管理、查询、备份恢复。
//
// 设计取舍：
//   - 不引 go-sql-driver/mysql，统一走 mysql / mysqldump 命令行：
//     少一个依赖树就少一片 CVE 面，也省掉「数据库驱动版本与面板耦合」的问题；
//   - 密码用 AES-256-GCM 加密落盘（密钥来自面板 JWT_SECRET），页面永不回显；
//   - 查询默认只读，写模式必须显式切换，破坏性语句还要输入目标库名；
//   - 所有系统命令都经过 runner 接口，测试里换成假实现——
//     开发机（Windows）上没有 mysql/apt/systemctl，真跑只会在真实服务器上造成破坏。
package plugin

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

const (
	// configFileName 配置文件名，读写两侧共用，避免出现 config.yml 之类的分叉。
	configFileName = "config.yaml"

	// engineMySQL 是唯一实现的引擎。设计稿 §10 决定 PostgreSQL 只在接口层预留：
	// 结构里留 engine 字段，将来加实现时不必改磁盘格式和 API 形状。
	engineMySQL = "mysql"

	// passwordKeyLabel 参与密钥派生，把「这份密钥只用于本插件的数据库密码」写进输入。
	// 与 mcp-agent 的 "mcp-agent-config-v1" 不同标签 = 两处派生的密钥互不通用，
	// 同一份 JWT_SECRET 泄一处不会连带另一处。
	passwordKeyLabel = "database-plugin-v1"

	maxNameLen     = 60
	maxPasswordLen = 256
	defaultCharset = "utf8mb4"
	defaultPort    = 3306
)

// Connection 是一条数据库连接。
//
// Password 只存在于内存：json/yaml 标签都写成 "-"，所以任何一次误用编码（含将来某个
// 调试接口直接 json.Marshal(Connection)）都不会把明文写出去。对外一律走 connectionView。
// enc 是磁盘上的密文，留着才能在「不改密码」的保存里原样继承，不必重新加密。
type Connection struct {
	ID       string
	Name     string
	Engine   string
	Host     string
	Port     int
	User     string
	Database string
	Charset  string

	Password    string `json:"-" yaml:"-"`
	PasswordSet bool
	PasswordErr string
	enc         string
}

// connectionView 是回给页面的形状：永远不含密码，只给「已设置」这个事实。
type connectionView struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Engine      string `json:"engine"`
	Host        string `json:"host"`
	Port        int    `json:"port"`
	User        string `json:"user"`
	Database    string `json:"database"`
	Charset     string `json:"charset"`
	PasswordSet bool   `json:"password_set"`
	PasswordErr string `json:"password_error,omitempty"`
}

func (c Connection) view() connectionView {
	return connectionView{
		ID: c.ID, Name: c.Name, Engine: engineOr(c.Engine), Host: c.Host, Port: c.Port,
		User: c.User, Database: c.Database, Charset: c.Charset,
		PasswordSet: c.PasswordSet, PasswordErr: c.PasswordErr,
	}
}

// Config 是运行期配置（明文密码只在内存里）。
type Config struct {
	SystemEnabled bool
	NoticeSeen    bool
	Connections   []Connection
}

// fileConnection 是 config.yaml 里的连接形态。
//
// Password 只读不写：老版本（或用户手改）留下的明文字段仍然能读进来，
// 但 saveConfig 产出的 YAML 里永远只有 password_enc。
type fileConnection struct {
	ID          string `yaml:"id"`
	Name        string `yaml:"name"`
	Engine      string `yaml:"engine,omitempty"`
	Host        string `yaml:"host"`
	Port        int    `yaml:"port"`
	User        string `yaml:"user"`
	Database    string `yaml:"database,omitempty"`
	Charset     string `yaml:"charset,omitempty"`
	Password    string `yaml:"password,omitempty"`
	PasswordEnc string `yaml:"password_enc,omitempty"`
}

type fileConfig struct {
	SystemEnabled bool             `yaml:"system_enabled"`
	NoticeSeen    bool             `yaml:"notice_seen"`
	Connections   []fileConnection `yaml:"connections,omitempty"`
}

const defaultConfigYAML = `# database 插件配置（页面会写这个文件，手工改也可以）
#
# system_enabled：是否允许本插件调用系统命令。
#   true  = 允许 apt-get 安装数据库、systemctl 启停服务；
#   false = 只保留「连接管理 + 查询 + 备份恢复」，环境条不再执行 systemctl。
system_enabled: true
# 首次进入时的「本插件会调用 apt 与 systemctl」提示是否已确认
notice_seen: false
# 连接列表。密码永远不会以明文出现在这里：
#   password_enc = base64(nonce||密文+tag)，AES-256-GCM，
#   密钥 = SHA256("database-plugin-v1" + $PANEL_HOME/etc/.env 的 JWT_SECRET)。
# 读不到 JWT_SECRET 时插件会拒绝保存密码（绝不退回明文）。
connections: []
`

// errNoJWTSecret 表示无法加密密码。
// 文案刻意不带任何凭据内容：它既回给页面，也会进插件日志。
var errNoJWTSecret = fmt.Errorf("读不到面板 JWT_SECRET（$PANEL_HOME/etc/.env），已拒绝保存数据库密码，" +
	"不会退回到明文；请先启动一次面板生成该文件，再回来保存连接")

func engineOr(e string) string {
	e = strings.ToLower(strings.TrimSpace(e))
	if e == "" {
		return engineMySQL
	}
	return e
}

func (s *server) configPath() string {
	return filepath.Join(s.home, "etc", "database", configFileName)
}

// ensureConfig 首次启动时写一份带说明的默认配置，让用户知道密码字段是怎么来的。
func (s *server) ensureConfig() {
	p := s.configPath()
	if _, err := os.Stat(p); err == nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return
	}
	_ = os.WriteFile(p, []byte(defaultConfigYAML), 0o600)
}

// readFileConfig 读磁盘形态；文件不存在时返回 errNotExist 由调用方决定默认值。
func readFileConfig(p string) ([]byte, fileConfig, error) {
	var fc fileConfig
	b, err := os.ReadFile(p)
	if err != nil {
		return nil, fc, err
	}
	if err := yaml.Unmarshal(b, &fc); err != nil {
		return b, fileConfig{}, err
	}
	return b, fc, nil
}

func (s *server) loadConfig() (Config, error) {
	cfg := Config{SystemEnabled: true}
	raw, fc, err := readFileConfig(s.configPath())
	if err != nil {
		if os.IsNotExist(err) {
			return cfg, nil
		}
		return cfg, fmt.Errorf("配置文件 %s 无法解析: %w", configFileName, err)
	}
	// 缺键按「开启」处理：默认关闭会让老配置在升级后悄悄失去安装/启停能力，
	// 而用户完全不知道发生了什么。
	cfg.SystemEnabled = fc.SystemEnabled || !strings.Contains(string(raw), "system_enabled")
	cfg.NoticeSeen = fc.NoticeSeen
	for _, f := range fc.Connections {
		cfg.Connections = append(cfg.Connections, s.connectionFromFile(f))
	}
	return cfg, nil
}

// connectionFromFile 把磁盘形态解成运行期连接，并在这一步完成「密文优先、旧明文兼容」。
//
// 解密失败不静默变成空密码：那会让用户以为连接配好了，实际每次都认证失败。
// 所以留一条可诊断的原因（不含任何密码内容），页面能直接提示「重新设置密码」。
func (s *server) connectionFromFile(f fileConnection) Connection {
	c := Connection{
		ID: f.ID, Name: f.Name, Engine: engineOr(f.Engine), Host: f.Host, Port: f.Port,
		User: f.User, Database: f.Database, Charset: f.Charset, enc: f.PasswordEnc,
	}
	if c.Host == "" {
		c.Host = "127.0.0.1"
	}
	if c.Port == 0 {
		c.Port = defaultPort
	}
	if c.Charset == "" {
		c.Charset = defaultCharset
	}
	switch {
	case strings.TrimSpace(f.PasswordEnc) != "":
		c.PasswordSet = true
		secret := panelJWTSecret(s.home)
		if secret == "" {
			c.PasswordErr = fmt.Sprintf("读不到面板 JWT_SECRET（%s），密码无法解密", panelEnvPath(s.home))
			return c
		}
		pw, err := decryptPassword(secret, f.PasswordEnc)
		if err != nil {
			c.PasswordErr = err.Error()
			return c
		}
		c.Password = pw
	case f.Password != "":
		// 旧格式明文（历史配置或用户手写）：先照用，下次保存/下次启动时迁移成密文
		c.Password = f.Password
		c.PasswordSet = true
	}
	return c
}

// saveConfig 把运行期配置写回 config.yaml：明文密码字段永远不会被写出。
func (s *server) saveConfig(cfg Config) error {
	p := s.configPath()
	if _, _, err := readFileConfig(p); err != nil && !os.IsNotExist(err) {
		// 整份重写会把用户手写的、我们不认识的字段一起抹掉（很可能包括密码）
		return fmt.Errorf("现有配置文件无法解析，已拒绝覆盖（请先修好 %s）: %w", configFileName, err)
	}
	out := fileConfig{SystemEnabled: cfg.SystemEnabled, NoticeSeen: cfg.NoticeSeen}
	for _, c := range cfg.Connections {
		f := fileConnection{
			ID: c.ID, Name: c.Name, Engine: engineOr(c.Engine), Host: c.Host, Port: c.Port,
			User: c.User, Database: c.Database, Charset: c.Charset, PasswordEnc: c.enc,
		}
		// 兜底：内存里有明文却没有密文（新建时漏了加密）就补上，
		// 绝不把明文写进文件——这是这个文件存在的前提。
		if f.PasswordEnc == "" && c.Password != "" {
			enc, err := encryptPassword(panelJWTSecret(s.home), c.Password)
			if err != nil {
				return err
			}
			f.PasswordEnc = enc
		}
		out.Connections = append(out.Connections, f)
	}
	data, err := yaml.Marshal(&out)
	if err != nil {
		return fmt.Errorf("序列化配置失败: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return fmt.Errorf("创建配置目录失败: %w", err)
	}
	if err := os.WriteFile(p, data, 0o600); err != nil {
		return fmt.Errorf("写入 %s 失败: %w", configFileName, err)
	}
	_ = os.Chmod(p, 0o600) // 老文件可能是 0644，WriteFile 不会收紧已存在文件的权限
	return nil
}

// migratePlaintextPasswords 启动时把旧格式明文密码就地加密。
//
// 不等「用户下次点保存」：手工改过配置的机器可能一年都不会再点那次保存，
// 明文就一直躺在磁盘上。迁移失败（例如缺 JWT_SECRET）只告警不删除，
// 因为删掉等于把凭据弄丢，而留着的风险远小于「用户以为配好了实际全废」。
func (s *server) migratePlaintextPasswords() {
	p := s.configPath()
	_, fc, err := readFileConfig(p)
	if err != nil || len(fc.Connections) == 0 {
		return
	}
	changed := 0
	for i := range fc.Connections {
		if fc.Connections[i].Password == "" {
			continue
		}
		if fc.Connections[i].PasswordEnc != "" {
			// 两种都有时以密文为准，把明文字段清掉即可
			fc.Connections[i].Password = ""
			changed++
			continue
		}
		enc, err := encryptPassword(panelJWTSecret(s.home), fc.Connections[i].Password)
		if err != nil {
			logf("明文数据库密码暂未迁移（%v）：明文仍留在 %s 里，请尽快处理", err, configFileName)
			return
		}
		fc.Connections[i].PasswordEnc = enc
		fc.Connections[i].Password = ""
		changed++
	}
	if changed == 0 {
		return
	}
	data, err := yaml.Marshal(&fc)
	if err != nil {
		logf("明文数据库密码迁移失败（序列化）: %v", err)
		return
	}
	if err := os.WriteFile(p, data, 0o600); err != nil {
		logf("明文数据库密码迁移失败（写入）: %v", err)
		return
	}
	_ = os.Chmod(p, 0o600)
	logf("已把 %s 里的明文数据库密码迁移为 password_enc（AES-256-GCM），明文已从磁盘移除", configFileName)
}

// ---------- 凭据加解密 ----------

// panelEnvPath 集中面板环境文件路径，避免各处各写一份（错一个目录就静默读不到 JWT_SECRET）。
func panelEnvPath(home string) string {
	return filepath.Join(home, "etc", ".env")
}

// panelJWTSecret 读面板 .env 里的 JWT_SECRET（与面板核心同一份密钥来源）。
func panelJWTSecret(home string) string {
	return readEnv(panelEnvPath(home))["JWT_SECRET"]
}

// derivePasswordKey 由 JWT_SECRET 派生 AES-256 密钥。
// 必须走哈希而不是截断/补齐：JWT_SECRET 长度由面板决定，切片会得到长度不足或结构弱点的密钥；
// SHA-256 让任意长度输入都得到 32 字节，前缀标签负责域分离。
func derivePasswordKey(jwtSecret string) []byte {
	sum := sha256.Sum256([]byte(passwordKeyLabel + jwtSecret))
	return sum[:]
}

// encryptPassword 加密数据库密码：AES-256-GCM，输出 base64(nonce||密文+tag)。
// nonce 每次随机并随密文一起存：同一密码两次保存的密文不同，
// 避免「密文相同 = 密码没变」这种可观察性。
func encryptPassword(jwtSecret, plain string) (string, error) {
	if jwtSecret == "" {
		return "", errNoJWTSecret
	}
	block, err := aes.NewCipher(derivePasswordKey(jwtSecret))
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
	return base64.StdEncoding.EncodeToString(gcm.Seal(nonce, nonce, []byte(plain), nil)), nil
}

// decryptPassword 解开 encryptPassword 的结果。
// 错误串只说明哪一步不对，绝不带密文或明文：它最终会进日志与 API 响应。
func decryptPassword(jwtSecret, encoded string) (string, error) {
	if jwtSecret == "" {
		return "", errNoJWTSecret
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encoded))
	if err != nil {
		return "", fmt.Errorf("密文不是合法的 base64（配置可能被手工改坏）")
	}
	block, err := aes.NewCipher(derivePasswordKey(jwtSecret))
	if err != nil {
		return "", fmt.Errorf("初始化加密算法失败: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", fmt.Errorf("初始化 GCM 失败: %w", err)
	}
	if len(raw) < gcm.NonceSize()+gcm.Overhead() {
		return "", fmt.Errorf("密文长度不足（配置可能被截断）")
	}
	nonce, ct := raw[:gcm.NonceSize()], raw[gcm.NonceSize():]
	plain, err := gcm.Open(nil, nonce, ct, nil)
	if err != nil {
		return "", fmt.Errorf("密码解密失败（JWT_SECRET 可能已更换），请重新设置这个连接的密码")
	}
	return string(plain), nil
}

// readEnv 解析 KEY=VALUE 形式的环境文件。
func readEnv(p string) map[string]string {
	out := map[string]string{}
	b, err := os.ReadFile(p)
	if err != nil {
		return out
	}
	for _, ln := range strings.Split(string(b), "\n") {
		ln = strings.TrimSpace(ln)
		if ln == "" || strings.HasPrefix(ln, "#") {
			continue
		}
		if k, v, ok := strings.Cut(ln, "="); ok {
			out[strings.TrimSpace(k)] = strings.Trim(strings.TrimSpace(v), `"'`)
		}
	}
	return out
}

// ---------- 输入校验 ----------

var charsetRe = regexp.MustCompile(`^[A-Za-z0-9_]{1,32}$`)

// hasControl 判断是否含控制字符（含换行/制表符）。
// 换行尤其要拦：连接密码会写进临时凭据文件，一个换行就能往文件里塞新的配置项。
func hasControl(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

// connectionInput 是页面提交的连接字段。
type connectionInput struct {
	Name     string `json:"name"`
	Engine   string `json:"engine"`
	Host     string `json:"host"`
	Port     int    `json:"port"`
	User     string `json:"user"`
	Password string `json:"password"`
	Database string `json:"database"`
	Charset  string `json:"charset"`
}

// validateConnection 校验并规范化连接字段。
//
// 注意这里不做「防注入」——命令行参数化后用户输入根本进不了 shell；
// 这里的目的是拦住明显写错的值（空名字、端口 0、带换行的密码），
// 让用户当场看到「哪里不对」，而不是连接时才拿到一个看不懂的认证错误。
func validateConnection(in connectionInput) (Connection, error) {
	c := Connection{
		Name:     strings.TrimSpace(in.Name),
		Engine:   engineOr(in.Engine),
		Host:     strings.TrimSpace(in.Host),
		Port:     in.Port,
		User:     strings.TrimSpace(in.User),
		Password: in.Password,
		Database: strings.TrimSpace(in.Database),
		Charset:  strings.TrimSpace(in.Charset),
	}
	if c.Name == "" {
		return c, fmt.Errorf("连接名称不能为空（随便起个自己认得的名字，例如「本地 root」）")
	}
	if hasControl(c.Name) || len([]rune(c.Name)) > maxNameLen {
		return c, fmt.Errorf("连接名称不能超过 %d 个字，也不能带换行/制表符", maxNameLen)
	}
	if c.Engine != engineMySQL {
		return c, fmt.Errorf("目前只支持 MySQL / MariaDB（engine 只能是 mysql）")
	}
	if c.Host == "" {
		c.Host = "127.0.0.1"
	}
	if strings.HasPrefix(c.Host, "-") || hasControl(c.Host) || strings.ContainsAny(c.Host, " \t") || len(c.Host) > 255 {
		return c, fmt.Errorf("主机地址不对：不能带空格/换行，也不能以 - 开头")
	}
	if c.Port == 0 {
		c.Port = defaultPort
	}
	if c.Port < 1 || c.Port > 65535 {
		return c, fmt.Errorf("端口要在 1-65535 之间")
	}
	if c.User == "" {
		return c, fmt.Errorf("用户名不能为空")
	}
	if strings.HasPrefix(c.User, "-") || hasControl(c.User) || len(c.User) > 64 {
		return c, fmt.Errorf("用户名不对：不能带换行/制表符，也不能以 - 开头")
	}
	if len(c.Password) > maxPasswordLen {
		return c, fmt.Errorf("密码太长（最多 %d 字符）", maxPasswordLen)
	}
	if hasControl(c.Password) {
		return c, fmt.Errorf("密码里不能有换行或制表符")
	}
	if c.Database != "" && !isIdent(c.Database) {
		return c, fmt.Errorf("默认库名只能用字母、数字、下划线、$（例如 app_db）")
	}
	if c.Charset == "" {
		c.Charset = defaultCharset
	}
	if !charsetRe.MatchString(c.Charset) {
		return c, fmt.Errorf("字符集写法不对（例如 utf8mb4、utf8mb4_unicode_ci）")
	}
	return c, nil
}

// ---------- 连接 CRUD ----------

func newConnID() string {
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		return hex.EncodeToString([]byte(fmt.Sprintf("%d", os.Getpid())))
	}
	return hex.EncodeToString(b)
}

// mutateConfig 在写锁里读-改-写配置，避免两个请求同时保存把对方覆盖掉。
func (s *server) mutateConfig(fn func(*Config) error) error {
	s.cfgMu.Lock()
	defer s.cfgMu.Unlock()
	cfg, err := s.loadConfig()
	if err != nil {
		return err
	}
	if err := fn(&cfg); err != nil {
		return err
	}
	return s.saveConfig(cfg)
}

// readConfig 只读取配置（不改文件）。
func (s *server) readConfig() Config {
	s.cfgMu.Lock()
	defer s.cfgMu.Unlock()
	cfg, err := s.loadConfig()
	if err != nil {
		logf("读取配置失败: %v", err)
	}
	return cfg
}

func findConnection(cfg Config, id string) (Connection, bool) {
	for _, c := range cfg.Connections {
		if c.ID == id {
			return c, true
		}
	}
	return Connection{}, false
}

// lookupConnection 按 id 取连接（404 语义由调用方处理）。
func (s *server) lookupConnection(id string) (Connection, error) {
	if strings.TrimSpace(id) == "" {
		return Connection{}, fmt.Errorf("请先选择一条连接")
	}
	c, ok := findConnection(s.readConfig(), id)
	if !ok {
		return Connection{}, fmt.Errorf("找不到这条连接（可能已被删除，刷新页面再试）")
	}
	return c, nil
}

func (s *server) handleListConnections(w http.ResponseWriter, r *http.Request) {
	cfg := s.readConfig()
	out := make([]connectionView, 0, len(cfg.Connections))
	for _, c := range cfg.Connections {
		out = append(out, c.view())
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"connections":          out,
		"system_enabled":       cfg.SystemEnabled,
		"notice_seen":          cfg.NoticeSeen,
		"jwt_secret_available": panelJWTSecret(s.home) != "",
	})
}

func (s *server) handleCreateConnection(w http.ResponseWriter, r *http.Request) {
	var in connectionInput
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式不对")
		return
	}
	c, err := validateConnection(in)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if c.Password != "" {
		enc, err := encryptPassword(panelJWTSecret(s.home), c.Password)
		if err != nil {
			// 缺 JWT_SECRET 时拒绝保存：宁可不让存，也不能把明文写盘
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		c.enc = enc
		c.PasswordSet = true
	}
	c.ID = newConnID()
	err = s.mutateConfig(func(cfg *Config) error {
		for _, ex := range cfg.Connections {
			if strings.EqualFold(ex.Name, c.Name) {
				return fmt.Errorf("已经有同名连接「%s」了，换个名字", c.Name)
			}
		}
		cfg.Connections = append(cfg.Connections, c)
		return nil
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.audit(r, "conn.add", "write", c.Name, "ok", fmt.Sprintf("id=%s host=%s:%d user=%s", c.ID, c.Host, c.Port, c.User))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "connection": c.view()})
}

func (s *server) handleUpdateConnection(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var in connectionInput
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&in); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式不对")
		return
	}
	c, err := validateConnection(in)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	c.ID = id
	var updated Connection
	err = s.mutateConfig(func(cfg *Config) error {
		for i := range cfg.Connections {
			if cfg.Connections[i].ID != id {
				continue
			}
			// 空密码 = 保持原值（页面不回显密码，只让用户选择「重设」）
			if c.Password == "" {
				c.Password = cfg.Connections[i].Password
				c.enc = cfg.Connections[i].enc
				c.PasswordSet = cfg.Connections[i].PasswordSet
			} else {
				enc, err := encryptPassword(panelJWTSecret(s.home), c.Password)
				if err != nil {
					return err
				}
				c.enc = enc
				c.PasswordSet = true
			}
			for j, other := range cfg.Connections {
				if j != i && strings.EqualFold(other.Name, c.Name) {
					return fmt.Errorf("已经有同名连接「%s」了，换个名字", c.Name)
				}
			}
			cfg.Connections[i] = c
			updated = c
			return nil
		}
		return fmt.Errorf("找不到这条连接")
	})
	if err != nil {
		code := http.StatusBadRequest
		if strings.Contains(err.Error(), "找不到") {
			code = http.StatusNotFound
		}
		writeErr(w, code, err.Error())
		return
	}
	s.audit(r, "conn.update", "write", updated.Name, "ok", "id="+updated.ID)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "connection": updated.view()})
}

func (s *server) handleDeleteConnection(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var removed string
	err := s.mutateConfig(func(cfg *Config) error {
		for i := range cfg.Connections {
			if cfg.Connections[i].ID != id {
				continue
			}
			removed = cfg.Connections[i].Name
			cfg.Connections = append(cfg.Connections[:i], cfg.Connections[i+1:]...)
			return nil
		}
		return fmt.Errorf("找不到这条连接")
	})
	if err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	s.audit(r, "conn.delete", "write", removed, "ok", "id="+id)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleTestConnection 用 SELECT 1 验证连通性，5 秒超时。
//
// 失败也返回 200 + ok:false：认证失败是最常见的正常结果（密码写错、端口不对），
// 页面需要拿到具体错误文案告诉用户下一步怎么改，而不是弹一个「HTTP 500」。
func (s *server) handleTestConnection(w http.ResponseWriter, r *http.Request) {
	c, err := s.lookupConnection(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	if c.PasswordErr != "" {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": c.PasswordErr})
		return
	}
	start := s.now()
	res, rawErr := s.runMySQL(r.Context(), c, "", "SELECT 1", connTestTimeout, true)
	dur := s.now().Sub(start).Milliseconds()
	if rawErr != nil {
		s.audit(r, "conn.test", "read", c.Name, "failed", rawErr.Error())
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": rawErr.Error(), "duration_ms": dur})
		return
	}
	if res.ExitCode != 0 {
		msg := stderrTail(res, 800)
		s.audit(r, "conn.test", "read", c.Name, "failed", msg)
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": msg, "duration_ms": dur})
		return
	}
	s.audit(r, "conn.test", "read", c.Name, "ok", fmt.Sprintf("%dms", dur))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "duration_ms": dur, "result": strings.TrimSpace(string(res.Stdout))})
}
