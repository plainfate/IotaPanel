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

package main

// 面板命令行工具（风格与主流面板相近）：
//   panel start | stop | restart | status | log | reset-password | version | help
// systemd 安装时通过 systemctl 管理；非 systemd 环境用进程信号 + 分离式重拉。

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"iotapanel/internal/config"
)

const serviceName = "iotapanel"

// panelExitTimeout 是非 systemd 停止后等待旧进程退出的最长容忍时间。
const panelExitTimeout = 10 * time.Second

// runCLI 处理 start/stop/restart/status/log 等子命令后退出。
func runCLI(args []string) {
	if len(args) == 0 {
		printCLIHelp()
		return
	}
	switch args[0] {
	case "start":
		cliStart()
	case "stop":
		cliStop()
	case "restart":
		cliRestart()
	case "uninstall":
		cliUninstall()
	case "status":
		cliStatus()
	case "log":
		cliLog(args)
	case "reset-password":
		cliResetPassword()
	case "help", "-h", "--help":
		printCLIHelp()
	default:
		fmt.Printf("未知命令: %s\n\n", args[0])
		printCLIHelp()
	}
}

func printCLIHelp() {
	fmt.Println(`IotaPanel 面板控制命令

用法:
  panel start      启动面板（systemd 安装时走 systemctl）
  panel stop       停止面板（保留保活插件进程）
  panel restart    重启面板
  panel status     查看面板状态（进程/端口/插件）
  panel log        查看核心日志（panel log -n 100 指定行数）
  panel reset-password  重置管理员密码（忘记密码自救，会短暂停服并吊销全部会话）
  panel uninstall  卸载面板（停止服务、移除 systemd 与命令，数据保留）
  panel version    显示版本
  panel help       显示帮助

服务名: ` + serviceName + `（systemd: systemctl status ` + serviceName + `）`)
}

// cliUninstall 卸载面板：停止服务、移除 systemd 单元与命令软链，数据目录保留。
func cliUninstall() {
	home := resolveHome()
	if home == "" {
		home = "/data/panel"
	}
	fmt.Println("即将卸载 IotaPanel")
	fmt.Println("安装目录:", home)
	fmt.Print("确认卸载？（停止面板并移除 systemd 服务，数据目录将保留）[y/N]: ")
	var ans string
	fmt.Scanln(&ans)
	if !strings.EqualFold(strings.TrimSpace(ans), "y") && !strings.EqualFold(strings.TrimSpace(ans), "yes") {
		fmt.Println("已取消")
		return
	}
	cliStop()
	if hasSystemd() {
		if err := runSystemctl("stop"); err != nil {
			fmt.Println("警告: 停止 systemd 服务失败:", err)
		}
		if err := exec.Command("systemctl", "disable", serviceName).Run(); err != nil {
			fmt.Println("警告: 禁用 systemd 服务失败:", err)
		}
		if err := os.Remove("/etc/systemd/system/" + serviceName + ".service"); err != nil && !os.IsNotExist(err) {
			fmt.Println("警告: 删除 systemd 单元失败:", err)
		}
		if err := exec.Command("systemctl", "daemon-reload").Run(); err != nil {
			fmt.Println("警告: systemctl daemon-reload 失败:", err)
		}
		fmt.Println("已移除 systemd 服务")
	}
	if err := os.Remove("/usr/local/bin/panel"); err != nil && !os.IsNotExist(err) {
		fmt.Println("警告: 删除命令软链失败:", err)
	}
	fmt.Printf("✅ 已卸载。数据保留在 %s（彻底删除请执行: rm -rf %s）\n", home, home)
}

// hasSystemd 判断是否通过 systemd 管理面板。
func hasSystemd() bool {
	_, err := os.Stat("/etc/systemd/system/" + serviceName + ".service")
	return err == nil
}

// runSystemctl 执行 systemctl 子命令。
func runSystemctl(action string) error {
	cmd := exec.Command("systemctl", action, serviceName)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return cmd.Run()
}

// findPanelPIDs 返回当前运行中的面板进程 PID（排除自身）。
//
// 只按进程名匹配并不安全：容器、多用户主机上任何同名程序都会中招，
// 而这串 PID 随后会被 `kill -TERM`。这里再核对 /proc/<pid>/exe 与自身二进制，
// 只接受「同一个可执行文件」的进程；内核不允许读取时退回旧的按名匹配。
func findPanelPIDs() []int {
	out, err := exec.Command("pgrep", "-x", "panel").Output()
	if err != nil {
		return nil
	}
	self := os.Getpid()
	selfExe, _ := os.Executable()
	var pids []int
	for _, f := range strings.Fields(string(out)) {
		pid, err := strconv.Atoi(f)
		if err != nil || pid == self {
			continue
		}
		if selfExe != "" && !sameExecutable(pid, selfExe) {
			continue
		}
		pids = append(pids, pid)
	}
	return pids
}

