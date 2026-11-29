//go:build e2e

// Package e2e 是「真起进程」的端到端验收测试。
//
// 为什么加 //go:build e2e：它会用 go build 现场编译面板核心与三个插件、在临时目录里
// 搭一套 PANEL_HOME、占用真实端口并拉起真实子进程。若混进 go test ./...，常规单测会从
// 「秒级」变成「分钟级」，还会在开发机上留下进程与端口；因此默认不编译，只在
// `go test -tags e2e ./internal/e2e/` 时运行。
//
// 它守的是单测守不住的东西：核心进程真的能起来、插件真的能被「拷贝即安装」自动登记、
// 网关真的会在插件被停掉后按需冷启动、初始化令牌真的用毕即焚。
package e2e

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"iotapanel/internal/auth"
)

const (
	// stepTimeout 单步等待上限。冷启动一个插件约 1-2 秒，整个面板起来也就几秒；
	// 给到 60 秒是为了容忍 CI 里冷缓存第一次 go build / 杀毒软件扫描带来的抖动。
	stepTimeout = 60 * time.Second
	// pollInterval 轮询间隔：用轮询代替 sleep，避免「机器慢一点就失败」的不稳定用例。
	pollInterval = 100 * time.Millisecond
	// logTailLines 失败时要打印的面板日志行数：没有这段上下文，线上排查无从下手。
	logTailLines = 200
	// 临时实例的账号口令，仅供本次测试使用，与真实部署无关。
	adminName     = "admin"
	adminPassword = "AdminPass123"
	// setupCookieName 是初始化向导通行证 cookie。api 包里的 setupCookieName 未导出，
	// 这里按接口契约写死；若将来改名，本测试会明确失败而不是悄悄漏测。
	setupCookieName = "mp_setup"
)

// pluginNames 参与验收的插件，与仓库 plugins/ 下的目录同名。
var pluginNames = []string{"hello", "file-manager", "resource-monitor"}

// commandLineRe 匹配 manifest.yaml 里的 command 行（bin/<名字>），用于 Windows 下补 .exe。
var commandLineRe = regexp.MustCompile(`(?m)^command:[ \t]*bin/[A-Za-z0-9._-]+`)

// tokenRe 一次性令牌的形态（32 字节随机数的 hex）。
var tokenRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

// harness 是一次完整的端到端运行所需的全部状态。
type harness struct {
	t     *testing.T
	repo  string // 仓库根（go build 的工作目录）
	goBin string // go 可执行文件路径
	home  string // 临时 PANEL_HOME
	base  string // http://127.0.0.1:<port>

	client *http.Client // 带 cookie jar：向导通行证与登录会话都靠它自动携带
	panel  *exec.Cmd
	logs   *logSink
	exited chan struct{} // 面板进程退出时关闭，用于失败时快速诊断「进程没了」而不是干等超时
}

func TestPanelEndToEnd(t *testing.T) {
	h := newHarness(t)
	h.buildAll()
	h.startPanel()
	h.waitReady()

	// 1. 首次初始化：一次性令牌 → 通行证 → 建号 → 令牌用毕即焚
	token := h.setupTokenFromEnv()
	h.checkSetupState()
	h.runSetupWizard(token)

	// 2. 登录：换成正式会话 cookie
	h.login()

	// 3. 「拷贝即安装」：核心启动时应把 plugins/ 下的三个目录自动登记进数据库
	h.assertPluginsRegistered()

	// 4. 逐插件：页面能开（经网关冷启动），停掉之后仍能开（按需冷启动的真实行为）
	for _, name := range pluginNames {
		name := name
		t.Run("插件_"+name, func(t *testing.T) {
			// 子测试需要自己的 *testing.T，这样一条插件失败不会中断其余插件；
			// fail 帮助函数统一走 h.t，因此这里复制一份并替换 t。
			sub := *h
			sub.t = t
			sub.assertPlugin(name)
		})
	}
}

