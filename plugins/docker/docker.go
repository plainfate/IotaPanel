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

// 本文件是 docker 侧的「纯逻辑层」：命令生成（plan*）、输出解析（parse*）、
// 以及把 docker 的报错翻译成用户能照做的人话。
//
// 为什么单独成文件：设计稿 §1.6 要求「命令生成与执行分离」——
// plan*() 只返回参数、可被单测逐字断言，run 走可替换的 runner；
// 于是开发机（Windows、没有 docker）上也能把这一层测干净，测试里一次真实调用都不会发生。

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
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

func planVersion() []string {
	return []string{"version", "--format", "{{.Server.Version}}"}
}

// planPS 列出容器。--no-trunc 是为了拿到完整 ID：删除时用截断 ID 会有歧义。
func planPS(all bool) []string {
	argv := []string{"ps"}
	if all {
		argv = append(argv, "--all")
	}
	return append(argv, "--no-trunc", "--format", "{{json .}}")
}

func planInspect(ref string) ([]string, error) {
	ref, err := validContainerRef(ref)
	if err != nil {
		return nil, err
	}
	return []string{"inspect", "--format", "{{json .}}", ref}, nil
}

func planLogs(ref string, tail int) ([]string, error) {
	ref, err := validContainerRef(ref)
	if err != nil {
		return nil, err
	}
	if tail <= 0 {
		tail = 200
	}
	return []string{"logs", "--tail", strconv.Itoa(tail), "--timestamps", ref}, nil
}

// planContainerAction 生成 start / stop / restart。
func planContainerAction(action, ref string) ([]string, error) {
	switch action {
	case "start", "stop", "restart":
	default:
		return nil, fmt.Errorf("不支持的容器操作: %q", action)
	}
	ref, err := validContainerRef(ref)
	if err != nil {
		return nil, err
	}
	return []string{action, ref}, nil
}

// planRemoveContainer 故意不带 -f：强制删除运行中的容器等于绕过「先停止」这一步，
// 而 rm -f 之后容器里没落盘的数据就没了，中间没有任何可逆的环节。
func planRemoveContainer(ref string) ([]string, error) {
	ref, err := validContainerRef(ref)
	if err != nil {
		return nil, err
	}
	return []string{"rm", ref}, nil
}

func planImages() []string {
	return []string{"images", "--no-trunc", "--format", "{{json .}}"}
}

func planPull(ref string) ([]string, error) {
	ref, err := validImageRef(ref)
	if err != nil {
		return nil, err
	}
	return []string{"pull", ref}, nil
}

func planRemoveImage(ref string) ([]string, error) {
	ref, err := validImageRef(ref)
	if err != nil {
		return nil, err
	}
	return []string{"rmi", ref}, nil
}

func planVolumes() []string {
	return []string{"volume", "ls", "--format", "{{json .}}"}
}

func planRemoveVolume(name string) ([]string, error) {
	name, err := validVolumeName(name)
	if err != nil {
		return nil, err
	}
	return []string{"volume", "rm", name}, nil
}

func planNetworks() []string {
	return []string{"network", "ls", "--format", "{{json .}}"}
}

func planDiskUsage() []string {
	return []string{"system", "df", "--format", "{{json .}}"}
}

// composeSubcmd 是 compose 在 argv 里的第一段。
const composeSubcmd = "compose"

// 这台机器上的 compose 属于哪种形态，启动时探测一次（见 detectCompose）。
//
// 为什么必须探测：20.10 时代的发行版（比如 174 上的 Armbian）只装了 Python 版
// docker-compose 这个独立可执行文件，`docker compose` 会直接回 "is not a docker command"；
// 而新系统又常常只有 v2 插件、没有 v1。面板两种都得能用，不能只认自己开发机那一种。
const (
	composeV2 = iota // docker compose ...（docker-compose-plugin）
	composeV1        // docker-compose ...（独立可执行文件）
)

// 这两项由启动时的探测写入，之后只读；但测试会临时改写它们，
// 而 compose 任务跑在后台协程里 —— 与 home 同理，读写都要过锁，否则 -race 会报。
var (
	composeMu     sync.RWMutex
	composeKind   = composeV2
	composeV1Path string
)

