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
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"embed"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/crypto/acme/autocert"
	"gopkg.in/yaml.v3"
)

//go:embed web
var webFS embed.FS

// Config 插件配置（$PANEL_HOME/etc/https-front/config.yaml）。
type Config struct {
	PanelAddr    string `yaml:"panel_addr" json:"panel_addr"`         // 面板 HTTP 地址
	Listen       string `yaml:"listen" json:"listen"`                 // 对外 HTTPS 监听，如 ":443" / ":8443"
	Mode         string `yaml:"mode" json:"mode"`                     // selfsigned | cert | acme
	CertFile     string `yaml:"cert_file" json:"cert_file"`           // mode=cert 时：证书链
	KeyFile      string `yaml:"key_file" json:"key_file"`             // mode=cert 时：私钥
	Domain       string `yaml:"domain" json:"domain"`                 // mode=acme 时：域名（可逗号分隔多个）
	Email        string `yaml:"email" json:"email"`                   // mode=acme 时：联系邮箱（续期提醒）
	ACMEHTTPAddr string `yaml:"acme_http_addr" json:"acme_http_addr"` // mode=acme 时：HTTP-01 挑战监听（默认 :80）
}

const defaultConfigYAML = `# HTTPS 网关插件配置（配置页保存后自动重写本文件）
# 面板需设为仅本机监听并开启受信反代模式（etc/.env）：
#   LISTEN_ADDR=127.0.0.1:8787
#   PANEL_TRUST_PROXY=1
panel_addr: 127.0.0.1:8787
listen: ":8443"            # 对外 HTTPS 端口（想用 443 改这里；443 需要 root）
mode: selfsigned           # selfsigned | cert | acme
# ---- mode=cert：使用已有证书（如 certbot 签发）----
# cert_file: /etc/letsencrypt/live/example.com/fullchain.pem
# key_file:  /etc/letsencrypt/live/example.com/privkey.pem
# ---- mode=acme：Let's Encrypt 自动签发/续期 ----
# domain: example.com
# email: you@example.com
acme_http_addr: ":80"      # HTTP-01 挑战端口（需公网 80 可达且未被占用）
`

func main() {
	home := os.Getenv("PANEL_HOME")
	if home == "" {
		home = "/data/panel"
	}
	dir := filepath.Join(home, "etc", "https-front")
	os.MkdirAll(dir, 0o755)

	// 读取配置；不存在则生成默认配置
	cfgPath := filepath.Join(dir, "config.yaml")
	cfg := &Config{}
	if data, err := os.ReadFile(cfgPath); err == nil {
		_ = yaml.Unmarshal(data, cfg)
	} else if err := os.WriteFile(cfgPath, []byte(defaultConfigYAML), 0o600); err == nil {
		log.Printf("已生成默认配置: %s", cfgPath)
	}
	normalize(cfg)

	// ① 配置服务：监听面板分配的 PLUGIN_PORT（满足面板端口就绪探测），
	//    只提供配置页/API，绝不反代（防止 /p/https-front/ 网关环路）。
	port := os.Getenv("PLUGIN_PORT")
	if port == "" {
		port = "19005"
	}
	bind := envOr("PLUGIN_BIND", "127.0.0.1")
	state := newRuntimeState(home, dir)
	statusSrv := &http.Server{Addr: bind + ":" + port, Handler: configHandler(home, dir, cfgPath, state), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		log.Printf("[https-front] 配置服务就绪: %s（面板侧边栏「HTTPS 网关」可配置）", statusSrv.Addr)
		if err := statusSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Printf("[https-front] 配置服务异常: %v", err)
		}
	}()

	// ② TLS 反代服务：启动失败只记日志不退出（保持配置页可修复）。
	//    失败原因同时写入 state，配置页会把它显示出来，用户不必翻容器日志。
	tlsSrv := startTLS(dir, cfg, state)

	// 优雅退出
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	<-sig
	log.Println("[https-front] 收到退出信号")
	if tlsSrv != nil {
		_ = tlsSrv.Close()
	}
	_ = statusSrv.Close()
}

// runtimeState 记录 TLS 反代服务未能启动/运行异常的原因，供配置页展示。
// 之所以需要它：进程不退出（配置页要一直可用），但错误不能只留在日志里，
// 否则配错 panel_addr 的用户在页面上看不到任何提示。
type runtimeState struct {
	// home/dir 只用于把绝对路径从对外文案里裁掉（日志里仍是完整路径）。
	// 放在状态对象里而不是每个调用点手工裁剪，是为了让「状态里不可能出现安装目录」成为结构上的保证。
	home, dir string

	mu   sync.RWMutex
	err  string
	warn string
}

func newRuntimeState(home, dir string) *runtimeState {
	return &runtimeState{home: home, dir: dir}
}

