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
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestProxyErrorHandlerHidesInternals 公网 502 页只能有固定文案 + 诊断编号：
// 内网地址、端口、底层错误细节一律不能出现在响应体里，但必须能在日志里按编号查到。
func TestProxyErrorHandlerHidesInternals(t *testing.T) {
	// 先占一个端口再立刻释放，保证代理一定连到「没人监听」的地址
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("分配测试端口失败: %v", err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatalf("释放测试端口失败: %v", err)
	}

	h, err := buildProxy(&Config{PanelAddr: addr})
	if err != nil {
		t.Fatalf("buildProxy 失败: %v", err)
	}

	var logs bytes.Buffer
	old := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(old)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/login", nil))

	if rec.Code != http.StatusBadGateway {
		t.Fatalf("状态码 = %d，期望 %d", rec.Code, http.StatusBadGateway)
	}
	body := rec.Body.String()
	// addr 覆盖了 "127.0.0.1:端口"，这里顺带验证端口、地址形态都没漏出去
	for _, leak := range []string{addr, "127.0.0.1", "dial tcp", "connect:", "refused", "无法连接面板: "} {
		if strings.Contains(body, leak) {
			t.Errorf("502 响应体泄漏内部细节 %q: %q", leak, body)
		}
	}
	if !strings.Contains(body, "诊断编号") || !strings.Contains(body, "请检查面板是否运行或查看插件日志") {
		t.Errorf("502 响应体缺少固定中文文案: %q", body)
	}

	m := regexp.MustCompile(`诊断编号 ([0-9A-Za-z-]+)`).FindStringSubmatch(body)
	if m == nil {
		t.Fatalf("502 响应体里没有可解析的诊断编号: %q", body)
	}
	rid := m[1]
	logsStr := logs.String()
	if !strings.Contains(logsStr, "rid="+rid) {
		t.Errorf("日志里找不到 rid=%s，编号就无法用于定位: %s", rid, logsStr)
	}
	if !strings.Contains(logsStr, addr) {
		t.Errorf("日志里应保留完整错误细节（含目标地址 %s）: %s", addr, logsStr)
	}
	if !strings.Contains(logsStr, "path=") {
		t.Errorf("日志应记录请求路径: %s", logsStr)
	}
}

// TestRedactPaths 对外文案不能带绝对路径：插件目录内的裁成相对形态，目录外的只留文件名。
func TestRedactPaths(t *testing.T) {
	home := "/data/panel"
	dir := "/data/panel/etc/https-front"

	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "插件目录内的证书",
			in:   "open /data/panel/etc/https-front/cert.pem: no such file or directory",
			want: "open cert.pem: no such file or directory",
		},
		{
			name: "插件目录内的私钥",
			in:   "读取 /data/panel/etc/https-front/key.pem 失败",
			want: "读取 key.pem 失败",
		},
		{
			name: "插件目录下的子目录保留相对路径",
			in:   "读取 /data/panel/etc/https-front/acme-cache/example.com 失败",
			want: "读取 " + filepath.Join("acme-cache", "example.com") + " 失败",
		},
		{
			name: "面板目录内其他文件",
			in:   "写入 /data/panel/etc/.env 失败",
			want: "写入 " + filepath.Join("etc", ".env") + " 失败",
		},
		{
			name: "插件目录外的证书（certbot）只留文件名",
			in:   "open /etc/letsencrypt/live/example.com/fullchain.pem: permission denied",
			want: "open fullchain.pem: permission denied",
		},
		{
			name: "不含路径的文案保持原样",
			in:   "tls: failed to find any PEM data in certificate input",
			want: "tls: failed to find any PEM data in certificate input",
		},
		{
			name: "URL 不能被当成路径裁掉",
			in:   "acme: 请求 https://acme-v02.api.letsencrypt.org/directory 失败",
			want: "acme: 请求 https://acme-v02.api.letsencrypt.org/directory 失败",
		},
		{
			name: "空串原样返回",
			in:   "",
			want: "",
		},
	}

	for _, c := range cases {
		if got := redactPaths(c.in, home, dir); got != c.want {
			t.Errorf("%s: redactPaths(%q) = %q，期望 %q", c.name, c.in, got, c.want)
		}
	}

	// 题面要求的核心断言：home 前缀必须消失，但文件名要留下来
	got := redactPaths("open /data/panel/etc/https-front/cert.pem: denied", home, dir)
	if strings.Contains(got, home) {
		t.Errorf("输出仍带 home 前缀 %q: %q", home, got)
	}
	if !strings.Contains(got, "cert.pem") {
		t.Errorf("输出应保留文件名 cert.pem: %q", got)
	}
}