// setComposeCmd 记录「compose 怎么调」；只该在启动或测试里调用。
func setComposeCmd(kind int, v1Path string) {
	composeMu.Lock()
	defer composeMu.Unlock()
	composeKind, composeV1Path = kind, v1Path
}

// currentCompose 返回当前 compose 形态（并发安全）。
func currentCompose() (int, string) {
	composeMu.RLock()
	defer composeMu.RUnlock()
	return composeKind, composeV1Path
}

// composeProbeTimeout 是探测 compose 形态的超时：只是跑一次 `version`，不该拖住启动。
const composeProbeTimeout = 5 * time.Second

// composeExec 决定 compose 这条命令到底怎么落地：
//   - 返回空 bin：按原样交给 docker 执行（v2：`docker compose …`）
//   - 返回非空 bin：改用这个可执行文件，并去掉 argv 开头的 "compose"（v1：`docker-compose …`）
//
// 抽成纯函数，是为了能直接断言「同一份 plan 在两种机器上分别落到哪条命令」，
// 不必真的去装一份 docker-compose。
func composeExec(argv []string) (bin string, args []string) {
	kind, v1Path := currentCompose()
	if kind == composeV1 && v1Path != "" && len(argv) > 0 && argv[0] == composeSubcmd {
		return v1Path, argv[1:]
	}
	return "", argv
}

// detectCompose 探测这台机器上的 compose 属于哪种形态，返回 (kind, v1 可执行文件路径)。
//
// 探测不到就按 v2 处理：让用户看到 docker 自己那句「不支持 compose」的报错，
// 而不是我们凭空猜一个形态、把真实原因盖掉。
func detectCompose(dockerPath string) (int, string) {
	probe := func(bin string, args ...string) bool {
		if bin == "" {
			return false
		}
		ctx, cancel := context.WithTimeout(context.Background(), composeProbeTimeout)
		defer cancel()
		return exec.CommandContext(ctx, bin, args...).Run() == nil
	}
	v1Path, v1Err := exec.LookPath("docker-compose")
	v2OK := probe(dockerPath, composeSubcmd, "version")
	v1OK := v1Err == nil && probe(v1Path, "version")
	// 探测结果必须留痕：用户报「compose 用不了」时，第一件事就是看这行到底选了哪个。
	log.Printf("[%s] compose 探测: docker=%q(v2=%v)；docker-compose=%q(v1=%v, lookpath=%v)",
		pluginName, dockerPath, v2OK, v1Path, v1OK, v1Err)
	if v2OK {
		return composeV2, ""
	}
	if v1OK {
		return composeV1, v1Path
	}
	return composeV2, ""
}

// planCompose 生成 compose 的 argv（第一段固定是 compose，怎么落地由 execRunner.resolve 决定）。
// file 只能来自 resolveComposeProject 的白名单解析结果，不接受用户原串。
func planCompose(file string, args ...string) []string {
	argv := make([]string, 0, 2+len(args)+1)
	argv = append(argv, composeSubcmd, "-f", file)
	return append(argv, args...)
}

func planComposePS(file string) []string {
	return planCompose(file, "ps", "--all", "--format", "json")
}

// planComposeAction 生成 compose 的三个项目级动作。
// down 不带 -v：卷默认保留，这是「误点 down 不至于丢数据库」的底线。
func planComposeAction(file, action string) ([]string, error) {
	switch action {
	case "up":
		return planCompose(file, "up", "-d"), nil
	case "down":
		return planCompose(file, "down"), nil
	case "restart":
		return planCompose(file, "restart"), nil
	}
	return nil, fmt.Errorf("不支持的 compose 操作: %q", action)
}

// displayCommand 把 argv 拼成给人看的一行（仅用于确认弹窗与审计，永远不拿它去执行）。
func displayCommand(argv []string) string {
	// 确认弹窗里要显示这台机器上「真正会执行」的那条命令：
	// 只有旧版 compose 时写 docker compose 会骗人，用户照着敲是跑不通的。
	if bin, args := composeExec(argv); bin != "" {
		return "docker-compose " + strings.Join(args, " ")
	}
	return "docker " + strings.Join(argv, " ")
}