// setErr 写入启动/运行错误。文案在这里统一裁掉绝对路径：
// /api/status 会把 tls_error 原样显示在浏览器上，不必把目录结构带出去。
func (s *runtimeState) setErr(msg string) {
	s.mu.Lock()
	s.err = redactPaths(msg, s.home, s.dir)
	s.mu.Unlock()
}

// clearErrIf 只清除与 msg 相同的那条错误。
// 证书热加载成功时不能顺手清空状态：那会把「监听失败」之类无关的原因一起抹掉。
func (s *runtimeState) clearErrIf(msg string) {
	if msg == "" {
		return
	}
	want := redactPaths(msg, s.home, s.dir)
	s.mu.Lock()
	if s.err == want {
		s.err = ""
	}
	s.mu.Unlock()
}

func (s *runtimeState) Err() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.err
}

// setWarn 写入「服务还能用，但需要人工确认」的警告（目前用于 ACME 续期疑似失败）。
// 与 err 分开保存：警告不该让页面显示成「HTTPS 服务未启动」。
func (s *runtimeState) setWarn(msg string) {
	s.mu.Lock()
	s.warn = msg
	s.mu.Unlock()
}

func (s *runtimeState) Warn() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.warn
}

// startTLS 按配置启动 TLS 反代服务；返回 nil 表示未能启动（原因已记入日志与 state）。
// 任何一步失败都只影响 TLS 服务本身，配置服务继续可用，用户可以改配置后重启。
func startTLS(dir string, cfg *Config, state *runtimeState) *http.Server {
	handler, err := buildProxy(cfg)
	if err != nil {
		// 面板地址非法时不能 log.Fatalf：一旦退出，配置页随之消失，用户就再也改不回来。
		log.Printf("[https-front] 面板地址无效: %v（仅提供配置页，请在配置页修正 panel_addr）", err)
		state.setErr("面板地址无效: " + err.Error())
		return nil
	}
	state.setErr("")
	srv := &http.Server{Addr: cfg.Listen, Handler: handler, ReadHeaderTimeout: 10 * time.Second}
	fail := func(format string, args ...any) *http.Server {
		msg := fmt.Sprintf(format, args...)
		log.Printf("[https-front] %s（可在配置页修改）", msg)
		state.setErr(msg)
		return nil
	}
	switch cfg.Mode {
	case "acme":
		domains := splitDomains(cfg.Domain)
		if len(domains) == 0 {
			// 手工编辑配置清空 domain 时 autocert 的 HostWhitelist 会拒绝所有请求，
			// 提前给出明确原因，比让浏览器只看到 TLS 握手失败好排查。
			return fail("acme 模式缺少 domain，TLS 未启动")
		}
		if cfg.Email == "" {
			log.Printf("[https-front] 未填写联系邮箱：证书到期前收不到 Let's Encrypt 提醒（续期仍由 autocert 自动完成）")
		}
		mgr := &autocert.Manager{
			Prompt:     autocert.AcceptTOS,
			HostPolicy: autocert.HostWhitelist(domains...),
			Cache:      autocert.DirCache(cacheDir(dir)),
			Email:      cfg.Email,
		}
		go func() { // HTTP-01 挑战 + 自动跳转 HTTPS
			ch := &http.Server{Addr: cfg.ACMEHTTPAddr, Handler: mgr.HTTPHandler(nil), ReadHeaderTimeout: 10 * time.Second}
			log.Printf("[https-front] ACME 挑战监听: %s", ch.Addr)
			if err := ch.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				log.Printf("[https-front] ACME 挑战服务异常: %v（若 80 端口被占用，证书将无法签发/续期）", err)
				state.setErr("ACME 挑战监听 " + ch.Addr + " 失败: " + err.Error())
			}
		}()
		srv.TLSConfig = mgr.TLSConfig()
		log.Printf("[https-front] ACME 模式: 域名 %v，自动申请/续期 Let's Encrypt（到期前 30 天自动续期）", domains)
		go watchACMERenewal(cacheDir(dir), domains, state, acmeCheckInterval)
		go func() {
			if err := srv.ListenAndServeTLS("", ""); err != nil && err != http.ErrServerClosed {
				log.Printf("[https-front] TLS 服务异常: %v（配置可能有误，可在配置页修改）", err)
				state.setErr("TLS 监听 " + cfg.Listen + " 失败: " + err.Error())
			}
		}()
	case "cert":
		// 用 GetCertificate 按需加载而不是把文件交给 ListenAndServeTLS：
		// 后者只在启动时读一次，certbot 续期后必须重启插件，运维很容易漏掉这一步。
		reloader := &certReloader{certFile: cfg.CertFile, keyFile: cfg.KeyFile, state: state}
		// 启动时先试加载一次，路径写错能立刻体现在配置页的 tls_error 上；
		// 但加载失败不再阻止监听——续期工具换文件的瞬间文件可能缺失/半写，
		// 那一秒钟重启一次就永久不服务并不合理，文件补齐后下一个握手即可恢复。
		if _, err := reloader.load(); err != nil {
			log.Printf("[https-front] 证书模式：启动时未能加载证书（监听仍会启动，文件可用后自动恢复）: %v", err)
		}
		srv.TLSConfig = &tls.Config{GetCertificate: reloader.GetCertificate}
		log.Printf("[https-front] 证书模式: %s（按 mtime+size 热加载，续期后无需重启）", cfg.CertFile)
		go func() {
			// 证书由 GetCertificate 提供，因此这两个参数必须留空，
			// 否则 ServeTLS 会绕过 reloader 再读一次文件。
			if err := srv.ListenAndServeTLS("", ""); err != nil && err != http.ErrServerClosed {
				log.Printf("[https-front] TLS 服务异常: %v（监听地址可能无效，可在配置页修改）", err)
				state.setErr("TLS 监听 " + cfg.Listen + " 失败: " + err.Error())
			}
		}()
	default: // selfsigned
		certFile, keyFile, err := ensureSelfSigned(dir, cfg.Domain)
		if err != nil {
			return fail("%v", err)
		}
		log.Printf("[https-front] 自签证书模式（浏览器会有证书警告）: %s", certFile)
		go func() {
			if err := srv.ListenAndServeTLS(certFile, keyFile); err != nil && err != http.ErrServerClosed {
				log.Printf("[https-front] TLS 服务异常: %v", err)
				state.setErr("TLS 监听 " + cfg.Listen + " 失败: " + err.Error())
			}
		}()
	}
	return srv
}