// sameExecutable 判断 pid 的运行镜像与 want 是否指向同一个可执行文件。
// 读不到 /proc（非 Linux、或权限不足）时返回 true，保持原有行为而不是误判「未运行」。
func sameExecutable(pid int, want string) bool {
	exe, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid))
	if err != nil {
		return true
	}
	exe = strings.TrimSuffix(exe, " (deleted)")
	if exe == want {
		return true
	}
	resolved, rerr := filepath.EvalSymlinks(want)
	return rerr == nil && exe == resolved
}

func cliStart() {
	if hasSystemd() {
		if err := runSystemctl("start"); err != nil {
			fmt.Println("启动失败:", err)
			os.Exit(1)
		}
		fmt.Println("✅ 已启动（systemd）")
		return
	}
	if len(findPanelPIDs()) > 0 {
		fmt.Println("面板已在运行")
		return
	}
	// 恢复 PANEL_HOME：环境变量 > 运行中进程 > 二进制位置推导 > 标记文件（兜底）
	// 优先级顺序保证标准布局（<安装目录>/bin/panel）不被其它实例留下的
	// /tmp/iotapanel-home 标记误导到错误的安装目录。
	if os.Getenv("PANEL_HOME") == "" {
		if home := resolveHome(); home != "" {
			if err := os.Setenv("PANEL_HOME", home); err != nil {
				fmt.Println("启动失败: 无法设置 PANEL_HOME:", err)
				os.Exit(1)
			}
		}
	}
	// 分离式启动：nohup + 后台运行，输出到日志文件；继承 PANEL_HOME（若有）
	exe, err := os.Executable()
	if err != nil {
		fmt.Println("无法定位自身二进制:", err)
		os.Exit(1)
	}
	logPath := "/tmp/iotapanel.log"
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		fmt.Println("无法写入启动日志:", logPath, err)
		os.Exit(1)
	}
	cmd := exec.Command("nohup", exe, "serve")
	cmd.Env = os.Environ()
	cmd.Stdout, cmd.Stderr = logFile, logFile
	if err := cmd.Start(); err != nil {
		if closeErr := logFile.Close(); closeErr != nil {
			fmt.Println("警告: 关闭启动日志失败:", closeErr)
		}
		fmt.Println("启动失败:", err)
		os.Exit(1)
	}
	// 子进程已继承自己的句柄副本，父进程这份要关掉，否则每次 start 都漏一个 fd
	if err := logFile.Close(); err != nil {
		fmt.Println("警告: 关闭启动日志失败:", err)
	}
	fmt.Println("✅ 已启动（非 systemd，日志:", logPath+"）")
}

func cliStop() {
	if hasSystemd() {
		if err := runSystemctl("stop"); err != nil {
			fmt.Println("停止失败:", err)
			os.Exit(1)
		}
		fmt.Println("🛑 已停止（systemd）")
		return
	}
	pids := findPanelPIDs()
	if len(pids) == 0 {
		fmt.Println("面板未在运行")
		return
	}
	for _, pid := range pids {
		if err := exec.Command("kill", "-TERM", strconv.Itoa(pid)).Run(); err == nil {
			fmt.Printf("🛑 已向面板进程 %d 发送停止信号\n", pid)
		}
	}
}

func cliRestart() {
	if hasSystemd() {
		if err := runSystemctl("restart"); err != nil {
			fmt.Println("重启失败:", err)
			os.Exit(1)
		}
		fmt.Println("✅ 已重启（systemd）")
		return
	}
	// 先读取旧进程的真实 PANEL_HOME（旧进程还在运行时），
	// 保证重拉的子进程继续使用同一安装目录
	if home := resolveHome(); home != "" {
		if err := os.Setenv("PANEL_HOME", home); err != nil {
			fmt.Println("重启失败: 无法设置 PANEL_HOME:", err)
			os.Exit(1)
		}
	}
	cliStop()
	// 旧进程优雅退出（关 HTTP、停插件、落盘 panel.json）可能远超 800ms，
	// 必须确认旧 PID 真正消失再拉起新进程，避免抢端口或双写数据库。
	if !waitForPanelExit(panelExitTimeout) {
		fmt.Printf("重启失败: 等待旧面板进程退出超时（%s），已取消启动，请检查残留进程\n", panelExitTimeout)
		os.Exit(1)
	}
	cliStart()
}

// waitForPanelExit 轮询等待面板进程全部退出；超时仍有进程存活返回 false。
func waitForPanelExit(timeout time.Duration) bool {
	return waitForPIDsGone(findPanelPIDs, timeout, 200*time.Millisecond)
}