// TestCertReloaderHotReloadAndFallback 覆盖热加载的全部关键路径：
// 文件没变走缓存、文件变了立刻换证书、文件坏了回退到上一张、修好后清掉错误。
func TestCertReloaderHotReloadAndFallback(t *testing.T) {
	dir := t.TempDir()
	// home 与插件目录取同一个值：这样裁剪后的文案里一定不含 dir 前缀
	state := newRuntimeState(dir, dir)
	certPath := filepath.Join(dir, "cert.pem")
	keyPath := filepath.Join(dir, "key.pem")

	writePair(t, certPath, keyPath, "first.example")
	r := &certReloader{certFile: certPath, keyFile: keyPath, state: state}

	first, err := r.load()
	if err != nil {
		t.Fatalf("首次加载证书失败: %v", err)
	}
	if !hasDNSName(first, "first.example") {
		t.Fatalf("首次加载的证书域名不对: %v", leafDNSNames(first))
	}
	if state.Err() != "" {
		t.Errorf("加载成功后 tls_error 应为空，实际 %q", state.Err())
	}

	// 文件没变：必须命中缓存（同一指针），不能每个握手都重新读盘
	again, err := r.load()
	if err != nil {
		t.Fatalf("重复加载证书失败: %v", err)
	}
	if again != first {
		t.Error("证书文件未变化时应返回缓存的证书对象")
	}

	// 模拟 certbot 续期：替换文件后，下一次加载就要用上新证书（无需重启插件）
	time.Sleep(10 * time.Millisecond) // 保证 mtime 至少差一个可观测刻度
	writePair(t, certPath, keyPath, "renewed.example")
	second, err := r.load()
	if err != nil {
		t.Fatalf("续期后加载证书失败: %v", err)
	}
	if second == first {
		t.Error("证书文件变化后应重新加载")
	}
	if !hasDNSName(second, "renewed.example") {
		t.Errorf("续期后应使用新证书，实际域名 %v", leafDNSNames(second))
	}

	// 续期工具换文件的瞬间私钥短暂缺失：不能崩，也不能让服务不可用，必须回退到上一张证书
	time.Sleep(10 * time.Millisecond)
	if err := os.Remove(keyPath); err != nil {
		t.Fatalf("删除测试私钥失败: %v", err)
	}
	third, err := r.load()
	if err != nil {
		t.Fatalf("私钥缺失时应回退而不是报错: %v", err)
	}
	if third != second {
		t.Error("私钥缺失时应继续使用上一次成功加载的证书")
	}
	if state.Err() == "" {
		t.Error("证书加载失败必须写进 state，才能通过 /api/status 的 tls_error 显示")
	}
	if strings.Contains(state.Err(), dir) {
		t.Errorf("对外错误串不能包含绝对路径: %q", state.Err())
	}
	if !strings.Contains(state.Err(), "key.pem") {
		t.Errorf("对外错误串应保留文件名 key.pem: %q", state.Err())
	}

	// 内容损坏（PEM 解不出来）同样只能影响这一次加载，错误照样进 state
	time.Sleep(10 * time.Millisecond)
	writePair(t, certPath, keyPath, "renewed.example")
	if err := os.WriteFile(certPath, []byte("-----BEGIN CERTIFICATE-----\nnot a cert\n-----END CERTIFICATE-----\n"), 0o600); err != nil {
		t.Fatalf("写入损坏证书失败: %v", err)
	}
	broken, err := r.load()
	if err != nil {
		t.Fatalf("证书损坏时应回退而不是报错: %v", err)
	}
	if !hasDNSName(broken, "renewed.example") {
		t.Errorf("证书损坏时不应换掉可用的旧证书: %v", leafDNSNames(broken))
	}
	if state.Err() == "" {
		t.Error("证书内容损坏也必须写进 state")
	}

	// 文件修好后：自动恢复，并把自己写下的那条错误清掉
	time.Sleep(10 * time.Millisecond)
	writePair(t, certPath, keyPath, "fixed.example")
	fourth, err := r.load()
	if err != nil {
		t.Fatalf("修复后加载证书失败: %v", err)
	}
	if !hasDNSName(fourth, "fixed.example") {
		t.Errorf("修复后应使用新证书，实际域名 %v", leafDNSNames(fourth))
	}
	if state.Err() != "" {
		t.Errorf("恢复后应清掉证书错误，实际 %q", state.Err())
	}

	// 文件原样放回（mtime 与 size 都不变，指纹回到上次成功的值）：
	// 这正是「权限修好」「文件被 put back」的形态，错误也必须跟着消失，
	// 否则页面会一直挂着一条早已失效的 tls_error。
	if err := os.Rename(keyPath, keyPath+".bak"); err != nil {
		t.Fatalf("移走私钥失败: %v", err)
	}
	if _, err := r.load(); err != nil {
		t.Fatalf("私钥缺失时应回退而不是报错: %v", err)
	}
	if state.Err() == "" {
		t.Fatal("私钥缺失应记录错误")
	}
	if err := os.Rename(keyPath+".bak", keyPath); err != nil {
		t.Fatalf("放回私钥失败: %v", err)
	}
	if _, err := r.load(); err != nil {
		t.Fatalf("私钥放回后应能继续使用: %v", err)
	}
	if state.Err() != "" {
		t.Errorf("文件原样放回后应清掉错误，实际 %q", state.Err())
	}
}