// ---------- 输出解析（parse*） ----------
//
// docker 的 `--format '{{json .}}'` 每条一行 JSON，字段名是 Go 模板里的大驼峰，
// 这里只取用得到的字段；多出来的字段忽略，避免 docker 升级加字段就解析失败。

type psRow struct {
	ID        string `json:"ID"`
	Names     string `json:"Names"`
	Image     string `json:"Image"`
	State     string `json:"State"`
	Status    string `json:"Status"`
	Ports     string `json:"Ports"`
	CreatedAt string `json:"CreatedAt"`
	Mounts    string `json:"Mounts"`
	Networks  string `json:"Networks"`
}

// Container 是容器列表里的一行。
type Container struct {
	ID         string `json:"id"`
	ShortID    string `json:"short_id"`
	Name       string `json:"name"`
	Image      string `json:"image"`
	State      string `json:"state"`
	Status     string `json:"status"`
	Ports      string `json:"ports"`
	PortsHuman string `json:"ports_human"`
	Created    string `json:"created"`

	// mounts / networks 不对外暴露，只用来推算「哪些卷、哪些网络正被使用」——
	// docker volume ls 本身不告诉你在用情况，靠容器列表倒推比逐个 inspect 便宜得多。
	mounts   string
	networks string
}

func (c Container) running() bool { return c.State == "running" }

// parseContainers 解析 `docker ps --format '{{json .}}'` 的逐行输出。
func parseContainers(out string) ([]Container, error) {
	var list []Container
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var row psRow
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			return nil, fmt.Errorf("解析容器列表失败（这一行不是合法 JSON）: %s", truncateForErr(line))
		}
		name := row.Names
		if i := strings.IndexByte(name, ','); i >= 0 {
			name = name[:i]
		}
		list = append(list, Container{
			ID:         row.ID,
			ShortID:    shortID(row.ID),
			Name:       strings.TrimSpace(name),
			Image:      row.Image,
			State:      row.State,
			Status:     row.Status,
			Ports:      row.Ports,
			PortsHuman: humanPorts(row.Ports),
			Created:    row.CreatedAt,
			mounts:     row.Mounts,
			networks:   row.Networks,
		})
	}
	return list, nil
}

func shortID(id string) string {
	id = strings.TrimPrefix(id, "sha256:")
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

// humanPorts 把 "0.0.0.0:8080->80/tcp, :::8080->80/tcp" 压成 "8080→80/tcp"：
// 同一条映射 docker 会同时给 IPv4 与 IPv6 两行，直接展示会让人以为开了两个端口。
func humanPorts(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	var out []string
	seen := make(map[string]bool, 4)
	for _, part := range strings.Split(raw, ",") {
		item := strings.TrimSpace(part)
		if item == "" {
			continue
		}
		if i := strings.Index(item, "->"); i >= 0 {
			left, right := item[:i], item[i+2:]
			for _, prefix := range []string{"0.0.0.0:", "[::]:", ":::"} {
				left = strings.TrimPrefix(left, prefix)
			}
			item = left + "→" + right
		}
		if seen[item] {
			continue
		}
		seen[item] = true
		out = append(out, item)
	}
	return strings.Join(out, "，")
}

// usedVolumes 从容器列表里倒推「哪些具名卷正被挂载」。
// / 开头的项是 bind mount（宿主机目录），不是卷，跳过。
func usedVolumes(containers []Container) map[string]bool {
	used := make(map[string]bool, len(containers))
	for _, c := range containers {
		for _, item := range strings.Split(c.mounts, ",") {
			item = strings.TrimSpace(item)
			if item == "" || strings.HasPrefix(item, "/") {
				continue
			}
			name := item
			if i := strings.IndexByte(item, ':'); i >= 0 {
				name = item[:i]
			}
			if name != "" {
				used[name] = true
			}
		}
	}
	return used
}

// networksInUse 统计每个网络上有多少个容器（docker network ls 不提供这个数字）。
func networksInUse(containers []Container) map[string]int {
	count := make(map[string]int, 4)
	for _, c := range containers {
		for _, n := range strings.Split(c.networks, ",") {
			n = strings.TrimSpace(n)
			if n == "" {
				continue
			}
			count[n]++
		}
	}
	return count
}

type imgRow struct {
	ID         string `json:"ID"`
	Repository string `json:"Repository"`
	Tag        string `json:"Tag"`
	Size       string `json:"Size"`
	CreatedAt  string `json:"CreatedAt"`
}

// Image 是镜像列表里的一行。dangling（悬空镜像）没有仓库名和标签，rmi 只能用 ID。
type Image struct {
	ID       string `json:"id"`
	ShortID  string `json:"short_id"`
	RepoTag  string `json:"repo_tag"`
	Size     string `json:"size"`
	Created  string `json:"created"`
	Dangling bool   `json:"dangling"`
}

func parseImages(out string) ([]Image, error) {
	var list []Image
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var row imgRow
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			return nil, fmt.Errorf("解析镜像列表失败（这一行不是合法 JSON）: %s", truncateForErr(line))
		}
		dangling := row.Repository == "<none>" || row.Tag == "<none>"
		repoTag := row.Repository + ":" + row.Tag
		if dangling {
			repoTag = "<none>:<none>"
		}
		list = append(list, Image{
			ID:       row.ID,
			ShortID:  shortID(strings.TrimPrefix(row.ID, "sha256:")),
			RepoTag:  repoTag,
			Size:     row.Size,
			Created:  row.CreatedAt,
			Dangling: dangling,
		})
	}
	return list, nil
}