// cacheDir ACME 证书缓存目录（与 certInfo 读取的路径保持一致）。
func cacheDir(dir string) string { return filepath.Join(dir, "acme-cache") }

// certReloader 为 cert 模式按需加载证书：用「证书+私钥」两个文件的 mtime+size 作为缓存键。
//
// 为什么要缓存键而不是每次都读 PEM：每个 TLS 握手都读两个文件（证书链常有几 KB）
// 在公网入口上是无谓的磁盘开销，而续期一定会改动 mtime，所以 stat 两次就足以判断是否要重读。
// 为什么不缓存内容哈希：算哈希必须先把文件读进来，等于没省。
//
// 失败策略（续期工具换文件的瞬间很容易踩到）：读失败时回退到上一次成功的证书，
// 让已在服务中的域名继续可用；一次都没成功过才让握手失败（并保证错误可在 tls_error 里看到）。
type certReloader struct {
	certFile, keyFile string
	state             *runtimeState

	mu       sync.Mutex
	cert     *tls.Certificate // 最近一次成功加载的证书
	okKey    string           // cert 对应的文件指纹
	failKey  string           // 已确认失败时的文件指纹
	failErr  error            // 最近一次读失败的原因（含完整路径，只进日志与握手错误）
	reported string           // 已上报到 state 的文案，恢复后据此精准清除
}

// GetCertificate 供 tls.Config 使用，签名由标准库决定。
func (r *certReloader) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	return r.load()
}

// load 返回当前应使用的证书，并在文件变化时重新加载。
func (r *certReloader) load() (*tls.Certificate, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	key := pairFingerprint(r.certFile, r.keyFile)
	if r.cert != nil && key == r.okKey {
		// 指纹与上次成功加载时完全一致：文件已回到可用状态（例如权限被修好、
		// 文件被原样放回，这两种情况 mtime/size 都不变），之前报的错误已不成立。
		// 这里必须顺手清掉，否则页面会一直挂着一条早已失效的错误。
		r.clearReported("[https-front] 证书已恢复为上次成功加载的文件")
		return r.cert, nil // 热路径：文件没动，直接用缓存
	}
	if r.failErr != nil && key == r.failKey {
		// 同一个坏文件，再读一次只会得到同样的错误：不重试、不重复刷日志与状态
		return r.fallback()
	}

	cert, err := tls.LoadX509KeyPair(r.certFile, r.keyFile)
	if err != nil {
		r.failKey, r.failErr = key, err
		r.reported = "证书或私钥加载失败: " + err.Error()
		r.state.setErr(r.reported) // setErr 会裁掉绝对路径，页面看到的只有文件名
		if r.cert != nil {
			log.Printf("[https-front] 证书加载失败: %v（证书 %s，私钥 %s）；继续使用上一次成功加载的证书", err, r.certFile, r.keyFile)
		} else {
			log.Printf("[https-front] 证书加载失败: %v（证书 %s，私钥 %s）；尚无可用证书，TLS 握手会失败", err, r.certFile, r.keyFile)
		}
		return r.fallback()
	}

	hadCert := r.cert != nil
	r.cert, r.okKey, r.failKey, r.failErr = &cert, key, "", nil
	switch {
	case r.reported != "":
		r.clearReported("[https-front] 证书已重新加载（此前加载失败已恢复）")
	case hadCert:
		// 续期成功就是这个分支：留一条日志，运维能确认热加载确实生效
		log.Printf("[https-front] 证书文件已变化，已重新加载: %s", r.certFile)
	}
	return &cert, nil
}

