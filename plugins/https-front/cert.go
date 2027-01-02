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

// HTTPS 网关插件：在面板前面终结 TLS（自签 / 已有证书 / Let's Encrypt ACME），
// 把流量反代回面板的 HTTP 端口，让面板无需内置 TLS 即可获得 HTTPS 访问。
//
// 通过面板侧边栏「HTTPS 网关」菜单进入配置页（插件端口 /p/https-front/），
// 保存配置后插件自动重启生效；TLS 启动失败时进程保持存活，方便改配置。
//
// 使用前提（写入 <安装目录>/etc/.env）：
//
//	LISTEN_ADDR=127.0.0.1:8787   # 面板只监听本机，本插件作为唯一对外入口
//	PANEL_TRUST_PROXY=1          # 信任本插件的 X-Forwarded-*（Secure cookie/HSTS/CSRF）
//
// 配置：<安装目录>/etc/https-front/config.yaml（配置页保存后由插件自动写回）
// 参考实现：Caddy / golang.org/x/crypto/acme/autocert 的 ACME 处理方式。
package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"log"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// cacheDir ACME 证书缓存目录（与 certInfo 读取的路径保持一致）。
func cacheDir(dir string) string { return filepath.Join(dir, "acme-cache") }

// certReloader 为 cert 模式按需加载证书：用「证书+私钥」两个文件的 mtime+size 作为缓存键。
//
// 为什么要缓存键而不是每次都读 PEM：每个 TLS 握手都读两个文件（证书链常有几 KB）
// 在公网入口上是无谓的磁盘开销，而续期一定会改动 mtime，所以 stat 两次就足以判断是否要重读。
// 为什么不缓存内容哈希：算哈希必须先把文件读进来，等于没省。
//
// 失败策略（续期工具换文件的瞬间很容易踩到）：读失败时回退到上一次成功的证书，
// 让已在服务中的域名继续可用；一次都没成功过才让握手失败（并保证错误可在 tls_error 里看到）。
type certReloader struct {
	certFile, keyFile string
	state             *runtimeState

	mu       sync.Mutex
	cert     *tls.Certificate // 最近一次成功加载的证书
	okKey    string           // cert 对应的文件指纹
	failKey  string           // 已确认失败时的文件指纹
	failErr  error            // 最近一次读失败的原因（含完整路径，只进日志与握手错误）
	reported string           // 已上报到 state 的文案，恢复后据此精准清除
}

// GetCertificate 供 tls.Config 使用，签名由标准库决定。
func (r *certReloader) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	return r.load()
}

// load 返回当前应使用的证书，并在文件变化时重新加载。
func (r *certReloader) load() (*tls.Certificate, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	key := pairFingerprint(r.certFile, r.keyFile)
	if r.cert != nil && key == r.okKey {
		// 指纹与上次成功加载时完全一致：文件已回到可用状态（例如权限被修好、
		// 文件被原样放回，这两种情况 mtime/size 都不变），之前报的错误已不成立。
		// 这里必须顺手清掉，否则页面会一直挂着一条早已失效的错误。
		r.clearReported("[https-front] 证书已恢复为上次成功加载的文件")
		return r.cert, nil // 热路径：文件没动，直接用缓存
	}
	if r.failErr != nil && key == r.failKey {
		// 同一个坏文件，再读一次只会得到同样的错误：不重试、不重复刷日志与状态
		return r.fallback()
	}

	cert, err := tls.LoadX509KeyPair(r.certFile, r.keyFile)
	if err != nil {
		r.failKey, r.failErr = key, err
		r.reported = "证书或私钥加载失败: " + err.Error()
		r.state.setErr(r.reported) // setErr 会裁掉绝对路径，页面看到的只有文件名
		if r.cert != nil {
			log.Printf("[https-front] 证书加载失败: %v（证书 %s，私钥 %s）；继续使用上一次成功加载的证书", err, r.certFile, r.keyFile)
		} else {
			log.Printf("[https-front] 证书加载失败: %v（证书 %s，私钥 %s）；尚无可用证书，TLS 握手会失败", err, r.certFile, r.keyFile)
		}
		return r.fallback()
	}

	hadCert := r.cert != nil
	r.cert, r.okKey, r.failKey, r.failErr = &cert, key, "", nil
	switch {
	case r.reported != "":
		r.clearReported("[https-front] 证书已重新加载（此前加载失败已恢复）")
	case hadCert:
		// 续期成功就是这个分支：留一条日志，运维能确认热加载确实生效
		log.Printf("[https-front] 证书文件已变化，已重新加载: %s", r.certFile)
	}
	return &cert, nil
}