// TestCertReloaderNoCertEverLoaded 一次都没成功加载过时必须返回明确错误，
// 而不是返回 nil 证书让调用方空指针。
func TestCertReloaderNoCertEverLoaded(t *testing.T) {
	dir := t.TempDir()
	state := newRuntimeState(dir, dir)
	r := &certReloader{certFile: filepath.Join(dir, "missing.pem"), keyFile: filepath.Join(dir, "missing.key"), state: state}

	cert, err := r.load()
	if err == nil {
		t.Fatalf("证书文件不存在时应返回错误，实际 cert=%v", cert)
	}
	if cert != nil {
		t.Errorf("失败时不应返回证书对象: %v", cert)
	}
	if state.Err() == "" {
		t.Error("失败原因必须写入 state（tls_error）")
	}
	if strings.Contains(state.Err(), dir) {
		t.Errorf("对外错误串不能包含绝对路径: %q", state.Err())
	}
	if !strings.Contains(state.Err(), "missing.pem") {
		t.Errorf("对外错误串应保留文件名 missing.pem: %q", state.Err())
	}
}

// TestWatchACMERenewalWarns 验证观察循环真的会把「续期疑似失败」写进状态：
// 第一次观察只建基线，第二次发现证书文件没变才告警。
func TestWatchACMERenewalWarns(t *testing.T) {
	dir := t.TempDir()
	state := newRuntimeState(dir, dir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("创建缓存目录失败: %v", err)
	}
	// 造一张 10 天后到期的证书：已进入 autocert 的 30 天续期窗口
	writeCertExpiringIn(t, filepath.Join(dir, "example.com"), 10)

	go watchACMERenewal(dir, []string{"example.com"}, state, 20*time.Millisecond)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && state.Warn() == "" {
		time.Sleep(10 * time.Millisecond)
	}
	got := state.Warn()
	if !strings.Contains(got, "自动续期似乎未成功") || !strings.Contains(got, "80 端口与域名解析") {
		t.Fatalf("应给出续期疑似失败的中文警告，实际 %q", got)
	}

	// 续期成功（文件被替换）后，下一次观察应把警告撤掉。
	// 这里多写一个换行让 size 也变化：不依赖文件系统 mtime 的精度。
	pemBytes := mustReadFile(t, filepath.Join(dir, "example.com"))
	if err := os.WriteFile(filepath.Join(dir, "example.com"), append(pemBytes, '\n'), 0o600); err != nil {
		t.Fatalf("重写证书失败: %v", err)
	}
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && state.Warn() != "" {
		time.Sleep(10 * time.Millisecond)
	}
	if state.Warn() != "" {
		t.Errorf("证书文件被替换后应撤销警告，实际 %q", state.Warn())
	}
}

