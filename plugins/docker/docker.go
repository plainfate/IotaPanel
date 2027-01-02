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

// 本文件是 docker 侧的「纯逻辑层」：命令生成（plan*）、输出解析（parse*）、
// 以及把 docker 的报错翻译成用户能照做的人话。
//
// 为什么单独成文件：设计稿 §1.6 要求「命令生成与执行分离」——
// plan*() 只返回参数、可被单测逐字断言，run 走可替换的 runner；
// 于是开发机（Windows、没有 docker）上也能把这一层测干净，测试里一次真实调用都不会发生。

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

const (
	// maxCmdOutput 是单条 docker 命令允许留在内存里的输出上限。
	// 取 8MB 是因为日志接口对外只承诺 512KB（maxLogBytes），
	// 这里留足余量后仍按「保留尾部」截断——被丢掉的应该是很早以前的行。
	maxCmdOutput = 8 << 20

	// maxLogBytes 是日志接口对外承诺的上限：前端一次最多拿到这么多，避免一条刷屏的容器把浏览器搞死。
	maxLogBytes = 512 << 10

	// probeTTL 是「docker 是否可用」的缓存时间。系统里装完 docker 不必重启插件。
	probeTTL = 30 * time.Second

	// probeTimeout / writeTimeout / pullTimeout / composeTimeout 是各类命令的超时。
	// 拉取镜像单独给 10 分钟：这是设计稿 §5 的硬要求，慢网下拉一个镜像超过 5 分钟很常见。
	probeTimeout   = 5 * time.Second
	writeTimeout   = 60 * time.Second
	pullTimeout    = 10 * time.Minute
	composeTimeout = 5 * time.Minute
)

// runner 抽象「执行一条 docker 命令」，测试里替换成返回预置 JSON 的假实现。
//
// argv 不含可执行文件名：argv[0] 是 docker 子命令（ps / inspect / compose …）。
// 真实实现固定 exec.Command("docker", argv...)，全程不经过 shell，
// 因此参数里出现空格、分号、$() 都只会被当成普通字符串（这也是 §5.2「绝不拼 shell 字符串」的落点）。
type runner interface {
	Run(ctx context.Context, argv []string) (string, error)
}

// errDockerMissing 表示系统里根本没有 docker 命令（不是命令执行失败）。
var errDockerMissing = errors.New("这台机器上找不到 docker 命令（没安装，或不在 PATH 里）")

// errNotFound 是「按 ID/名字找不到对象」的哨兵，由 handler 翻成 404。
var errNotFound = errors.New("找不到这个对象（可能已经被删掉了，刷新一下）")

// execRunner 是 runner 的真实实现。
type execRunner struct{ path string }

func (r execRunner) Run(ctx context.Context, argv []string) (string, error) {
	if len(argv) == 0 {
		return "", errors.New("内部错误：空命令")
	}
	// compose 可能要走独立可执行文件（旧版），其余子命令一律走 docker。
	bin, args := composeExec(argv)
	if bin == "" {
		bin, args = r.path, argv
	}
	if bin == "" {
		return "", errDockerMissing
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	var out tailBuffer
	out.limit = maxCmdOutput
	var errb headBuffer
	errb.limit = 4096
	cmd.Stdout = &out
	cmd.Stderr = &errb
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return out.String(), fmt.Errorf("命令超时或被取消（%s）", ctx.Err())
		}
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return out.String(), dockerError(errb.String(), ee.ExitCode())
		}
		return out.String(), fmt.Errorf("执行 docker 失败: %w", err)
	}
	return out.String(), nil
}

// errNoSuchContainer / errNoSuchImage 让 handler 能用 errors.Is 判断「对象不在了」并回 404，
// 而不是去比对中文错误文案——比对文案的代码会在改一个标点后就悄悄失效。
var (
	errNoSuchContainer = errors.New("找不到这个容器（可能已经被删掉了，刷新一下页面）")
	errNoSuchImage     = errors.New("找不到这个镜像（可能已经被删掉了，刷新一下页面）")
	errNoSuchVolume    = errors.New("找不到这个卷（可能已经被删掉了，刷新一下页面）")
)