// clearReported 清除自己上次上报给 state 的那条错误，并留一条恢复日志。
// 只清自己写下的那条：不能把「监听失败」等无关原因一起抹掉。
func (r *certReloader) clearReported(logMsg string) {
	if r.reported == "" {
		return
	}
	r.state.clearErrIf(r.reported)
	r.reported = ""
	if logMsg != "" {
		log.Printf("%s: %s", logMsg, r.certFile)
	}
}

// fallback 返回上一次成功的证书；一次都没成功过则返回明确的错误。
// 返回错误只会让当前这次握手失败，监听本身和配置页都不受影响。
func (r *certReloader) fallback() (*tls.Certificate, error) {
	if r.cert != nil {
		return r.cert, nil
	}
	if r.failErr == nil {
		r.failErr = errors.New("证书尚未成功加载")
	}
	return nil, r.failErr
}

// pairFingerprint 用 mtime+size 组成证书文件对的指纹。
func pairFingerprint(certFile, keyFile string) string {
	return fileFingerprint(certFile) + fileFingerprint(keyFile)
}

// fileFingerprint 单文件的 mtime+size 指纹。
// stat 失败时改用错误文本：这样「文件一直不存在」也能命中去重分支，
// 不会因为公网握手洪峰把磁盘打满。
func fileFingerprint(path string) string {
	fi, err := os.Stat(path)
	if err != nil {
		return "err:" + err.Error() + "|"
	}
	return fmt.Sprintf("%d:%d|", fi.ModTime().UnixNano(), fi.Size())
}

// acmeRenewWarnDays 与 autocert 的续期窗口对齐：autocert 在剩余 min(30 天, 证书有效期 1/3)
// 时开始续期（见 Manager.RenewBefore 的默认值），Let's Encrypt 签的是 90 天证书，即 30 天。
// 只有进入这个窗口，「该续期了却没有新证书」才是有意义的判断。
const acmeRenewWarnDays = 30

// acmeCheckInterval 观察间隔：续期窗口有 30 天，几小时一次的检查足够及时发现失败，
// 又不会频繁读盘。
const acmeCheckInterval = 6 * time.Hour

// watchACMERenewal 定期观察 ACME 证书文件，推断自动续期是否失败。
//
// 为什么只能「推断」：autocert.Manager 暴露的字段只有 Prompt/Cache/HostPolicy/RenewBefore/
// Client/Email，续期由内部的 startRenew 完成，既没有失败回调也不导出续期状态
// （见 golang.org/x/crypto/acme/autocert 的 Manager 定义）。
// 因此这里退一步：证书已进入 30 天续期窗口，而观察到的文件指纹与上次相同时，
// 认为「该续期了却没有新证书」，在 /api/status 里给出中文警告，让用户去查 80 端口与 DNS。
func watchACMERenewal(cacheDir string, domains []string, state *runtimeState, interval time.Duration) {
	prev := make(map[string]string) // 域名 -> 上次观察到的证书文件指纹
	seen := make(map[string]bool)   // 是否已有过一次观察（第一次只能当基线）
	for {
		warn := ""
		for _, d := range domains {
			pemPath := filepath.Join(cacheDir, d)
			stamp := fileFingerprint(pemPath)
			notAfter, ok := certNotAfter(pemPath)
			if !ok {
				// 还没签发过（首次启动、域名尚未访问）：没有可判断的依据
				delete(prev, d)
				continue
			}
			daysLeft := int(time.Until(notAfter).Hours() / 24)
			unchanged := seen[d] && prev[d] == stamp
			if msg := acmeRenewalWarning(daysLeft, unchanged, seen[d]); msg != "" && warn == "" {
				warn = msg
			}
			prev[d] = stamp
			seen[d] = true
		}
		state.setWarn(warn)
		time.Sleep(interval)
	}
}

// acmeRenewalWarning 判断单个域名是否疑似续期失败，返回中文提示（空串表示正常）。
// 独立成纯函数，方便单测覆盖判定边界（是否进入窗口 / 是否有基线 / 文件是否变化）。
func acmeRenewalWarning(daysLeft int, unchanged, hasBaseline bool) string {
	if daysLeft >= acmeRenewWarnDays || !hasBaseline || !unchanged {
		// 还没进续期窗口；或第一次观察只能记录基线；或文件变了说明续期刚刚发生
		return ""
	}
	if daysLeft < 0 {
		return "证书已过期，自动续期似乎未成功，请检查 80 端口与域名解析"
	}
	return fmt.Sprintf("证书将在 %d 天后过期，自动续期似乎未成功，请检查 80 端口与域名解析", daysLeft)
}

