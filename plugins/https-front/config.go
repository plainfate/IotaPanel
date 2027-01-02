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
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"

	"gopkg.in/yaml.v3"
)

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
		cfg, _, err := loadConfigFile(cfgPath)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "读取配置失败: " + redactPaths(err.Error(), home, dir)})
			return
		}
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
		cfg, _, err := loadConfigFile(cfgPath)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "读取配置失败: " + redactPaths(err.Error(), home, dir)})
			return
		}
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
		cfg, _, err := loadConfigFile(cfgPath)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "读取配置失败: " + redactPaths(err.Error(), home, dir)})
			return
		}
		_, port, err := net.SplitHostPort(cfg.PanelAddr)
		if err != nil || port == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "面板地址格式无效（应为 host:port）"})
			return
		}
		// 一律收敛到回环，保证对外只有 HTTPS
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

// loadConfigFile 读取并规范化配置文件。
// 文件不存在返回 (零值配置, false, nil)，由调用方决定是否写默认配置；
// 文件存在但读/解析失败必须返回错误，不能静默用默认值覆盖用户配置。
func loadConfigFile(path string) (*Config, bool, error) {
	cfg := &Config{}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return cfg, false, nil
		}
		return nil, false, err
	}
	if err := yaml.Unmarshal(data, cfg); err != nil {
		return nil, true, fmt.Errorf("解析配置失败: %w", err)
	}
	normalize(cfg)
	return cfg, true, nil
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