// clearReported 清除自己上次上报给 state 的那条错误，并留一条恢复日志。
// 只清自己写下的那条：不能把「监听失败」等无关原因一起抹掉。
func (r *certReloader) clearReported(logMsg string) {
	if r.reported == "" {
		return
	}
	r.state.clearErrIf(r.reported)
	r.reported = ""
	if logMsg != "" {
		log.Printf("%s: %s", logMsg, r.certFile)
	}
}

// fallback 返回上一次成功的证书；一次都没成功过则返回明确的错误。
// 返回错误只会让当前这次握手失败，监听本身和配置页都不受影响。
func (r *certReloader) fallback() (*tls.Certificate, error) {
	if r.cert != nil {
		return r.cert, nil
	}
	if r.failErr == nil {
		r.failErr = errors.New("证书尚未成功加载")
	}
	return nil, r.failErr
}

// pairFingerprint 用 mtime+size 组成证书文件对的指纹。
func pairFingerprint(certFile, keyFile string) string {
	return fileFingerprint(certFile) + fileFingerprint(keyFile)
}

// fileFingerprint 单文件的 mtime+size 指纹。
// stat 失败时改用错误文本：这样「文件一直不存在」也能命中去重分支，
// 不会因为公网握手洪峰把磁盘打满。
func fileFingerprint(path string) string {
	fi, err := os.Stat(path)
	if err != nil {
		return "err:" + err.Error() + "|"
	}
	return fmt.Sprintf("%d:%d|", fi.ModTime().UnixNano(), fi.Size())
}

// certInfo 返回生效证书的到期日期与剩余天数（剩余天数为 -1 表示读不到证书）。
// 远程运维最关心的就是这个日期，所以单独算好天数交给页面做颜色分级。
// acme 模式下 autocert 把证书缓存在 acme-cache/<域名>，此前只读 cert.pem 导致
// ACME 用户永远看到「-」，这里按模式给出真实路径。
func certInfo(dir string, cfg *Config) (string, int) {
	for _, pemPath := range certPaths(dir, cfg) {
		if notAfter, ok := certNotAfter(pemPath); ok {
			return notAfter.Format("2006-01-02"), int(time.Until(notAfter).Hours() / 24)
		}
	}
	return "-", -1
}

// certNotAfter 读取 PEM 文件首张证书的到期时间；读不到（不存在/损坏/无证书块）返回 false。
// 抽成独立函数是因为状态接口与 ACME 续期观察都要用同一套解析逻辑。
func certNotAfter(pemPath string) (time.Time, bool) {
	b, err := os.ReadFile(pemPath)
	if err != nil {
		return time.Time{}, false
	}
	block, _ := pem.Decode(b)
	if block == nil {
		return time.Time{}, false
	}
	c, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return time.Time{}, false
	}
	return c.NotAfter, true
}

// certPaths 按证书模式列出生效证书的候选路径（acme 缓存以域名命名）。
func certPaths(dir string, cfg *Config) []string {
	switch cfg.Mode {
	case "cert":
		if cfg.CertFile != "" {
			return []string{cfg.CertFile}
		}
	case "acme":
		if ds := splitDomains(cfg.Domain); len(ds) > 0 {
			out := make([]string, 0, len(ds))
			for _, d := range ds {
				out = append(out, filepath.Join(cacheDir(dir), d))
			}
			return out
		}
	}
	return []string{filepath.Join(dir, "cert.pem")}
}

