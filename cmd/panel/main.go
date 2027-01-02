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

// IotaPanel 面板核心入口。
//
// 极简微内核：仅负责用户认证、反向代理网关、插件进程管理。
// 常驻内存小，插件按需冷启动、空闲自动退出。
package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"syscall"
	"time"

	"iotapanel/internal/api"
	"iotapanel/internal/config"
	"iotapanel/internal/db"
	"iotapanel/internal/plugins"
)

// syncPluginsFromDir 扫描 PANEL_HOME/plugins/ 下的插件目录，
// 把尚未登记到数据库的插件自动入库（拷贝即安装，无需手动配置）。
func syncPluginsFromDir(home string, database *db.DB, logger *slog.Logger) {
	dir := filepath.Join(home, "plugins")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return // 目录不存在时忽略（首次安装前）
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		if _, installed := database.GetPlugin(name); installed {
			continue // 已登记过，跳过
		}
		mf, err := plugins.LoadManifest(filepath.Join(dir, name))
		if err != nil {
			logger.Warn("跳过无法识别的插件目录（缺少有效 manifest.yaml）", "plugin", name)
			continue
		}
		if err := database.UpsertPlugin(db.PluginRecord{
			Name: mf.Name, Title: mf.Title, Version: mf.Version,
			Author: mf.Author, Description: mf.Description,
			InstalledAt: db.Now(), Source: "local",
		}); err != nil {
			logger.Warn("登记插件失败", "plugin", name, "err", err)
			continue
		}
		if mf.Keepalive {
			if err := database.SetKeepalive(name, true); err != nil {
				logger.Warn("设置插件保活失败", "plugin", name, "err", err)
			}
		}
		logger.Info("自动登记插件（拷贝即安装）", "plugin", name, "version", mf.Version)
	}
}