// newHarness 准备临时 PANEL_HOME 骨架与 HTTP 客户端。
//
// 为什么用 t.TempDir()：测试结束自动删除，失败时也不污染住机器；
// 目录骨架（bin/etc/data/logs/plugins）与 install.sh 建立的布局保持一致。
func newHarness(t *testing.T) *harness {
	t.Helper()
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Fatalf("找不到 go 可执行文件（e2e 测试需要现场编译面板与插件）: %v\n"+
			"请确认 PATH 里有 Go 工具链（go version 应能输出 %s 之类）", err, runtime.Version())
	}
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	for _, d := range []string{"bin", "etc", "data", "logs", "plugins"} {
		if err := os.MkdirAll(filepath.Join(home, d), 0o755); err != nil {
			t.Fatalf("创建临时目录 %s 失败: %v", d, err)
		}
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatalf("创建 cookie jar 失败: %v", err)
	}
	return &harness{
		t:      t,
		repo:   moduleRoot(t),
		goBin:  goBin,
		home:   home,
		logs:   &logSink{},
		client: &http.Client{Timeout: stepTimeout, Jar: jar},
	}
}

// moduleRoot 从本文件位置向上找 go.mod，避免把仓库路径写死。
func moduleRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("无法定位测试源文件路径")
	}
	dir := filepath.Dir(file)
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatalf("从 %s 向上没有找到 go.mod", dir)
		}
		dir = parent
	}
}

// binaryExt 返回本平台的二进制后缀。
func binaryExt() string {
	if runtime.GOOS == "windows" {
		return ".exe"
	}
	return ""
}

// buildAll 编译面板核心与三个插件，并按「拷贝即安装」的约定摆进 <home>/plugins/<name>/。
// 产物全部落在临时目录里，仓库里一个字节都不写。
func (h *harness) buildAll() {
	h.t.Helper()
	start := time.Now()

	panelBin := filepath.Join(h.home, "bin", "panel"+binaryExt())
	h.goBuild(h.repo, panelBin, "./cmd/panel")

	for _, name := range pluginNames {
		h.installPlugin(name)
	}
	h.t.Logf("编译完成：核心 + %d 个插件，耗时 %v", len(pluginNames), time.Since(start).Round(time.Millisecond))
}

// installPlugin 把一个插件装进临时 PANEL_HOME：bin/<name><ext> + manifest.yaml。
func (h *harness) installPlugin(name string) {
	h.t.Helper()
	src := filepath.Join(h.repo, "plugins", name)
	dst := filepath.Join(h.home, "plugins", name)
	if err := os.MkdirAll(filepath.Join(dst, "bin"), 0o755); err != nil {
		h.fail("创建插件目录 %s 失败: %v", dst, err)
	}

	h.goBuild(src, filepath.Join(dst, "bin", name+binaryExt()), ".")

	// manifest 原样拷贝，只补 Windows 的 .exe 后缀：manifest 里写的是 bin/<name>，
	// 而在 Windows 上编出来的文件叫 <name>.exe，核心用 os.Stat 校验入口路径时会直接
	// 判定「插件入口不存在」。这一处偏差属于面板现有行为，测试如实适配。
	data, err := os.ReadFile(filepath.Join(src, "manifest.yaml"))
	if err != nil {
		h.fail("读取插件 %s 的 manifest.yaml 失败: %v", name, err)
	}
	if binaryExt() != "" {
		data = []byte(commandLineRe.ReplaceAllStringFunc(string(data), func(line string) string {
			if strings.HasSuffix(line, binaryExt()) {
				return line
			}
			return line + binaryExt()
		}))
	}
	if err := os.WriteFile(filepath.Join(dst, "manifest.yaml"), data, 0o644); err != nil {
		h.fail("写入插件 %s 的 manifest.yaml 失败: %v", name, err)
	}
}

// goBuild 在 dir 里执行 go build -o out。
func (h *harness) goBuild(dir, out string, args ...string) {
	h.t.Helper()
	full := append([]string{"build", "-trimpath", "-o", out}, args...)
	cmd := exec.Command(h.goBin, full...)
	cmd.Dir = dir
	var out2 bytes.Buffer
	cmd.Stdout = &out2
	cmd.Stderr = &out2
	if err := cmd.Run(); err != nil {
		h.fail("编译失败（目录 %s，目标 %s）: %v\n%s", dir, out, err, out2.String())
	}
}

