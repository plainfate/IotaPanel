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
	"crypto/tls"
	"embed"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"golang.org/x/crypto/acme/autocert"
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
	if err := os.MkdirAll(dir, 0o755); err != nil {
		log.Printf("[https-front] 创建配置目录失败: %v", err)
	}

	// 读取配置；不存在则生成默认配置
	cfgPath := filepath.Join(dir, "config.yaml")
	cfg, exists, err := loadConfigFile(cfgPath)
	if err != nil {
		log.Printf("[https-front] 读取配置失败，使用默认配置启动（配置页会显示错误）: %v", err)
		cfg = &Config{}
	}
	normalize(cfg)
	if !exists {
		if err := os.WriteFile(cfgPath, []byte(defaultConfigYAML), 0o600); err != nil {
			log.Printf("[https-front] 生成默认配置失败: %v", err)
		} else {
			log.Printf("已生成默认配置: %s", cfgPath)
		}
	}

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
		if err := tlsSrv.Close(); err != nil {
			log.Printf("[https-front] 关闭 TLS 服务失败: %v", err)
		}
	}
	if err := statusSrv.Close(); err != nil {
		log.Printf("[https-front] 关闭配置服务失败: %v", err)
	}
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