type volRow struct {
	Name       string `json:"Name"`
	Driver     string `json:"Driver"`
	Mountpoint string `json:"Mountpoint"`
}

// Volume 是卷列表里的一行。InUse 由容器列表倒推，用于「只允许删未使用卷」这条硬规则。
type Volume struct {
	Name       string `json:"name"`
	Driver     string `json:"driver"`
	Mountpoint string `json:"mountpoint"`
	InUse      bool   `json:"in_use"`
}

func parseVolumes(out string) ([]Volume, error) {
	var list []Volume
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var row volRow
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			return nil, fmt.Errorf("解析卷列表失败（这一行不是合法 JSON）: %s", truncateForErr(line))
		}
		list = append(list, Volume{Name: row.Name, Driver: row.Driver, Mountpoint: row.Mountpoint})
	}
	return list, nil
}

type netRow struct {
	ID     string `json:"ID"`
	Name   string `json:"Name"`
	Driver string `json:"Driver"`
	Scope  string `json:"Scope"`
}

// Network 是网络列表里的一行（只读）。Containers 是挂在这个网络上的容器数。
type Network struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Driver     string `json:"driver"`
	Scope      string `json:"scope"`
	Containers int    `json:"containers"`
}

func parseNetworks(out string) ([]Network, error) {
	var list []Network
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var row netRow
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			return nil, fmt.Errorf("解析网络列表失败（这一行不是合法 JSON）: %s", truncateForErr(line))
		}
		list = append(list, Network{ID: shortID(row.ID), Name: row.Name, Driver: row.Driver, Scope: row.Scope})
	}
	return list, nil
}

type dfRow struct {
	Type        string `json:"Type"`
	TotalCount  string `json:"TotalCount"`
	Active      string `json:"Active"`
	Size        string `json:"Size"`
	Reclaimable string `json:"Reclaimable"`
}

// DiskRow 是 `docker system df` 的一行（镜像/容器/卷/构建缓存各一行）。
type DiskRow struct {
	Type        string `json:"type"`
	TotalCount  string `json:"total_count"`
	Active      string `json:"active"`
	Size        string `json:"size"`
	Reclaimable string `json:"reclaimable"`
}

// parseDiskUsage 解析 docker system df，并把各行的 Size 累加成总占用。
func parseDiskUsage(out string) ([]DiskRow, int64, error) {
	var rows []DiskRow
	var total int64
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var row dfRow
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			return nil, 0, fmt.Errorf("解析磁盘占用失败（这一行不是合法 JSON）: %s", truncateForErr(line))
		}
		rows = append(rows, DiskRow{
			Type: row.Type, TotalCount: row.TotalCount, Active: row.Active,
			Size: row.Size, Reclaimable: row.Reclaimable,
		})
		if n, ok := parseSize(row.Size); ok {
			total += n
		}
	}
	return rows, total, nil
}