// startPanel 以临时 PANEL_HOME + 随机回环端口拉起面板核心，并接管 stdout/stderr。
func (h *harness) startPanel() {
	h.t.Helper()
	port := freePort(h.t)
	addr := "127.0.0.1:" + strconv.Itoa(port)
	h.base = "http://" + addr

	cmd := exec.Command(filepath.Join(h.home, "bin", "panel"+binaryExt()))
	// 工作目录也放进临时目录：核心若写出相对路径的附带文件，也不会落在仓库里。
	cmd.Dir = h.home
	cmd.Env = h.panelEnv(addr)
	cmd.Stdout = h.logs
	cmd.Stderr = h.logs
	if err := cmd.Start(); err != nil {
		h.fail("启动面板核心失败（%s）: %v", addr, err)
	}
	h.panel = cmd
	h.exited = make(chan struct{})
	go func() {
		// Wait 只在这里调用一次：退出信号靠关闭 exited 广播，
		// 清理阶段不再重复 Wait（重复 Wait 会返回「已 Wait 过」的错误）。
		_ = cmd.Wait()
		close(h.exited)
	}()
	h.t.Logf("面板已启动：%s（PANEL_HOME=%s，pid=%d）", h.base, h.home, cmd.Process.Pid)

	h.t.Cleanup(func() {
		h.stopPluginsQuietly()
		// 先让核心自己停插件：核心被强杀时插件子进程会变孤儿，继续占着 19000-19999 端口，
		// 下一次跑测试就会撞上「插件启动超时」，表现为莫名其妙的 502。
		// Windows 上 os.Process.Kill 只杀核心自己，taskkill /T 才会连子进程一起收掉。
		if runtime.GOOS == "windows" && h.panel.Process != nil {
			_ = exec.Command("taskkill", "/F", "/T", "/PID",
				strconv.Itoa(h.panel.Process.Pid)).Run()
		}
		if h.panel.Process != nil {
			_ = h.panel.Process.Kill()
		}
		select {
		case <-h.exited:
		case <-time.After(10 * time.Second):
			h.t.Logf("面板进程在 10 秒内没有退出（临时目录可能删不干净）")
		}
	})
}

// panelEnv 构造面板进程的环境变量。
//
// 只透传系统必需项：把宿主环境整体搬过去，开发者机器上的 PANEL_SETUP_TOKEN /
// JWT_SECRET / PORT_START 之类会悄悄改变被测实例的行为，测试结果就取决于谁的本机。
func (h *harness) panelEnv(addr string) []string {
	env := []string{"PANEL_HOME=" + h.home, "LISTEN_ADDR=" + addr}
	for _, k := range []string{
		"PATH", "HOME", "USERPROFILE", "TEMP", "TMP", "TMPDIR",
		"SystemRoot", "windir", "COMSPEC", "PATHEXT",
		"APPDATA", "LOCALAPPDATA",
	} {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	return env
}

// freePort 借内核挑一个空闲端口：先监听 0 号端口拿到号码再关掉。
func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("申请空闲端口失败: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	if err := ln.Close(); err != nil {
		t.Fatalf("释放空闲端口失败: %v", err)
	}
	return port
}

// waitReady 轮询 /api/setup/state 直到可用，代替「起进程后 sleep 两秒」。
func (h *harness) waitReady() {
	h.t.Helper()
	start := time.Now()
	deadline := start.Add(stepTimeout)
	for {
		select {
		case <-h.exited:
			h.fail("面板进程在就绪前退出（%v）", h.panel.ProcessState)
		default:
		}
		if status, _, err := h.do("GET", "/api/setup/state", nil); err == nil && status == http.StatusOK {
			h.t.Logf("面板就绪：GET /api/setup/state 返回 200，耗时 %v", time.Since(start).Round(time.Millisecond))
			return
		}
		if time.Now().After(deadline) {
			h.fail("等待面板就绪超时（%v）：GET /api/setup/state 一直没返回 200", stepTimeout)
		}
		time.Sleep(pollInterval)
	}
}