// ensureSelfSigned 生成并持久化自签 ECDSA 证书（首次运行），返回 cert/key 路径。
// 复用条件比「cert.pem 存在」严格：两个文件都要存在、能配对、且离到期还有 24 小时以上。
// 只判断 cert.pem 会在「有证书没私钥」或「两者不匹配」时返回不可用的 key 路径，
// 结果是 TLS 服务必然启动失败，而页面上只看到一句模糊的监听错误。
// 生成/写盘的任何错误都返回给调用方上报，不再 log.Fatal（那会让配置页一起消失）。
//
// 重签条件刻意收窄为「不可解析 / 即将过期 / 完全没有 SAN」：
// 只要证书带着 SAN，就可能是用户手工替换的正式证书或加了自定义域名的自签证书，
// 因为「本机 IP 变了」就覆盖它会让用户的证书与已导入的信任一起作废。
func ensureSelfSigned(dir, domain string) (string, string, error) {
	certFile := filepath.Join(dir, "cert.pem")
	keyFile := filepath.Join(dir, "key.pem")
	wantDNS, wantIPs := selfSignedSANs(domain)
	if pair, err := tls.LoadX509KeyPair(certFile, keyFile); err == nil {
		switch leaf := leafCert(&pair); {
		case leaf == nil:
			log.Printf("[https-front] 现有自签证书无法解析，重新生成")
		case time.Until(leaf.NotAfter) <= 24*time.Hour:
			log.Printf("[https-front] 自签证书已过期或 24 小时内到期（%s），重新生成", leaf.NotAfter.Format("2006-01-02"))
		case !certHasSAN(leaf):
			// 旧版本生成的自签证书只有 CN、没有 SAN。现代客户端（Chromium / Node / .NET）
			// 不再回退到 CN 校验，这种证书即使导入信任库也会报 ERR_CERT_AUTHORITY_INVALID。
			log.Printf("[https-front] 现有自签证书没有任何 SAN（旧版只写 CN），重新生成")
		default:
			// 这里不再因「本机 IP 不在证书里」重签：证书已有 SAN，可能包含用户自定义域名，
			// 也可能是用户手工换上的正式证书——重签会让已导入的信任瞬间失效。
			// 换网络导致的地址变化只记一条日志，不覆盖用户证书。
			if !certCoversAddrs(leaf, wantIPs) {
				log.Printf("[https-front] 现有证书未覆盖本机当前地址（%v），但证书已有 SAN，保留不重签", wantIPs)
			}
			return certFile, keyFile, nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		// 只有「文件还不存在」是正常首次运行；权限不足、内容损坏、公私钥不匹配都要留痕
		log.Printf("[https-front] 现有自签证书不可用，将重新生成: %v", err)
	}

	// 重签前先留存旧证书/私钥：用户手工替换过或导入过信任的证书一旦被覆盖就无法找回。
	// 备份失败不阻断重签（否则证书过期时服务直接起不来），但必须在日志里说清楚。
	backupCertPair(certFile, keyFile)

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return "", "", fmt.Errorf("生成自签私钥失败: %w", err)
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return "", "", fmt.Errorf("生成证书序列号失败: %w", err)
	}
	tmpl := x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: "IotaPanel HTTPS"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(825 * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		// 这两个字段就是「能不能被客户端接受」的关键：没有 SAN 的证书在
		// Chromium/Node/.NET 上会被直接判为无效，与是否导入信任库无关。
		DNSNames:    wantDNS,
		IPAddresses: wantIPs,
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &key.PublicKey, key)
	if err != nil {
		return "", "", fmt.Errorf("签发自签证书失败: %w", err)
	}
	kb, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return "", "", fmt.Errorf("编码自签私钥失败: %w", err)
	}
	// 写盘错误必须上报：以前忽略返回值，磁盘满/无权限时会返回一对不存在的路径，
	// 日志里只说「自签证书模式」，实际 TLS 永远起不来。
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		return "", "", fmt.Errorf("写入自签证书 %s 失败: %w", certFile, err)
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}), 0o600); err != nil {
		return "", "", fmt.Errorf("写入自签私钥 %s 失败: %w", keyFile, err)
	}
	return certFile, keyFile, nil
}

// selfSignedSANs 汇总自签证书应当覆盖的名字。
//
// 为什么必须写 SAN：现代客户端（Chromium / Node / .NET 这一套）早已不再回退到 CN 校验，
// 证书里没有 subjectAltName 时，即便把它导入系统信任库，握手后仍会报
// ERR_CERT_AUTHORITY_INVALID / 主机名不匹配——表现就是「配置全对、客户端死活连不上」。
// 覆盖范围取「本机所有在用的地址 + 回环 + 主机名 + 配置里填的域名」，
// 这样用 IP、主机名、localhost 三种写法访问都能通过校验。
func selfSignedSANs(domain string) (dns []string, ips []net.IP) {
	dns = []string{"localhost"}
	ips = []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback}
	if h, err := os.Hostname(); err == nil && h != "" && h != "localhost" {
		dns = append(dns, h)
	}
	for _, d := range splitDomains(domain) {
		// 配置里写的是 IP 就得进 IPAddresses：放进 DNSNames 依然匹配不上
		if ip := net.ParseIP(d); ip != nil {
			ips = append(ips, ip)
		} else {
			dns = append(dns, d)
		}
	}
	ifaces, err := net.Interfaces()
	if err == nil {
		for _, iface := range ifaces {
			if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
				continue
			}
			addrs, err := iface.Addrs()
			if err != nil {
				continue
			}
			for _, a := range addrs {
				var ip net.IP
				switch v := a.(type) {
				case *net.IPNet:
					ip = v.IP
				case *net.IPAddr:
					ip = v.IP
				}
				// 链路本地地址（fe80::）对客户端没意义，不进证书
				if ip == nil || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
					continue
				}
				ips = append(ips, ip)
			}
		}
	}
	return dedupeStrings(dns), dedupeIPs(ips)
}

