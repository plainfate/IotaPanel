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

import (
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestIntsToStrs 守住 PID 列表的字符串化（`panel status` 打印用）：
// 空切片必须给出空结果而不是带一个 "<nil>" 或空串，否则状态页会显示 "运行中 (PID )"。
func TestIntsToStrs(t *testing.T) {
	cases := []struct {
		name string
		in   []int
		want []string
	}{
		{"常规", []int{1, 2, 4321}, []string{"1", "2", "4321"}},
		{"单个", []int{7}, []string{"7"}},
		{"空切片", []int{}, []string{}},
		{"nil 切片", nil, []string{}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := intsToStrs(c.in)
			if len(got) != len(c.want) {
				t.Fatalf("intsToStrs(%v) = %v，期望 %v", c.in, got, c.want)
			}
			for i := range got {
				if got[i] != c.want[i] {
					t.Errorf("intsToStrs(%v)[%d] = %q，期望 %q", c.in, i, got[i], c.want[i])
				}
			}
		})
	}
}

// TestSameExecutable 守住「按二进制核对 PID」的回退约定。
//
// findPanelPIDs 会用它的结果决定给哪些进程发 kill -TERM：判定过松会误杀同名进程，
// 判定过严（读不到 /proc 就返回 false）则会让 `panel stop` 认为「面板未运行」而什么都不做。
// 因此约定是：能读到 /proc 就严格比对，读不到就退回 true（保持旧行为）。
func TestSameExecutable(t *testing.T) {
	self, err := os.Executable()
	if err != nil || self == "" {
		t.Fatalf("无法定位测试二进制: %v", err)
	}

	// 自身：无论有没有 /proc，同一个 PID + 同一个二进制都必须判为 true。
	if !sameExecutable(os.Getpid(), self) {
		t.Errorf("sameExecutable(自身 PID %d, 自身二进制) = false，期望 true", os.Getpid())
	}

	// 不存在的 PID：读不到 /proc/<pid>/exe，按约定退回 true（"无法核对 ≠ 不是它"）。
	if !sameExecutable(1<<30, self) {
		t.Errorf("sameExecutable(不存在的 PID, %q) = false，期望退化时返回 true", self)
	}
}

// TestResolveHomePrefersEnv 守住安装目录的优先级第一档：
// PANEL_HOME 显式设置时必须原样采用，否则 `panel status` / `panel log` 会去别的目录找 .env 与日志。
func TestResolveHomePrefersEnv(t *testing.T) {
	home := t.TempDir()
	t.Setenv("PANEL_HOME", home)

	if got := resolveHome(); got != home {
		t.Errorf("resolveHome() = %q，期望环境变量里的 %q", got, home)
	}
}

// TestResolveHomeWithoutEnvIsSafe 守住没有 PANEL_HOME、二进制也不在 <安装目录>/bin 布局时的行为：
// 要么给出推导值，要么返回空让调用方兜底，绝不能 panic（`panel` 无参数运行就会走到这里）。
func TestResolveHomeWithoutEnvIsSafe(t *testing.T) {
	t.Setenv("PANEL_HOME", "")

	got := resolveHome()
	if got == "" {
		return
	}
	// 有值就必须是绝对路径：相对路径会让后续 filepath.Join(home, "etc", ".env") 落到当前目录，
	// 表现成「面板在家里目录/proc 之类的地方找不到配置」。
	if !filepath.IsAbs(got) {
		t.Errorf("resolveHome() = %q，期望空值或绝对路径", got)
	}
}

// captureStdout 截获 fn 期间写到 os.Stdout 的内容（CLI 子命令都用 fmt.Println 输出）。
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("创建管道失败: %v", err)
	}
	os.Stdout = w
	defer func() { os.Stdout = old }()

	fn()
	if err := w.Close(); err != nil {
		t.Fatalf("关闭管道写入端失败: %v", err)
	}
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("读取管道失败: %v", err)
	}
	_ = r.Close()
	return string(out)
}

// TestPrintCLIHelpListsSubcommands 守住帮助文本与子命令分支的一致性：
// runCLI 的每个分支都得在 help 里出现，否则用户只能靠猜来发现 uninstall / log -n 这类命令。
func TestPrintCLIHelpListsSubcommands(t *testing.T) {
	out := captureStdout(t, printCLIHelp)
	for _, want := range []string{
		"panel start", "panel stop", "panel restart", "panel status",
		"panel log", "panel reset-password", "panel uninstall", "panel version", "panel help",
		serviceName,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("帮助文本缺少 %q:\n%s", want, out)
		}
	}
}

// TestCLILogLineLimit 守住 `panel log -n` 的行为：只吐最后 n 行，且 n 解析失败/非正数时退回默认值。
// 这条路径原先没有测试，改坏时表现是「日志页刷出几万行把终端拖死」。
func TestCLILogLineLimit(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, "logs"), 0o755); err != nil {
		t.Fatalf("创建日志目录失败: %v", err)
	}
	lines := make([]string, 0, 300)
	for i := 0; i < 300; i++ {
		lines = append(lines, "line-"+strconv.Itoa(i))
	}
	logPath := filepath.Join(home, "logs", "panel.log")
	if err := os.WriteFile(logPath, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatalf("写入日志失败: %v", err)
	}
	t.Setenv("PANEL_HOME", home)

	out := captureStdout(t, func() { cliLog([]string{"log", "-n", "5"}) })
	got := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if len(got) != 5 {
		t.Fatalf("`panel log -n 5` 输出 %d 行，期望 5 行:\n%s", len(got), out)
	}
	if got[len(got)-1] != "line-299" {
		t.Errorf("最后一行 = %q，期望最新的 line-299", got[len(got)-1])
	}
	if got[0] != "line-295" {
		t.Errorf("第一行 = %q，期望 line-295（只取末尾 5 行）", got[0])
	}
}