// parseSize 解析 docker 的尺寸写法（"3.9GB"、"120MB"、"0B"、"1.055GB"）。
// 注意按后缀从长到短匹配：先判 "B" 会把 "GB" 也吃掉。
func parseSize(s string) (int64, bool) {
	t := strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(s), " ", ""))
	if t == "" || t == "N/A" {
		return 0, false
	}
	units := []struct {
		suffix string
		mult   int64
	}{
		{"TIB", 1 << 40}, {"GIB", 1 << 30}, {"MIB", 1 << 20}, {"KIB", 1 << 10},
		{"TB", 1 << 40}, {"GB", 1 << 30}, {"MB", 1 << 20}, {"KB", 1 << 10},
		{"B", 1},
	}
	mult := int64(1)
	for _, u := range units {
		if strings.HasSuffix(t, u.suffix) {
			mult = u.mult
			t = strings.TrimSuffix(t, u.suffix)
			break
		}
	}
	f, err := strconv.ParseFloat(strings.TrimSpace(t), 64)
	if err != nil {
		return 0, false
	}
	return int64(f * float64(mult)), true
}

// formatBytes 把字节数说成人话，用于「磁盘占用」与日志截断提示。
func formatBytes(n int64) string {
	const k = 1024.0
	f := float64(n)
	switch {
	case f >= k*k*k*k:
		return fmt.Sprintf("%.1f TB", f/(k*k*k*k))
	case f >= k*k*k:
		return fmt.Sprintf("%.1f GB", f/(k*k*k))
	case f >= k*k:
		return fmt.Sprintf("%.0f MB", f/(k*k))
	case f >= k:
		return fmt.Sprintf("%.0f KB", f/k)
	}
	return fmt.Sprintf("%d B", n)
}

// capTail 把日志截到 limit 字节以内，并明确告诉用户「被截断了」。
// 静默截断最坑：人会以为容器就输出到这里，排查时白忙一场。
func capTail(s string, limit int) (string, bool) {
	return capTailLabel(s, limit, "日志")
}

// capTailLabel 与 capTail 同义，label 用于区分「日志」和「任务输出」。
func capTailLabel(s string, limit int, label string) (string, bool) {
	if len(s) <= limit {
		return s, false
	}
	head := len(s) - limit
	// 尽量从整行开始，别让第一条日志只剩半句
	if i := strings.IndexByte(s[head:], '\n'); i >= 0 && head+i+1 < len(s) {
		head += i + 1
	}
	marker := fmt.Sprintf("…（%s过长，只显示最后 %s，已截断）\n", label, formatBytes(int64(len(s)-head)))
	return marker + s[head:], true
}

func truncateForErr(s string) string {
	if len(s) > 200 {
		return s[:200] + "…"
	}
	return s
}

// ---------- 容器详情的精简 inspect ----------
//
// 只取设计稿 §5.4 列出的字段（名字、镜像、状态、端口、挂载、网络、启动时间）。
// 故意不暴露 Env：容器环境变量里常有密码和 token，日志/页面都不该带出来。

type inspectRaw struct {
	ID      string `json:"Id"`
	Name    string `json:"Name"`
	Image   string `json:"Image"`
	Created string `json:"Created"`
	State   struct {
		Status     string `json:"Status"`
		Running    bool   `json:"Running"`
		StartedAt  string `json:"StartedAt"`
		FinishedAt string `json:"FinishedAt"`
	} `json:"State"`
	Config struct {
		Image      string   `json:"Image"`
		Cmd        []string `json:"Cmd"`
		Entrypoint []string `json:"Entrypoint"`
	} `json:"Config"`
	HostConfig struct {
		RestartPolicy struct {
			Name string `json:"Name"`
		} `json:"RestartPolicy"`
	} `json:"HostConfig"`
	Mounts []struct {
		Type        string `json:"Type"`
		Name        string `json:"Name"`
		Source      string `json:"Source"`
		Destination string `json:"Destination"`
		Mode        string `json:"Mode"`
		RW          bool   `json:"RW"`
	} `json:"Mounts"`
	NetworkSettings struct {
		Ports    map[string][]portBind `json:"Ports"`
		Networks map[string]struct {
			IPAddress string `json:"IPAddress"`
		} `json:"Networks"`
	} `json:"NetworkSettings"`
}