// TestAcmeRenewalWarning ACME 续期失败的判定是纯逻辑，这里覆盖边界：
// 没进窗口不告警、第一次观察只当基线、文件变了说明续期刚发生、文件没变才告警。
func TestAcmeRenewalWarning(t *testing.T) {
	cases := []struct {
		name        string
		daysLeft    int
		unchanged   bool
		hasBaseline bool
		wantWarn    bool
	}{
		{"离到期还远", 45, true, true, false},
		{"刚好 30 天（窗口边界，不告警）", acmeRenewWarnDays, true, true, false},
		{"窗口内第一次观察只能当基线", 12, true, false, false},
		{"窗口内文件变了：续期刚刚发生", 12, false, true, false},
		{"窗口内文件没变：疑似续期失败", 12, true, true, true},
		{"已过期也要告警", -3, true, true, true},
	}

	for _, c := range cases {
		got := acmeRenewalWarning(c.daysLeft, c.unchanged, c.hasBaseline)
		if !c.wantWarn {
			if got != "" {
				t.Errorf("%s: 不应告警，实际 %q", c.name, got)
			}
			continue
		}
		if !strings.Contains(got, "自动续期似乎未成功") || !strings.Contains(got, "80 端口与域名解析") {
			t.Errorf("%s: 告警文案不完整: %q", c.name, got)
		}
		if c.daysLeft >= 0 && !strings.Contains(got, "天后过期") {
			t.Errorf("%s: 告警文案应说明剩余天数: %q", c.name, got)
		}
		if c.daysLeft < 0 && !strings.Contains(got, "已过期") {
			t.Errorf("%s: 已过期时文案应说明已过期: %q", c.name, got)
		}
	}
}

// writePair 在指定路径生成一对自签证书。
// 直接复用 ensureSelfSigned：测试里的证书与线上生成方式完全一致，
// 也就不会出现「单测通过但真机不通过」的偏差。
func writePair(t *testing.T, certPath, keyPath, domain string) {
	t.Helper()
	src := t.TempDir()
	if _, _, err := ensureSelfSigned(src, domain); err != nil {
		t.Fatalf("生成测试证书失败: %v", err)
	}
	for dst, name := range map[string]string{certPath: "cert.pem", keyPath: "key.pem"} {
		data, err := os.ReadFile(filepath.Join(src, name))
		if err != nil {
			t.Fatalf("读取测试证书失败: %v", err)
		}
		if err := os.WriteFile(dst, data, 0o600); err != nil {
			t.Fatalf("写入测试证书失败: %v", err)
		}
	}
}

func hasDNSName(cert *tls.Certificate, name string) bool {
	return slices.Contains(leafDNSNames(cert), name)
}

func leafDNSNames(cert *tls.Certificate) []string {
	if leaf := leafCert(cert); leaf != nil {
		return leaf.DNSNames
	}
	return nil
}

// writeCertExpiringIn 写一张 days 天后过期的自签证书到 path。
// ACME 续期观察只关心 NotAfter 与文件指纹，因此这里不必走 ensureSelfSigned（它固定 825 天）。
func writeCertExpiringIn(t *testing.T, path string, days int) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("生成测试私钥失败: %v", err)
	}
	tmpl := x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "acme-test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Duration(days) * 24 * time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("签发测试证书失败: %v", err)
	}
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatalf("写入测试证书失败: %v", err)
	}
}

func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取文件 %s 失败: %v", path, err)
	}
	return b
}