// configHandler 配置页与 API：GET / 页面；GET/POST /api/config 读写配置；
// GET /api/status 运行状态与面板监听检查；POST /api/panel-setup 一键收紧面板监听。
// 仅监听插件端口（经面板网关 /p/https-front/* 访问）。
func configHandler(home, dir, cfgPath string, state *runtimeState) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		data, err := webFS.ReadFile("web/index.html")
		if err != nil {
			http.Error(w, "页面资源缺失", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(data)
	})
	mux.HandleFunc("GET /api/config", func(w http.ResponseWriter, r *http.Request) {
		cfg := &Config{}
		if data, err := os.ReadFile(cfgPath); err == nil {
			_ = yaml.Unmarshal(data, cfg)
		}
		normalize(cfg)
		writeJSON(w, http.StatusOK, cfg)
	})
	mux.HandleFunc("POST /api/config", func(w http.ResponseWriter, r *http.Request) {
		var cfg Config
		if err := json.NewDecoder(r.Body).Decode(&cfg); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式错误: " + err.Error()})
			return
		}
		normalize(&cfg)
		if err := validate(&cfg); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		data, err := yaml.Marshal(&cfg)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		if err := os.WriteFile(cfgPath, data, 0o600); err != nil {
			// 对外只留文件名：安装目录属于不必要的情报
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "写入配置失败: " + redactPaths(err.Error(), home, dir)})
			return
		}
		log.Printf("[https-front] 配置已保存（mode=%s listen=%s），请重启插件生效", cfg.Mode, cfg.Listen)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	mux.HandleFunc("GET /api/status", func(w http.ResponseWriter, r *http.Request) {
		cfg := &Config{}
		if data, err := os.ReadFile(cfgPath); err == nil {
			_ = yaml.Unmarshal(data, cfg)
		}
		normalize(cfg)
		env := readPanelEnv(home)
		expiry, daysLeft := certInfo(dir, cfg)
		writeJSON(w, http.StatusOK, map[string]any{
			"mode":              cfg.Mode,
			"listen":            cfg.Listen,
			"panel_addr":        cfg.PanelAddr,
			"cert_expiry":       expiry,
			"cert_days_left":    daysLeft,
			"tls_error":         state.Err(),
			"cert_warning":      state.Warn(),
			"panel_listen":      env["LISTEN_ADDR"],
			"panel_trust_proxy": env["PANEL_TRUST_PROXY"] == "1",
			"panel_exposed":     panelExposed(cfg.PanelAddr),
		})
	})
	// 一键收紧：把面板监听改成仅本机 + 开启受信反代（写入面板 etc/.env，随后页面触发面板重启）
	mux.HandleFunc("POST /api/panel-setup", func(w http.ResponseWriter, r *http.Request) {
		cfg := &Config{}
		if data, err := os.ReadFile(cfgPath); err == nil {
			_ = yaml.Unmarshal(data, cfg)
		}
		normalize(cfg)
		host, port, err := net.SplitHostPort(cfg.PanelAddr)
		if err != nil || port == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "面板地址格式无效（应为 host:port）"})
			return
		}
		_ = host // 一律收敛到回环，保证对外只有 HTTPS
		listenAddr := "127.0.0.1:" + port
		if err := setPanelEnv(home, map[string]string{
			"LISTEN_ADDR":       listenAddr,
			"PANEL_TRUST_PROXY": "1",
		}); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "写入面板配置失败: " + err.Error()})
			return
		}
		log.Printf("[https-front] 已写入面板 .env：LISTEN_ADDR=%s PANEL_TRUST_PROXY=1（需重启面板生效）", listenAddr)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "listen_addr": listenAddr})
	})
	return mux
}

// normalize 补默认值；未知模式回退 selfsigned（不致命，保证配置页始终可用）。
func normalize(cfg *Config) {
	if cfg.PanelAddr == "" {
		cfg.PanelAddr = "127.0.0.1:8787"
	}
	if cfg.Listen == "" {
		cfg.Listen = ":8443"
	}
	if cfg.ACMEHTTPAddr == "" {
		cfg.ACMEHTTPAddr = ":80"
	}
	switch cfg.Mode {
	case "", "selfsigned":
		cfg.Mode = "selfsigned"
	case "cert", "acme":
	default:
		log.Printf("[https-front] 未知证书模式 %q，回退 selfsigned", cfg.Mode)
		cfg.Mode = "selfsigned"
	}
}

// validate 校验配置（配置页保存时调用）。
// 地址格式也在保存时校验：以前要等插件重启后才在日志里发现，页面上只显示「保存成功」。
func validate(cfg *Config) error {
	if err := validateHostPort("面板地址", cfg.PanelAddr); err != nil {
		return err
	}
	if err := validateListen("对外 HTTPS 监听", cfg.Listen); err != nil {
		return err
	}
	switch cfg.Mode {
	case "selfsigned":
	case "cert":
		if cfg.CertFile == "" || cfg.KeyFile == "" {
			return errors.New("cert 模式需要填写证书文件与私钥文件")
		}
	case "acme":
		if cfg.Domain == "" {
			return errors.New("acme 模式需要填写域名")
		}
		if err := validateListen("HTTP-01 挑战监听", cfg.ACMEHTTPAddr); err != nil {
			return err
		}
	default:
		return errors.New("未知证书模式: " + cfg.Mode)
	}
	return nil
}