// portBind 是 docker inspect 里的一条端口绑定（注意 docker 自己把 HostIP 写成了 HostIp）。
type portBind struct {
	HostIP   string `json:"HostIp"`
	HostPort string `json:"HostPort"`
}

// Mount 是一条挂载（卷或宿主机目录）。
type Mount struct {
	Type        string `json:"type"`
	Name        string `json:"name,omitempty"`
	Source      string `json:"source"`
	Destination string `json:"destination"`
	ReadOnly    bool   `json:"read_only"`
}

// ContainerDetail 是「详情」接口的返回。
type ContainerDetail struct {
	ID            string   `json:"id"`
	ShortID       string   `json:"short_id"`
	Name          string   `json:"name"`
	Image         string   `json:"image"`
	State         string   `json:"state"`
	Running       bool     `json:"running"`
	StartedAt     string   `json:"started_at"`
	FinishedAt    string   `json:"finished_at,omitempty"`
	Created       string   `json:"created"`
	Command       string   `json:"command"`
	RestartPolicy string   `json:"restart_policy"`
	Ports         string   `json:"ports"`
	Mounts        []Mount  `json:"mounts"`
	Networks      []string `json:"networks"`
}

func parseInspect(out string) (ContainerDetail, error) {
	out = strings.TrimSpace(out)
	if out == "" {
		return ContainerDetail{}, errors.New("docker inspect 没有输出")
	}
	var raw inspectRaw
	if err := json.Unmarshal([]byte(out), &raw); err != nil {
		return ContainerDetail{}, fmt.Errorf("解析容器详情失败: %w", err)
	}
	d := ContainerDetail{
		ID:            raw.ID,
		ShortID:       shortID(raw.ID),
		Name:          strings.TrimPrefix(raw.Name, "/"),
		Image:         raw.Image,
		State:         raw.State.Status,
		Running:       raw.State.Running,
		StartedAt:     raw.State.StartedAt,
		Created:       raw.Created,
		RestartPolicy: raw.HostConfig.RestartPolicy.Name,
		Command:       strings.Join(append(append([]string{}, raw.Config.Entrypoint...), raw.Config.Cmd...), " "),
	}
	// 挂载一个都没有时也要返回空数组而不是 null，前端才能无脑 map
	d.Mounts = make([]Mount, 0, len(raw.Mounts))
	for _, m := range raw.Mounts {
		d.Mounts = append(d.Mounts, Mount{
			Type: m.Type, Name: m.Name, Source: m.Source,
			Destination: m.Destination, ReadOnly: !m.RW,
		})
	}
	d.Networks = make([]string, 0, len(raw.NetworkSettings.Networks))
	for name := range raw.NetworkSettings.Networks {
		d.Networks = append(d.Networks, name)
	}
	sort.Strings(d.Networks)
	d.Ports = humanInspectPorts(raw.NetworkSettings.Ports)
	if d.Name == "" {
		d.Name = d.ShortID
	}
	return d, nil
}

// humanInspectPorts 把 NetworkSettings.Ports（"80/tcp" → 宿主机端口列表）拼成 "8080→80/tcp"。
func humanInspectPorts(ports map[string][]portBind) string {
	if len(ports) == 0 {
		return ""
	}
	var out []string
	for cport, binds := range ports {
		if len(binds) == 0 {
			out = append(out, cport+"（仅容器网络可达）")
			continue
		}
		for _, b := range binds {
			host := b.HostPort
			if host == "" {
				continue
			}
			out = append(out, host+"→"+cport)
		}
	}
	sort.Strings(out)
	return strings.Join(out, "，")
}
