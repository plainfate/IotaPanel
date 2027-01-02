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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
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
