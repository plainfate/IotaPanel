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
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// TestCappedBufferTruncates 输出上限：超出部分丢弃并标记截断，但不能让子进程收到短写。
func TestCappedBufferTruncates(t *testing.T) {
	b := &cappedBuffer{max: 8}
	if n, err := b.Write([]byte("0123456789")); err != nil || n != 10 {
		t.Fatalf("Write should report full length, got n=%d err=%v", n, err)
	}
	if b.buf.String() != "01234567" || !b.truncated {
		t.Fatalf("buffer should keep first 8 bytes, got %q truncated=%v", b.buf.String(), b.truncated)
	}
	if n, err := b.Write([]byte("abc")); err != nil || n != 3 {
		t.Fatalf("write past cap should still succeed, got n=%d err=%v", n, err)
	}
	if b.buf.Len() != 8 {
		t.Fatalf("buffer must not grow past cap, len=%d", b.buf.Len())
	}
}

// TestRunOutputTimeout 卡死的命令必须被超时杀掉，否则插件进程会被拖住。
func TestRunOutputTimeout(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.CommandContext(ctx, "cmd", "/c", "ping -n 6 127.0.0.1 >nul")
	} else {
		cmd = exec.CommandContext(ctx, "sh", "-c", "sleep 5")
	}
	start := time.Now()
	_, err := runOutput(ctx, cmd)
	if err == nil || !strings.Contains(err.Error(), "命令超时") {
		t.Fatalf("expected timeout error, got %v", err)
	}
	if d := time.Since(start); d > 4*time.Second {
		t.Fatalf("timeout not enforced, took %s", d)
	}
}

// TestShellCommandPlatform 按平台选 shell：Windows 没有 sh，必须落到 cmd。
func TestShellCommandPlatform(t *testing.T) {
	cmd := shellCommand(context.Background(), "echo hi")
	want := "sh"
	if runtime.GOOS == "windows" {
		want = "cmd"
	}
	if base := strings.ToLower(filepath.Base(cmd.Path)); !strings.Contains(base, want) {
		t.Fatalf("unexpected shell %q for %s", base, runtime.GOOS)
	}
}

// TestReadLogTail 日志只按尾部定长读取：大文件不能整读，缺文件要给友好提示。
func TestReadLogTail(t *testing.T) {
	path := filepath.Join(t.TempDir(), "panel.log")

	// 文件不存在：正常状态（还没写过日志），返回说明而不是内部错误
	out, err := readLogTail(path, 80)
	if err != nil || !strings.Contains(out, "尚不存在") {
		t.Fatalf("缺文件应返回友好提示，got %q err=%v", out, err)
	}

	// 小文件：全部返回，末尾换行不带进结果
	if err := os.WriteFile(path, []byte("a\nb\nc\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err = readLogTail(path, 80)
	if err != nil || out != "a\nb\nc" {
		t.Fatalf("小文件应整份返回，got %q err=%v", out, err)
	}

	// 空文件：同样是「还没写过日志」
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err = readLogTail(path, 80); err != nil || !strings.Contains(out, "为空") {
		t.Fatalf("空文件应返回友好提示，got %q err=%v", out, err)
	}

	// 大文件（> maxLogTailBytes）：只返回最后 want 行，且不含被截断的残行
	var big bytes.Buffer
	const total = 20000
	for i := 1; i <= total; i++ {
		fmt.Fprintf(&big, "line-%06d-%s\n", i, strings.Repeat("x", 40))
	}
	if int64(big.Len()) <= maxLogTailBytes {
		t.Fatalf("测试数据必须超过 %d 字节，实际 %d", maxLogTailBytes, big.Len())
	}
	if err := os.WriteFile(path, big.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err = readLogTail(path, 80)
	if err != nil {
		t.Fatalf("读大文件失败: %v", err)
	}
	lines := strings.Split(out, "\n")
	if len(lines) != 80 {
		t.Fatalf("应返回 80 行，实际 %d 行", len(lines))
	}
	wantLast := fmt.Sprintf("line-%06d-%s", total, strings.Repeat("x", 40))
	if lines[len(lines)-1] != wantLast {
		t.Fatalf("最后一行应是 %q，实际 %q", wantLast, lines[len(lines)-1])
	}
	wantFirst := fmt.Sprintf("line-%06d-%s", total-79, strings.Repeat("x", 40))
	if lines[0] != wantFirst {
		t.Fatalf("首行应是 %q，实际 %q", wantFirst, lines[0])
	}
	if strings.Contains(out, "line-000001-") {
		t.Fatalf("不应读到文件开头的内容")
	}
	// lines 参数非法时退回默认 80 行
	out, err = readLogTail(path, 0)
	if err != nil || len(strings.Split(out, "\n")) != 80 {
		t.Fatalf("lines<=0 应退回默认值，got %d 行 err=%v", len(strings.Split(out, "\n")), err)
	}
}

// TestTrimHomePath 对外的错误串里不能出现 PANEL_HOME 绝对路径。
func TestTrimHomePath(t *testing.T) {
	home := filepath.Join(string(filepath.Separator)+"srv", "panel")
	abs := filepath.Join(home, "etc", "panel.json")
	got := trimHomePath(home, "读取失败: open "+abs+": permission denied")
	if strings.Contains(got, home) {
		t.Fatalf("仍包含 PANEL_HOME: %s", got)
	}
	if !strings.Contains(got, filepath.Join("etc", "panel.json")) {
		t.Fatalf("应保留相对路径 etc/panel.json: %s", got)
	}
	// 正斜杠写法（手填 PANEL_HOME）同样要裁掉
	if got := trimHomePath("/srv/panel", "open /srv/panel/logs/panel.log: denied"); strings.Contains(got, "/srv/panel") {
		t.Fatalf("正斜杠写法也应裁剪: %s", got)
	}
	// 末尾裸路径（例如「请先在 /srv/panel 配置」）
	if got := trimHomePath("/srv/panel", "请先在 /srv/panel"); strings.Contains(got, "/srv/panel") {
		t.Fatalf("裸路径也应裁剪: %s", got)
	}
	// 同级目录不能被误裁
	if got := trimHomePath("/srv/panel", "/srv/panel2/x"); got != "/srv/panel2/x" {
		t.Fatalf("同级目录被误裁: %s", got)
	}
	// 边界输入不能 panic
	if got := trimHomePath("", "x"); got != "x" {
		t.Fatalf("空 home 应原样返回: %q", got)
	}
	if got := trimHomePath("/srv/panel", ""); got != "" {
		t.Fatalf("空串应原样返回: %q", got)
	}
}

// TestPrepareCommandWiresKill ctx 到期必须走「杀整棵进程树」，不能退回只杀 shell。
func TestPrepareCommandWiresKill(t *testing.T) {
	cmd := shellCommand(context.Background(), "echo hi")
	prepareCommand(cmd)
	if cmd.Cancel == nil {
		t.Fatalf("prepareCommand 必须接管 ctx 取消后的进程回收")
	}
	// 尚无进程时调用不能 panic（超时可能早于 Start，或 Start 失败）
	killCommandTree(cmd)
}