// do 发一个请求并读完响应体。传输层错误原样返回，由调用方决定是重试还是失败。
func (h *harness) do(method, path string, body any) (int, []byte, error) {
	var rdr io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return 0, nil, fmt.Errorf("序列化请求体失败: %w", err)
		}
		rdr = bytes.NewReader(data)
	}
	req, err := http.NewRequest(method, h.base+path, rdr)
	if err != nil {
		return 0, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := h.client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, data, nil
}

// mustDo 是 do 的「传输层失败即判死」版本。
func (h *harness) mustDo(method, path string, body any) (int, []byte) {
	h.t.Helper()
	status, data, err := h.do(method, path, body)
	if err != nil {
		h.fail("%s %s 请求失败: %v", method, path, err)
	}
	return status, data
}

// fail 统一失败出口：任何一步失败都必须带着面板日志尾巴，否则线上无从排查。
func (h *harness) fail(format string, args ...any) {
	h.t.Helper()
	msg := fmt.Sprintf(format, args...)
	h.t.Fatalf("%s\n\n===== 面板日志（最近 %d 行，PANEL_HOME=%s）=====\n%s",
		msg, logTailLines, h.home, h.logs.tail(logTailLines))
}

// cookies 返回当前 jar 里针对面板地址的 cookie 名单。
func (h *harness) cookies() []*http.Cookie {
	u, err := url.Parse(h.base)
	if err != nil {
		h.fail("解析面板地址 %s 失败: %v", h.base, err)
	}
	return h.client.Jar.Cookies(u)
}

// hasCookie 判断 jar 里是否存在指定名字的 cookie。
func (h *harness) hasCookie(name string) bool {
	for _, c := range h.cookies() {
		if c.Name == name && c.Value != "" {
			return true
		}
	}
	return false
}

// checkSetupState 确认面板以「未初始化」状态首次启动。
func (h *harness) checkSetupState() {
	h.t.Helper()
	status, body := h.mustDo("GET", "/api/setup/state", nil)
	if status != http.StatusOK {
		h.fail("首次启动 GET /api/setup/state 应为 200，实际 %d：%s", status, body)
	}
	var st struct {
		Configured bool `json:"configured"`
		NeedToken  bool `json:"need_token"`
	}
	if err := json.Unmarshal(body, &st); err != nil {
		h.fail("解析 /api/setup/state 响应失败: %v（原文: %s）", err, body)
	}
	if st.Configured {
		h.fail("全新的临时 PANEL_HOME 不应处于已初始化状态：%s", body)
	}
	if !st.NeedToken {
		h.fail("未初始化时 setup/state 必须声明 need_token=true（向导要凭一次性令牌进）：%s", body)
	}
}

// envValue 从 <home>/etc/.env 读取某个键（返回是否出现该键）。
func (h *harness) envValue(key string) (string, bool) {
	h.t.Helper()
	data, err := os.ReadFile(filepath.Join(h.home, "etc", ".env"))
	if err != nil {
		h.fail("读取 etc/.env 失败: %v", err)
	}
	found := false
	value := ""
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, key+"=") {
			continue
		}
		found = true
		value = strings.Trim(strings.TrimSpace(strings.TrimPrefix(line, key+"=")), `"'`)
	}
	return value, found
}

// setupTokenFromEnv 读取核心在首次启动时写入 etc/.env 的一次性初始化令牌。
func (h *harness) setupTokenFromEnv() string {
	h.t.Helper()
	token, found := h.envValue("PANEL_SETUP_TOKEN")
	if !found {
		h.fail("etc/.env 里没有 PANEL_SETUP_TOKEN：未初始化时核心应当生成并持久化一枚一次性令牌")
	}
	if token == "" {
		h.fail("etc/.env 里的 PANEL_SETUP_TOKEN 为空")
	}
	if !tokenRe.MatchString(token) {
		h.fail("PANEL_SETUP_TOKEN 形态异常（期望 32 字节随机数的 hex），实际 %q", token)
	}
	h.t.Logf("从 etc/.env 读到一次性令牌（长度 %d）", len(token))
	return token
}