// waitForPIDsGone 使用给定的 PID 获取函数轮询，便于单元测试注入假进程列表。
func waitForPIDsGone(getPIDs func() []int, timeout, interval time.Duration) bool {
	deadline := time.Now().Add(timeout)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if len(getPIDs()) == 0 {
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
		<-ticker.C
	}
}

// runningPanelEnv 从正在运行的面板进程读取其环境变量（PANEL_HOME/LISTEN_ADDR 等），
// 比从二进制位置推导更准确。
func runningPanelEnv() map[string]string {
	pids := findPanelPIDs()
	if len(pids) == 0 {
		return nil
	}
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/environ", pids[0]))
	if err != nil {
		return nil
	}
	env := map[string]string{}
	for _, kv := range strings.Split(string(data), "\x00") {
		if k, v, ok := strings.Cut(kv, "="); ok {
			env[k] = v
		}
	}
	return env
}

// resolveHome 确定安装目录：运行中进程环境 > 自身环境变量 > 二进制位置推导。
func resolveHome() string {
	if env := runningPanelEnv(); env != nil && env["PANEL_HOME"] != "" {
		return env["PANEL_HOME"]
	}
	if home := os.Getenv("PANEL_HOME"); home != "" {
		return home
	}
	exe, err := os.Executable()
	if err == nil {
		if dir := filepath.Dir(filepath.Dir(exe)); filepath.Base(filepath.Dir(exe)) == "bin" {
			return dir
		}
	}
	// 兜底：二进制不在 <安装目录>/bin 布局时，用上次运行留下的标记文件。
	// 只采信看起来是真实面板安装的目录（含 etc/.env），防本地用户伪造标记劫持 root 面板。
	if data, err := os.ReadFile("/tmp/iotapanel-home"); err == nil {
		if home := strings.TrimSpace(string(data)); home != "" {
			if _, err := os.Stat(filepath.Join(home, "etc", ".env")); err == nil {
				return home
			}
		}
	}
	return ""
}

func cliStatus() {
	fmt.Printf("IotaPanel %s\n", config.Version)
	home := resolveHome()
	// 运行中进程的真实监听地址优先
	env := runningPanelEnv()
	listen := ""
	if env != nil {
		listen = env["LISTEN_ADDR"]
	}
	if listen == "" && home != "" {
		// 读 .env 里的监听地址
		if data, err := os.ReadFile(filepath.Join(home, "etc", ".env")); err == nil {
			sc := bufio.NewScanner(strings.NewReader(string(data)))
			for sc.Scan() {
				if k, v, ok := strings.Cut(strings.TrimSpace(sc.Text()), "="); ok && strings.TrimSpace(k) == "LISTEN_ADDR" {
					listen = strings.Trim(strings.TrimSpace(v), `"'`)
				}
			}
		}
	}
	if home != "" {
		fmt.Println("安装目录:", home)
	}
	if listen != "" {
		fmt.Println("监听地址:", listen)
	}
	if hasSystemd() {
		active, _ := exec.Command("systemctl", "is-active", serviceName).Output()
		fmt.Printf("systemd 服务: %s\n", strings.TrimSpace(string(active)))
	}
	pids := findPanelPIDs()
	if len(pids) > 0 {
		fmt.Printf("面板进程: 运行中 (PID %s)\n", strings.Join(intsToStrs(pids), ", "))
		if home != "" {
			if data, err := os.ReadFile(filepath.Join(home, "etc", "port-map.json")); err == nil {
				plugins := 0
				for _, line := range strings.Split(string(data), "\n") {
					if strings.Contains(line, `"port"`) {
						plugins++
					}
				}
				fmt.Printf("运行中插件: %d 个\n", plugins)
			}
		}
	} else {
		fmt.Println("面板进程: 未运行")
	}
}

func cliLog(args []string) {
	n := 100
	if len(args) > 1 && args[1] == "-n" && len(args) > 2 {
		if v, err := strconv.Atoi(args[2]); err == nil && v > 0 {
			n = v
		}
	}
	// 确定安装目录：运行中进程环境 > 自身环境变量 > 二进制位置推导
	home := resolveHome()
	if home == "" {
		fmt.Println("无法确定安装目录，请设置 PANEL_HOME")
		os.Exit(1)
	}
	logPath := filepath.Join(home, "logs", "panel.log")
	data, err := os.ReadFile(logPath)
	if err != nil {
		fmt.Println("日志文件不存在:", logPath)
		os.Exit(1)
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	fmt.Println(strings.Join(lines, "\n"))
}

func intsToStrs(in []int) []string {
	out := make([]string, len(in))
	for i, v := range in {
		out[i] = strconv.Itoa(v)
	}
	return out
}