func main() {
	// 命令行子命令（panel start/stop/restart/status/log/version/help）
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "-version", "--version", "-v", "version":
			fmt.Printf("IotaPanel %s\n", config.Version)
			os.Exit(0)
		case "start", "stop", "restart", "uninstall", "status", "log", "reset-password", "help", "-h", "--help":
			runCLI(os.Args[1:])
			os.Exit(0)
		case "serve":
			// 显式服务启动子命令（`panel start` 内部以 nohup panel serve 拉起），继续启动服务
		default:
			// 未知参数必须报错退出，绝不静默当作服务启动（避免拼错命令后误启一个面板）
			fmt.Printf("未知命令: %s\n\n", os.Args[1])
			printCLIHelp()
			os.Exit(2)
		}
	}

	// 极简资源策略：给 Go 堆设一个硬上限（可被 GOMEMLIMIT 环境变量覆盖）。
	// 注意：不要改 GOGC——保持默认 100，突发流量后内存才能及时回收，
	// 实测空闲常驻约 8MB（含 18MB 二进制中常被触达的代码页）。
	if os.Getenv("GOMEMLIMIT") == "" {
		debug.SetMemoryLimit(48 << 20) // 堆上限 48MB，防止突发请求撑大常驻内存
	}

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	// consoleLogger 只写终端、不进 panel.log：用于「一次性凭据」这类不该落盘的提示。
	// 面板安装后 logs/ 目录虽为 700，但手动/旧版部署下可能是 0755，
	// 把初始化令牌写进日志等于把「抢先建号」的钥匙交给同机任意用户。
	consoleLogger := logger

	cfg, err := config.Load()
	if err != nil {
		logger.Error("加载配置失败", "err", err)
		os.Exit(1)
	}

	// 核心日志同时写入 logs/panel.log（规格书目录结构）；启动时若超 20MB 则轮转保留一份 .1
	logDir := filepath.Join(cfg.Home, "logs")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		logger.Warn("创建日志目录失败，将只写终端", "err", err)
	}
	if fi, err := os.Stat(filepath.Join(logDir, "panel.log")); err == nil && fi.Size() > 20<<20 {
		if err := os.Rename(filepath.Join(logDir, "panel.log"), filepath.Join(logDir, "panel.log.1")); err != nil {
			logger.Warn("轮转核心日志失败", "err", err)
		}
	}
	if f, err := os.OpenFile(filepath.Join(logDir, "panel.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err == nil {
		logger = slog.New(slog.NewTextHandler(io.MultiWriter(os.Stderr, f), &slog.HandlerOptions{Level: slog.LevelInfo}))
	} else {
		logger.Warn("打开核心日志文件失败，将只写终端", "err", err)
	}

	// 记录安装目录标记：非 systemd 环境下 `panel start` 用它恢复 PANEL_HOME
	// 0600 + 读取端校验 etc/.env，降低本地伪造标记的风险。
	// Windows 没有 /tmp 约定，写过去只会在当前盘符根目录留下无意义的文件，故跳过。
	if runtime.GOOS != "windows" {
		if err := os.WriteFile("/tmp/iotapanel-home", []byte(cfg.Home+"\n"), 0o600); err != nil {
			logger.Debug("写入安装目录标记失败（非 systemd 环境下 panel start 将改用其它方式定位）", "err", err)
		}
	}

	database, err := db.Open(cfg.Home)
	if err != nil {
		logger.Error("初始化数据库失败", "err", err, "home", cfg.Home)
		os.Exit(1)
	}
	if w := database.OpenWarning(); w != "" {
		logger.Warn("数据库已从备份恢复", "detail", w)
	}

	// 扫描 plugins/ 目录：手动放入的插件目录自动登记（拷贝即安装）
	syncPluginsFromDir(cfg.Home, database, logger)

	// 初始化向导令牌：仅在尚未创建管理员时有效。
	// 目的：阻止任何能连上端口的人在管理员打开浏览器之前抢先建号夺权。
	if configured, _ := database.HasAdmin(); !configured {
		tok, err := config.EnsureSetupToken(cfg.Home)
		if err != nil {
			logger.Error("生成初始化向导令牌失败", "err", err)
			os.Exit(1)
		}
		cfg.SetupToken = tok
		// 令牌只打到终端（不进 panel.log）：日志文件可能被同机其他用户读到，
		// 而拿到令牌就能在管理员建号之前抢先注册。日志里只留令牌文件位置。
		consoleLogger.Warn("面板尚未初始化：请用下方一次性令牌在向导页创建管理员（该令牌不会写入日志文件）",
			"setup_token", tok,
			"token_file", filepath.Join(cfg.Home, "etc", ".env"))
		logger.Warn("面板尚未初始化，首次访问需填写初始化令牌（令牌保存在 etc/.env 的 PANEL_SETUP_TOKEN）")
	}

	// 设置页持久化的空闲退出时间优先于 .env
	if v, ok := database.GetSetting("idle_timeout_minutes"); ok {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			cfg.IdleTimeout = time.Duration(n) * time.Minute
		}
	}

	mgr := plugins.NewManager(cfg.Home, cfg.IdleTimeout, cfg.PortLo, cfg.PortHi, database, logger)
	mgr.Load() // 扫描 port-map.json，认领仍存活的插件进程

	srv := api.NewServer(cfg, database, mgr, logger)
	httpSrv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second, // 防空闲连接占用；不设读写超时（插件流式响应/WS 需要长连接）
	}

	go func() {
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
		<-sig
		logger.Info("收到退出信号，开始清理")
		// 退出顺序很关键：先关 HTTP 入口（不再接新请求，给在途请求 5 秒收尾），
		// 再停插件进程，最后显式落盘数据库。
		// os.Exit 不会执行 defer，数据的最后一次写入必须在这里显式完成，
		// 否则「改完设置就重启」会丢掉刚保存的设置。
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := httpSrv.Shutdown(ctx); err != nil {
			logger.Warn("HTTP 服务优雅关闭失败", "err", err)
		}
		cancel()
		mgr.Shutdown() // 仅停止非保活插件；保活插件进程保留，重启后复用端口
		if err := database.Close(); err != nil {
			logger.Error("退出前保存数据失败", "err", err)
		}
		logger.Info("面板核心已退出")
		os.Exit(0)
	}()

	// 默认就是「所有网卡 + 明文 HTTP」。这是有意为之的易用默认值，
	// 但不能让它悄悄发生：首次装完最常见的误解就是「能打开就等于安全」。
	if config.ListenOnAllInterfaces(cfg.ListenAddr) {
		logger.Warn("面板正在所有网卡上监听明文 HTTP：确认它只在可信内网，"+
			"或在其前面加 https-front 提供 HTTPS；若只想本机访问，把 LISTEN_ADDR 改成 127.0.0.1:8787",
			"addr", cfg.ListenAddr)
	}

	logger.Info("IotaPanel 启动",
		"version", config.Version,
		"addr", cfg.ListenAddr,
		"home", cfg.Home,
		"idle_timeout", cfg.IdleTimeout.String(),
		"port_pool", strconv.Itoa(cfg.PortLo)+"-"+strconv.Itoa(cfg.PortHi),
	)
	if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		logger.Error("HTTP 服务异常退出", "err", err)
		os.Exit(1)
	}
}