// runSetupWizard 走完首次初始化：令牌换通行证 → 建号 → 等完成 → 确认令牌用毕即焚。
func (h *harness) runSetupWizard(token string) {
	h.t.Helper()

	// 1. 没有通行证就想建号，必须被拒（否则任何能连上端口的人都能抢先夺权）
	status, body := h.mustDo("POST", "/api/setup/start", map[string]any{
		"username": "attacker", "password": "Pwned12345", "plugins": []string{},
	})
	if status != http.StatusUnauthorized {
		h.fail("未持向导通行证时 POST /api/setup/start 必须返回 401（防抢先建号夺权），实际 %d：%s", status, body)
	}

	// 2. 用一次性令牌换通行证 cookie
	status, body = h.mustDo("POST", "/api/setup/verify", map[string]string{"token": token})
	if status != http.StatusOK {
		h.fail("POST /api/setup/verify 应接受 .env 里的一次性令牌（200），实际 %d：%s", status, body)
	}
	if !h.hasCookie(setupCookieName) {
		h.fail("令牌校验通过后未签发 %s 通行证 cookie，后续向导步骤都会 401", setupCookieName)
	}

	// 3. 建管理员（plugins 传空：本测试自己按「拷贝即安装」摆好了插件）
	status, body = h.mustDo("POST", "/api/setup/start", map[string]any{
		"username": adminName, "password": adminPassword, "plugins": []string{},
	})
	if status != http.StatusAccepted {
		h.fail("POST /api/setup/start 应接受初始化请求（202），实际 %d：%s", status, body)
	}

	// 4. 轮询进度直到 complete
	deadline := time.Now().Add(stepTimeout)
	done := false
	for !done {
		status, body, err := h.do("GET", "/api/setup/status", nil)
		if err != nil {
			h.fail("轮询 GET /api/setup/status 失败: %v", err)
		}
		switch status {
		case http.StatusOK:
			var prog struct {
				Complete bool   `json:"complete"`
				Running  bool   `json:"running"`
				Current  string `json:"current"`
				Error    string `json:"error"`
			}
			if err := json.Unmarshal(body, &prog); err != nil {
				h.fail("解析 /api/setup/status 响应失败: %v（原文: %s）", err, body)
			}
			if prog.Error != "" {
				h.fail("初始化过程报错：%s", prog.Error)
			}
			if prog.Complete {
				done = true
			}
		case http.StatusBadRequest:
			// 建号成功的一瞬间，setupAuth 就以「面板已初始化」把 status 挡在门外，
			// 所以轮询者可能看到 400 而不是 complete=true。这是面板现有行为的真实边界
			// （前端进度条同样会卡在最后一步），这里接受两种终态但留下痕迹。
			h.t.Logf("轮询 /api/setup/status 在初始化收尾阶段返回 400（面板已初始化）：%s", body)
			done = true
		default:
			h.fail("轮询 GET /api/setup/status 得到意外状态 %d：%s", status, body)
		}
		if !done && time.Now().After(deadline) {
			h.fail("等待初始化完成超时（%v），最后一次响应：%s", stepTimeout, body)
		}
		if !done {
			time.Sleep(pollInterval)
		}
	}

	// 5. 初始化完成：etc/.env 里的一次性令牌必须被清空（用毕即焚）
	token2, stillThere := h.envValue("PANEL_SETUP_TOKEN")
	if token2 != "" {
		h.fail("初始化完成后 etc/.env 里的 PANEL_SETUP_TOKEN 没有被清空（现值 %q），令牌可以反复使用", token2)
	}
	if stillThere {
		h.t.Logf("etc/.env 里保留了空的 PANEL_SETUP_TOKEN 行（已被清空）")
	}

	// 6. 旧令牌必须再也换不到通行证
	status, body = h.mustDo("POST", "/api/setup/verify", map[string]string{"token": token})
	if status != http.StatusBadRequest {
		h.fail("初始化完成后用旧令牌 POST /api/setup/verify 必须失败（400 面板已初始化），实际 %d：%s", status, body)
	}
	h.t.Logf("初始化完成，旧令牌已被拒绝（%d）", status)
}