// validateHostPort 校验 host:port（面板地址不接受「只写端口」）。
func validateHostPort(name, addr string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil || host == "" || port == "" {
		return fmt.Errorf("%s格式无效：%q，应形如 127.0.0.1:8787", name, addr)
	}
	return nil
}

// validateListen 校验监听地址（host:port 或 :port 两种写法都合法）。
func validateListen(name, addr string) error {
	if addr == "" {
		return fmt.Errorf("%s不能为空，应形如 :8443", name)
	}
	if _, port, err := net.SplitHostPort(addr); err != nil || port == "" {
		return fmt.Errorf("%s格式无效：%q，应形如 :8443 或 127.0.0.1:8443", name, addr)
	}
	return nil
}

// certInfo 返回生效证书的到期日期与剩余天数（剩余天数为 -1 表示读不到证书）。
// 远程运维最关心的就是这个日期，所以单独算好天数交给页面做颜色分级。
// acme 模式下 autocert 把证书缓存在 acme-cache/<域名>，此前只读 cert.pem 导致
// ACME 用户永远看到「-」，这里按模式给出真实路径。
func certInfo(dir string, cfg *Config) (string, int) {
	for _, pemPath := range certPaths(dir, cfg) {
		if notAfter, ok := certNotAfter(pemPath); ok {
			return notAfter.Format("2006-01-02"), int(time.Until(notAfter).Hours() / 24)
		}
	}
	return "-", -1
}

// certNotAfter 读取 PEM 文件首张证书的到期时间；读不到（不存在/损坏/无证书块）返回 false。
// 抽成独立函数是因为状态接口与 ACME 续期观察都要用同一套解析逻辑。
func certNotAfter(pemPath string) (time.Time, bool) {
	b, err := os.ReadFile(pemPath)
	if err != nil {
		return time.Time{}, false
	}
	block, _ := pem.Decode(b)
	if block == nil {
		return time.Time{}, false
	}
	c, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return time.Time{}, false
	}
	return c.NotAfter, true
}

// certPaths 按证书模式列出生效证书的候选路径（acme 缓存以域名命名）。
func certPaths(dir string, cfg *Config) []string {
	switch cfg.Mode {
	case "cert":
		if cfg.CertFile != "" {
			return []string{cfg.CertFile}
		}
	case "acme":
		if ds := splitDomains(cfg.Domain); len(ds) > 0 {
			out := make([]string, 0, len(ds))
			for _, d := range ds {
				out = append(out, filepath.Join(cacheDir(dir), d))
			}
			return out
		}
	}
	return []string{filepath.Join(dir, "cert.pem")}
}

// buildProxy 反向代理到面板：保留原始 Host（面板 CSRF 与终端 WS 的 Origin 校验依赖），
// 并注入 X-Forwarded-Proto/Host（面板开 PANEL_TRUST_PROXY 后据此识别 HTTPS/原始域名）。
// 返回错误而不是直接退出进程，调用方负责降级为「只跑配置服务」。
func buildProxy(cfg *Config) (http.Handler, error) {
	target, err := url.Parse("http://" + cfg.PanelAddr)
	if err != nil {
		return nil, fmt.Errorf("panel_addr 无法解析: %w", err)
	}
	if target.Host == "" {
		// 例如填成 ":8787" 或 "http://" 时 url.Parse 不报错，但代理必然请求失败，
		// 这里直接判为非法，让用户在配置页看到明确原因。
		return nil, errors.New("panel_addr 缺少主机名，应形如 127.0.0.1:8787")
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	director := proxy.Director
	proxy.Director = func(req *http.Request) {
		origHost := req.Host // Director 执行前保存浏览器原始 Host
		director(req)        // 默认改写 URL 与 Host 到 target
		req.Host = origHost  // 还原，让面板看到真实域名
		req.Header.Set("X-Forwarded-Proto", "https")
		req.Header.Set("X-Forwarded-Host", origHost)
	}
	proxy.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		// 这是公网入口，任何访客都能看到这段响应：错误详情（内网地址、端口、
		// 面板是否在跑）只能进日志，对外只给固定文案 + 诊断编号，靠编号回查日志。
		rid := newDiagnosticID()
		// path 用 %q 转义：请求路径来自公网，直接拼进日志会被换行等控制字符伪造日志行
		log.Printf("[https-front] 反代面板失败 rid=%s method=%s path=%q err=%v", rid, r.Method, r.URL.EscapedPath(), err)
		http.Error(w, "网关暂时无法连接面板（诊断编号 "+rid+"），请检查面板是否运行或查看插件日志", http.StatusBadGateway)
	}
	return proxy, nil
}