// dockerError 把 docker 的 stderr 翻成「照着做就能解决」的中文。
// 认不出来的错误原样保留 docker 的话（截断到 600 字）：吞掉原始信息只会让排查更难。
func dockerError(stderr string, code int) error {
	low := strings.ToLower(stderr)
	switch {
	case strings.Contains(low, "permission denied"):
		return errors.New("当前用户没有 docker 权限（把面板用户加入 docker 组后重启面板，或用 sudo 运行面板）")
	case strings.Contains(low, "cannot connect to the docker daemon"):
		return errors.New("连不上 docker 服务（确认它已经启动：systemctl start docker）")
	case strings.Contains(low, "no such object"), strings.Contains(low, "no such container"):
		return errNoSuchContainer
	case strings.Contains(low, "no such image"):
		return errNoSuchImage
	case strings.Contains(low, "no such volume"):
		return errNoSuchVolume
	case strings.Contains(low, "is being used by"), strings.Contains(low, "volume is in use"),
		strings.Contains(low, "in use by container"):
		return errors.New("还有容器在用它，先处理掉那些容器再删除")
	case strings.Contains(low, "is not a docker command"), strings.Contains(low, "unknown command"):
		return errors.New("这个 docker 版本不支持该子命令（compose 需要 docker-compose-plugin）")
	case strings.Contains(low, "cannot remove a running container"),
		strings.Contains(low, "stop the container before attempting removal"):
		return errors.New("这个容器还在运行，删不掉——请先停止它")
	}
	msg := strings.TrimSpace(stderr)
	if msg == "" {
		msg = "docker 没有给出原因"
	}
	if len(msg) > 600 {
		msg = msg[:600] + "…"
	}
	return fmt.Errorf("docker 执行失败（退出码 %d）：%s", code, msg)
}

// dockerUnavailableReason 把「探测失败」统一说成设计稿要求的那句话，再补上具体原因。
// 用户看到「未安装或当前用户无 docker 权限」时才知道该去装 docker 还是该去加 docker 组。
func dockerUnavailableReason(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, errDockerMissing) {
		return "未安装或当前用户无 docker 权限：这台机器上找不到 docker 命令（Debian/Ubuntu 可 apt install docker.io，或在官网装 docker-ce）"
	}
	return "未安装或当前用户无 docker 权限（" + err.Error() + "）"
}

// tailBuffer 只保留最后 limit 字节。日志是唯一可能刷爆内存的输出，
// 截断时必须留下最新内容——所以保留尾部而不是头部。
type tailBuffer struct {
	buf   []byte
	limit int
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.buf = append(b.buf, p...)
	if len(b.buf) > b.limit {
		b.buf = append([]byte(nil), b.buf[len(b.buf)-b.limit:]...)
	}
	return len(p), nil
}

func (b *tailBuffer) String() string { return string(b.buf) }

// headBuffer 只保留开头 limit 字节，专门接 stderr：报错的关键词都在前面。
type headBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (b *headBuffer) Write(p []byte) (int, error) {
	if remain := b.limit - b.buf.Len(); remain > 0 {
		if len(p) > remain {
			b.buf.Write(p[:remain])
		} else {
			b.buf.Write(p)
		}
	}
	return len(p), nil
}

func (b *headBuffer) String() string { return b.buf.String() }

// ---------- 用户输入的边界校验 ----------
//
// 这些校验是「参数注入」的第一道闸：docker 的参数解析里，以 '-' 开头的值会被当成选项
// （例如 `docker start --privileged`），以 '_' 开头则可能被当成占位符。
// 一律要求首字符是字母或数字，且字符集限定为 docker 本身允许的那些。
var (
	containerRefRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
	imageRefRe     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:/@-]{0,254}$`)
	volumeNameRe   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
	projectNameRe  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)
)

func validContainerRef(ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	if !containerRefRe.MatchString(ref) {
		return "", fmt.Errorf("容器名或 ID 不合法（只允许字母、数字、下划线、点、横线）: %q", ref)
	}
	return ref, nil
}

func validImageRef(ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	if !imageRefRe.MatchString(ref) {
		return "", fmt.Errorf("镜像名不合法（形如 nginx:latest 或 ghcr.io/org/app:v1）: %q", ref)
	}
	return ref, nil
}

func validVolumeName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if !volumeNameRe.MatchString(name) {
		return "", fmt.Errorf("卷名不合法: %q", name)
	}
	return name, nil
}

// ---------- 命令生成（plan*） ----------
//
// 返回值都可以直接交给 runner：argv[0] 是 docker 子命令，后续是参数。
// 之所以把格式化模板写成两个参数（"--format", "{{json .}}"），是为了不经过任何转义处理；
// docker 收到的 argv 里带不带引号是完全不同的东西。

// ---------- 输出解析（parse*） ----------
//
// docker 的 `--format '{{json .}}'` 每条一行 JSON，字段名是 Go 模板里的大驼峰，
// 这里只取用得到的字段；多出来的字段忽略，避免 docker 升级加字段就解析失败。

// ---------- 容器详情的精简 inspect ----------
//
// 只取设计稿 §5.4 列出的字段（名字、镜像、状态、端口、挂载、网络、启动时间）。
// 故意不暴露 Env：容器环境变量里常有密码和 token，日志/页面都不该带出来。