// login 用刚建好的管理员登录，拿到正式会话 cookie。
func (h *harness) login() {
	h.t.Helper()
	status, body := h.mustDo("POST", "/api/login",
		map[string]any{"username": adminName, "password": adminPassword})
	if status != http.StatusOK {
		h.fail("登录失败（%d）：%s", status, body)
	}
	if !h.hasCookie(auth.CookieName) {
		h.fail("登录成功但没有拿到 %s 会话 cookie", auth.CookieName)
	}
	h.t.Logf("登录成功，已持有 %s 会话 cookie", auth.CookieName)
}

// assertPluginsRegistered 确认核心启动时把 plugins/ 下的三个目录自动登记了（拷贝即安装）。
func (h *harness) assertPluginsRegistered() {
	h.t.Helper()
	status, body := h.mustDo("GET", "/api/plugins", nil)
	if status != http.StatusOK {
		h.fail("GET /api/plugins 应为 200，实际 %d：%s", status, body)
	}
	var list struct {
		Plugins []struct {
			Name   string `json:"name"`
			Title  string `json:"title"`
			Status struct {
				Running bool `json:"running"`
			} `json:"status"`
		} `json:"plugins"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		h.fail("解析 /api/plugins 响应失败: %v（原文: %s）", err, body)
	}
	installed := map[string]bool{}
	for _, p := range list.Plugins {
		installed[p.Name] = true
	}
	for _, name := range pluginNames {
		if !installed[name] {
			h.fail("插件 %q 没有被自动登记：只看到 %v（原始响应: %s）", name, keys(installed), body)
		}
	}
	h.t.Logf("已自动登记 %d 个插件：%v", len(list.Plugins), keys(installed))
}

// assertPlugin 验证单个插件：页面能开（网关冷启动）→ 停掉 → 页面仍能开（按需冷启动）。
func (h *harness) assertPlugin(name string) {
	h.t.Helper()

	// 1. 首次访问 /p/<name>/：网关发现进程没在跑，同步冷启动后转发
	start := time.Now()
	status, body, ct := h.fetchPage(name)
	if status != http.StatusOK {
		h.fail("GET /p/%s/ 应为 200（网关冷启动插件并转发页面），实际 %d：%s", name, status, truncate(body))
	}
	if !strings.HasPrefix(ct, "text/html") {
		h.fail("GET /p/%s/ 的 Content-Type 应为 text/html（插件页面），实际 %q", name, ct)
	}
	h.t.Logf("GET /p/%s/ → 200 text/html，冷启动耗时 %v", name, time.Since(start).Round(time.Millisecond))

	running, pidBefore := h.pluginStatus(name)
	if !running {
		h.fail("GET /p/%s/ 返回 200 之后，插件状态仍是未运行：页面不是由真实插件进程提供的", name)
	}

	// 2. 从 API 停掉插件：这一步能成功，才证明页面访问确实把它拉起来了
	status, body = h.mustDo("POST", "/api/plugins/"+name+"/stop", nil)
	if status != http.StatusOK {
		h.fail("POST /api/plugins/%s/stop 应为 200（插件应当在运行中），实际 %d：%s", name, status, body)
	}
	if running, _ := h.pluginStatus(name); running {
		h.fail("POST /api/plugins/%s/stop 返回 200 之后插件仍是运行态：停掉是假的", name)
	}

	// 3. 停掉之后再访问：网关必须再次冷启动，页面照样能开
	//    这条断言守的是「按需冷启动」的真实行为，而不是「插件常驻」的假象。
	start = time.Now()
	status, body, ct = h.fetchPage(name)
	if status != http.StatusOK {
		h.fail("插件被停掉后 GET /p/%s/ 仍应 200（网关负责冷启动），实际 %d：%s", name, status, truncate(body))
	}
	if !strings.HasPrefix(ct, "text/html") {
		h.fail("插件被停掉后 GET /p/%s/ 的 Content-Type 应为 text/html，实际 %q", name, ct)
	}
	// 冷启动必须是「新进程」：PID 没变说明旧进程根本没被杀掉，测试就会变成自我安慰。
	running, pidAfter := h.pluginStatus(name)
	if !running {
		h.fail("插件被停掉后 GET /p/%s/ 返回 200，但状态显示仍未运行（响应可能来自缓存或错误页）", name)
	}
	if pidAfter == pidBefore {
		h.fail("插件被停掉后 PID 仍是 %d：stop 没有真正结束进程，冷启动断言失去意义", pidAfter)
	}
	h.t.Logf("POST /api/plugins/%s/stop → 200（pid %d 退出）；再 GET /p/%s/ → 200 text/html（新 pid %d），冷启动耗时 %v",
		name, pidBefore, name, pidAfter, time.Since(start).Round(time.Millisecond))
}

// pluginStatus 从 /api/plugins 读取某个插件的运行状态与 PID。
func (h *harness) pluginStatus(name string) (bool, int) {
	h.t.Helper()
	status, body := h.mustDo("GET", "/api/plugins", nil)
	if status != http.StatusOK {
		h.fail("GET /api/plugins 应为 200，实际 %d：%s", status, body)
	}
	var list struct {
		Plugins []struct {
			Name   string `json:"name"`
			Status struct {
				Running bool `json:"running"`
				PID     int  `json:"pid"`
			} `json:"status"`
		} `json:"plugins"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		h.fail("解析 /api/plugins 响应失败: %v（原文: %s）", err, truncate(body))
	}
	for _, p := range list.Plugins {
		if p.Name == name {
			return p.Status.Running, p.Status.PID
		}
	}
	h.fail("GET /api/plugins 里没有插件 %q：%s", name, truncate(body))
	return false, 0
}

