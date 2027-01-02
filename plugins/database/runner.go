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

package plugin

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
)

// execRequest 描述一条要执行的系统命令。
//
// 命令名与参数一律以「可执行文件 + []string」的形式传递，绝不经过 shell：
// 用户输入（库名、SQL、连接字段）只能落到某个参数值里，永远不会被解释成命令片段。
// Stdin 用来喂 SQL 与恢复用的 gzip 流——把 SQL 放在 stdin 而不是 -e 参数里，
// 是为了让它不出现在进程命令行（同机其它用户 ps 就能看到 -e 后面的内容）。
type execRequest struct {
	Name  string
	Args  []string
	Stdin io.Reader
	// Env 是附加环境变量（KEY=VALUE）。只用于 apt-get 这类需要 DEBIAN_FRONTEND 的场景。
	Env []string
	// MaxStdout 限制收进内存的 stdout 字节数（0 = 不限）。
	// 一条 SELECT * 的结果可能远大于面板进程该占的内存，超限就截断并标记。
	MaxStdout int
}

// execResult 是一条命令的结束状态。
//
// ExitCode 非 0 表示「命令自己失败」，而 Run/Stream 返回的 error 只表示「根本没跑起来」
// （找不到可执行文件、被信号打断等）。两者混在一起会让「apt 返回 100」被当成插件内部错误。
type execResult struct {
	Stdout   []byte
	Stderr   []byte
	ExitCode int
	// Truncated 表示 stdout 因为 MaxStdout 上限被截断。
	Truncated bool
}

// runner 抽象「查可执行文件」与「执行外部命令」。
//
// 本插件的目标是 Linux 服务器，但开发与测试机是 Windows，没有 mysql/mysqldump/systemctl/apt-get。
// 把执行层抽成接口后，测试只验证「生成了什么命令」，永远不真的执行安装/启停/备份——
// 这既是可测性的前提，也是「跑测试不会弄坏一台真机器」的前提。
type runner interface {
	LookPath(name string) (string, bool)
	Run(ctx context.Context, req execRequest) (execResult, error)
	// Stream 把命令 stdout 直接写进 out：备份要边导边 gzip 边落盘，
	// 整库结果先读进内存再写文件会在几十 GB 的库上直接把面板进程打爆。
	Stream(ctx context.Context, req execRequest, out io.Writer) (execResult, error)
}

// execRunner 是真正执行命令的实现。
type execRunner struct{}

func (execRunner) LookPath(name string) (string, bool) {
	p, err := exec.LookPath(name)
	if err != nil {
		return "", false
	}
	return p, true
}

func (r execRunner) Run(ctx context.Context, req execRequest) (execResult, error) {
	var stderr bytes.Buffer
	stdout := &stdoutBuffer{limit: req.MaxStdout}
	res, err := r.exec(ctx, req, stdout, &stderr)
	res.Stdout = stdout.Bytes()
	res.Truncated = stdout.truncated
	res.Stderr = stderr.Bytes()
	return res, err
}

// stdoutBuffer 是带上限的 stdout 收集器。
type stdoutBuffer struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (b *stdoutBuffer) Write(p []byte) (int, error) {
	if b.limit <= 0 {
		return b.buf.Write(p)
	}
	remain := b.limit - b.buf.Len()
	if remain <= 0 {
		b.truncated = true
		return len(p), nil // 吞掉多余数据但报告写成功，避免命令因 EPIPE 提前失败
	}
	if len(p) > remain {
		b.buf.Write(p[:remain])
		b.truncated = true
		return len(p), nil
	}
	return b.buf.Write(p)
}

func (b *stdoutBuffer) Bytes() []byte { return b.buf.Bytes() }

func (r execRunner) Stream(ctx context.Context, req execRequest, out io.Writer) (execResult, error) {
	var stderr bytes.Buffer
	res, err := r.exec(ctx, req, out, &stderr)
	res.Stderr = stderr.Bytes()
	return res, err
}

func (r execRunner) exec(ctx context.Context, req execRequest, stdout, stderr io.Writer) (execResult, error) {
	cmd := exec.CommandContext(ctx, req.Name, req.Args...)
	cmd.Stdin = req.Stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if len(req.Env) > 0 {
		cmd.Env = append(os.Environ(), req.Env...)
	}
	err := cmd.Run()
	res := execResult{}
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			// 退出码不是 0：命令跑了但失败（apt 缺包、mysql 认证失败…），交给调用方读 stderr
			res.ExitCode = ee.ExitCode()
			if res.ExitCode == 0 {
				res.ExitCode = 1
			}
			return res, nil
		}
		return res, fmt.Errorf("执行 %s 失败: %w", filepath.Base(req.Name), err)
	}
	return res, nil
}