// ensureSelfSigned 生成并持久化自签 ECDSA 证书（首次运行），返回 cert/key 路径。
// 复用条件比「cert.pem 存在」严格：两个文件都要存在、能配对、且离到期还有 24 小时以上。
// 只判断 cert.pem 会在「有证书没私钥」或「两者不匹配」时返回不可用的 key 路径，
// 结果是 TLS 服务必然启动失败，而页面上只看到一句模糊的监听错误。
// 生成/写盘的任何错误都返回给调用方上报，不再 log.Fatal（那会让配置页一起消失）。
//
// 重签条件刻意收窄为「不可解析 / 即将过期 / 完全没有 SAN」：
// 只要证书带着 SAN，就可能是用户手工替换的正式证书或加了自定义域名的自签证书，
// 因为「本机 IP 变了」就覆盖它会让用户的证书与已导入的信任一起作废。
func ensureSelfSigned(dir, domain string) (string, string, error) {
	certFile := filepath.Join(dir, "cert.pem")
	keyFile := filepath.Join(dir, "key.pem")
	wantDNS, wantIPs := selfSignedSANs(domain)
	if pair, err := tls.LoadX509KeyPair(certFile, keyFile); err == nil {
		switch leaf := leafCert(&pair); {
		case leaf == nil:
			log.Printf("[https-front] 现有自签证书无法解析，重新生成")
		case time.Until(leaf.NotAfter) <= 24*time.Hour:
			log.Printf("[https-front] 自签证书已过期或 24 小时内到期（%s），重新生成", leaf.NotAfter.Format("2006-01-02"))
		case !certHasSAN(leaf):
			// 旧版本生成的自签证书只有 CN、没有 SAN。现代客户端（Chromium / Node / .NET）
			// 不再回退到 CN 校验，这种证书即使导入信任库也会报 ERR_CERT_AUTHORITY_INVALID。
			log.Printf("[https-front] 现有自签证书没有任何 SAN（旧版只写 CN），重新生成")
		default:
			// 这里不再因「本机 IP 不在证书里」重签：证书已有 SAN，可能包含用户自定义域名，
			// 也可能是用户手工换上的正式证书——重签会让已导入的信任瞬间失效。
			// 换网络导致的地址变化只记一条日志，不覆盖用户证书。
			if !certCoversAddrs(leaf, wantIPs) {
				log.Printf("[https-front] 现有证书未覆盖本机当前地址（%v），但证书已有 SAN，保留不重签", wantIPs)
			}
			return certFile, keyFile, nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		// 只有「文件还不存在」是正常首次运行；权限不足、内容损坏、公私钥不匹配都要留痕
		log.Printf("[https-front] 现有自签证书不可用，将重新生成: %v", err)
	}

	// 重签前先留存旧证书/私钥：用户手工替换过或导入过信任的证书一旦被覆盖就无法找回。
	// 备份失败不阻断重签（否则证书过期时服务直接起不来），但必须在日志里说清楚。
	backupCertPair(certFile, keyFile)

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return "", "", fmt.Errorf("生成自签私钥失败: %w", err)
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return "", "", fmt.Errorf("生成证书序列号失败: %w", err)
	}
	tmpl := x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: "IotaPanel HTTPS"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(825 * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		// 这两个字段就是「能不能被客户端接受」的关键：没有 SAN 的证书在
		// Chromium/Node/.NET 上会被直接判为无效，与是否导入信任库无关。
		DNSNames:    wantDNS,
		IPAddresses: wantIPs,
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &key.PublicKey, key)
	if err != nil {
		return "", "", fmt.Errorf("签发自签证书失败: %w", err)
	}
	kb, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return "", "", fmt.Errorf("编码自签私钥失败: %w", err)
	}
	// 写盘错误必须上报：以前忽略返回值，磁盘满/无权限时会返回一对不存在的路径，
	// 日志里只说「自签证书模式」，实际 TLS 永远起不来。
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		return "", "", fmt.Errorf("写入自签证书 %s 失败: %w", certFile, err)
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}), 0o600); err != nil {
		return "", "", fmt.Errorf("写入自签私钥 %s 失败: %w", keyFile, err)
	}
	return certFile, keyFile, nil
}