// fetchPage 请求插件页面并返回状态码、响应体与 Content-Type。
func (h *harness) fetchPage(name string) (int, []byte, string) {
	req, err := http.NewRequest("GET", h.base+"/p/"+name+"/", nil)
	if err != nil {
		h.fail("构造 GET /p/%s/ 请求失败: %v", name, err)
	}
	resp, err := h.client.Do(req)
	if err != nil {
		h.fail("GET /p/%s/ 请求失败: %v", name, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		h.fail("读取 /p/%s/ 响应体失败: %v", name, err)
	}
	return resp.StatusCode, data, resp.Header.Get("Content-Type")
}

// stopPluginsQuietly 在清理阶段尽力停掉所有插件，避免核心被强杀后留下孤儿进程。
// 全程不发 Fatalf：清理阶段已经失败了，不能再把测试结果改写成清理错误。
func (h *harness) stopPluginsQuietly() {
	if h.panel == nil || h.panel.ProcessState != nil {
		return
	}
	for _, name := range pluginNames {
		_, _, _ = h.do("POST", "/api/plugins/"+name+"/stop", nil)
	}
}

// logSink 收集面板的 stdout/stderr（核心日志走 stderr，插件日志在 home/logs 下）。
type logSink struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *logSink) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// 只保留最近的一段输出：失败用例不能因为日志太长把内存吃满。
	if s.buf.Len() > 4<<20 {
		old := append([]byte(nil), s.buf.Bytes()[s.buf.Len()/2:]...)
		s.buf.Reset()
		s.buf.Write(old)
	}
	s.buf.Write(p)
	return len(p), nil
}

// tail 返回最后 n 行日志。
func (s *logSink) tail(n int) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	text := strings.TrimRight(s.buf.String(), "\n")
	if text == "" {
		return "（面板没有输出任何日志）"
	}
	lines := strings.Split(text, "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// keys 返回 map 的键（诊断信息里展示已登记/已发现的插件名）。
func keys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// truncate 截断过长的响应体，避免把整页 HTML 打进失败信息。
func truncate(b []byte) string {
	const max = 512
	if len(b) <= max {
		return string(b)
	}
	return string(b[:max]) + "…（已截断）"
}