// certHasSAN 判断证书是否至少带一个 SAN（IP 或 DNS）。
//
// 为什么只把「完全没有 SAN」当作重签理由：没有 SAN 的证书在 Chromium/Node/.NET 上
// 必然被判无效（它们不回退 CN 校验），必须升级；而「有 SAN 但本机地址变了」不足以
// 说明证书是过期的自签证书——它可能是用户手工换上的正式证书、或加了自定义域名
// （panel.lan 这类内网名）的自签证书，重签等于把用户的东西删掉。
func certHasSAN(leaf *x509.Certificate) bool {
	return leaf != nil && (len(leaf.DNSNames) > 0 || len(leaf.IPAddresses) > 0)
}

// backupCertPair 在重签前把现有 cert.pem / key.pem 另存为 *.bak-<时间戳>。
//
// 只备份存在的文件；失败只记日志不阻断——重签的目的是让 HTTPS 能起来，
// 因为备份写不进去就放弃重签，等于让过期证书把整个面板挡在外面。
func backupCertPair(certFile, keyFile string) {
	for _, src := range []string{certFile, keyFile} {
		data, err := os.ReadFile(src)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				log.Printf("[https-front] 备份旧证书失败（%s，继续重签）: %v", filepath.Base(src), err)
			}
			continue
		}
		dst := certBackupName(src)
		if err := os.WriteFile(dst, data, 0o600); err != nil {
			log.Printf("[https-front] 备份旧证书失败（%s → %s，继续重签）: %v",
				filepath.Base(src), filepath.Base(dst), err)
			continue
		}
		log.Printf("[https-front] 已备份旧证书 %s → %s", filepath.Base(src), filepath.Base(dst))
	}
}

// certBackupName 生成 cert.pem.bak-20060102-150405 形式的备份名。
// 时间戳精确到秒，同一秒内连续重签会加序号后缀，避免把上一份备份又覆盖掉。
func certBackupName(src string) string {
	base := src + ".bak-" + time.Now().Format("20060102-150405")
	name := base
	// 任何 Stat 错误都当作「这个名字可用」：真正的写入错误交给 os.WriteFile 报出来，
	// 不在探测阶段死循环。
	for i := 2; ; i++ {
		if _, err := os.Stat(name); err != nil {
			return name
		}
		name = base + "-" + strconv.Itoa(i)
	}
}

// certCoversAddrs 判断现有证书是否覆盖本机当前地址。
//
// 注意：它已不再决定「要不要重签」（见 certHasSAN），只用于启动日志提示与测试断言；
// 用它当重签条件会让每次换网络都作废用户已导入的信任。
func certCoversAddrs(leaf *x509.Certificate, want []net.IP) bool {
	if leaf == nil || len(leaf.IPAddresses) == 0 {
		return false
	}
	for _, w := range want {
		for _, got := range leaf.IPAddresses {
			if got.Equal(w) {
				return true
			}
		}
	}
	return false
}

func dedupeStrings(in []string) []string {
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

func dedupeIPs(in []net.IP) []net.IP {
	seen := make(map[string]bool, len(in))
	out := make([]net.IP, 0, len(in))
	for _, ip := range in {
		if ip == nil {
			continue
		}
		k := ip.String()
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, ip)
	}
	return out
}

// leafCert 取证书叶子：新版 Go 的 LoadX509KeyPair 会填好 Leaf，否则自行解析首张证书。
func leafCert(pair *tls.Certificate) *x509.Certificate {
	if pair.Leaf != nil {
		return pair.Leaf
	}
	if len(pair.Certificate) == 0 {
		return nil
	}
	c, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return nil
	}
	return c
}

func splitDomains(s string) []string {
	var out []string
	for _, d := range strings.Split(s, ",") {
		if d = strings.TrimSpace(d); d != "" {
			out = append(out, d)
		}
	}
	return out
}