// selfSignedSANs 汇总自签证书应当覆盖的名字。
//
// 为什么必须写 SAN：现代客户端（Chromium / Node / .NET 这一套）早已不再回退到 CN 校验，
// 证书里没有 subjectAltName 时，即便把它导入系统信任库，握手后仍会报
// ERR_CERT_AUTHORITY_INVALID / 主机名不匹配——表现就是「配置全对、客户端死活连不上」。
// 覆盖范围取「本机所有在用的地址 + 回环 + 主机名 + 配置里填的域名」，
// 这样用 IP、主机名、localhost 三种写法访问都能通过校验。
func selfSignedSANs(domain string) (dns []string, ips []net.IP) {
	dns = []string{"localhost"}
	ips = []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback}
	if h, err := os.Hostname(); err == nil && h != "" && h != "localhost" {
		dns = append(dns, h)
	}
	for _, d := range splitDomains(domain) {
		// 配置里写的是 IP 就得进 IPAddresses：放进 DNSNames 依然匹配不上
		if ip := net.ParseIP(d); ip != nil {
			ips = append(ips, ip)
		} else {
			dns = append(dns, d)
		}
	}
	ifaces, err := net.Interfaces()
	if err == nil {
		for _, iface := range ifaces {
			if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
				continue
			}
			addrs, err := iface.Addrs()
			if err != nil {
				continue
			}
			for _, a := range addrs {
				var ip net.IP
				switch v := a.(type) {
				case *net.IPNet:
					ip = v.IP
				case *net.IPAddr:
					ip = v.IP
				}
				// 链路本地地址（fe80::）对客户端没意义，不进证书
				if ip == nil || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
					continue
				}
				ips = append(ips, ip)
			}
		}
	}
	return dedupeStrings(dns), dedupeIPs(ips)
}

// certHasSAN 判断证书是否至少带一个 SAN（IP 或 DNS）。
//
// 为什么只把「完全没有 SAN」当作重签理由：没有 SAN 的证书在 Chromium/Node/.NET 上
// 必然被判无效（它们不回退 CN 校验），必须升级；而「有 SAN 但本机地址变了」不足以
// 说明证书是过期的自签证书——它可能是用户手工换上的正式证书、或加了自定义域名
// （panel.lan 这类内网名）的自签证书，重签等于把用户的东西删掉。
func certHasSAN(leaf *x509.Certificate) bool {
	return leaf != nil && (len(leaf.DNSNames) > 0 || len(leaf.IPAddresses) > 0)
}

// backupCertPair 在重签前把现有 cert.pem / key.pem 另存为 *.bak-<时间戳>。
//
// 只备份存在的文件；失败只记日志不阻断——重签的目的是让 HTTPS 能起来，
// 因为备份写不进去就放弃重签，等于让过期证书把整个面板挡在外面。
func backupCertPair(certFile, keyFile string) {
	for _, src := range []string{certFile, keyFile} {
		data, err := os.ReadFile(src)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				log.Printf("[https-front] 备份旧证书失败（%s，继续重签）: %v", filepath.Base(src), err)
			}
			continue
		}
		dst := certBackupName(src)
		if err := os.WriteFile(dst, data, 0o600); err != nil {
			log.Printf("[https-front] 备份旧证书失败（%s → %s，继续重签）: %v",
				filepath.Base(src), filepath.Base(dst), err)
			continue
		}
		log.Printf("[https-front] 已备份旧证书 %s → %s", filepath.Base(src), filepath.Base(dst))
	}
}

// certBackupName 生成 cert.pem.bak-20060102-150405 形式的备份名。
// 时间戳精确到秒，同一秒内连续重签会加序号后缀，避免把上一份备份又覆盖掉。
func certBackupName(src string) string {
	base := src + ".bak-" + time.Now().Format("20060102-150405")
	name := base
	// 任何 Stat 错误都当作「这个名字可用」：真正的写入错误交给 os.WriteFile 报出来，
	// 不在探测阶段死循环。
	for i := 2; ; i++ {
		if _, err := os.Stat(name); err != nil {
			return name
		}
		name = base + "-" + strconv.Itoa(i)
	}
}

// certCoversAddrs 判断现有证书是否覆盖本机当前地址。
//
// 注意：它已不再决定「要不要重签」（见 certHasSAN），只用于启动日志提示与测试断言；
// 用它当重签条件会让每次换网络都作废用户已导入的信任。
func certCoversAddrs(leaf *x509.Certificate, want []net.IP) bool {
	if leaf == nil || len(leaf.IPAddresses) == 0 {
		return false
	}
	for _, w := range want {
		for _, got := range leaf.IPAddresses {
			if got.Equal(w) {
				return true
			}
		}
	}
	return false
}

func dedupeStrings(in []string) []string {
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

func dedupeIPs(in []net.IP) []net.IP {
	seen := make(map[string]bool, len(in))
	out := make([]net.IP, 0, len(in))
	for _, ip := range in {
		if ip == nil {
			continue
		}
		k := ip.String()
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, ip)
	}
	return out
}

// leafCert 取证书叶子：新版 Go 的 LoadX509KeyPair 会填好 Leaf，否则自行解析首张证书。
func leafCert(pair *tls.Certificate) *x509.Certificate {
	if pair.Leaf != nil {
		return pair.Leaf
	}
	if len(pair.Certificate) == 0 {
		return nil
	}
	c, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return nil
	}
	return c
}

func splitDomains(s string) []string {
	var out []string
	for _, d := range strings.Split(s, ",") {
		if d = strings.TrimSpace(d); d != "" {
			out = append(out, d)
		}
	}
	return out
}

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
