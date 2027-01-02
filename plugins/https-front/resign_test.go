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
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// TestEnsureSelfSignedKeepsCertWithForeignIP 守 P1：
// 用户手工换上的证书（带自定义域名 SAN，但 IP 与本机当前地址不同）不得被自动重签。
// 以前的条件是「证书没覆盖本机 IP 就重签」，换一次网络就把用户的证书和信任全废掉。
func TestEnsureSelfSignedKeepsCertWithForeignIP(t *testing.T) {
	dir := t.TempDir()
	writeSANCert(t, dir, []string{"panel.example.com", "panel.lan"},
		[]net.IP{net.ParseIP("10.99.99.99")}, time.Now().Add(365*24*time.Hour))

	before := mustReadFile(t, filepath.Join(dir, "cert.pem"))
	beforeKey := mustReadFile(t, filepath.Join(dir, "key.pem"))

	certFile, keyFile, err := ensureSelfSigned(dir, "")
	if err != nil {
		t.Fatalf("ensureSelfSigned: %v", err)
	}
	if certFile != filepath.Join(dir, "cert.pem") || keyFile != filepath.Join(dir, "key.pem") {
		t.Fatalf("应返回既有证书路径，实际 %s / %s", certFile, keyFile)
	}
	if got := mustReadFile(t, certFile); string(got) != string(before) {
		t.Fatal("证书已有 SAN（含自定义域名）时不得重签，但 cert.pem 被改写")
	}
	if got := mustReadFile(t, keyFile); string(got) != string(beforeKey) {
		t.Fatal("证书未重签时 key.pem 不得被改写")
	}
	if baks := certBackups(t, dir); len(baks) != 0 {
		t.Fatalf("未重签时不应产生备份，实际 %v", baks)
	}
	// 顺带确认这张「用户证书」确实不覆盖本机地址，否则本用例没有守住目标条件
	leaf := parseCertPEM(t, before)
	if certCoversAddrs(leaf, []net.IP{net.IPv4(127, 0, 0, 1)}) {
		t.Fatal("测试前提不成立：构造的证书意外覆盖了本机回环地址")
	}
	if !certHasSAN(leaf) {
		t.Fatal("测试前提不成立：构造的证书应带 SAN")
	}
}

// TestEnsureSelfSignedKeepsDNSOnlyCert：只有 DNSNames、没有 IPAddresses 的证书也算「有 SAN」，
// 同样不重签（用户可能只做了内网域名证书）。
func TestEnsureSelfSignedKeepsDNSOnlyCert(t *testing.T) {
	dir := t.TempDir()
	writeSANCert(t, dir, []string{"panel.home.arpa"}, nil, time.Now().Add(365*24*time.Hour))

	before := mustReadFile(t, filepath.Join(dir, "cert.pem"))
	if _, _, err := ensureSelfSigned(dir, ""); err != nil {
		t.Fatalf("ensureSelfSigned: %v", err)
	}
	if got := mustReadFile(t, filepath.Join(dir, "cert.pem")); string(got) != string(before) {
		t.Fatal("只有 DNS SAN 的证书也不应被重签")
	}
}

// TestEnsureSelfSignedResignsLegacyNoSANWithBackup 守升级路径 + 备份：
// 旧版「只有 CN、没有 SAN」的证书必须被重签，且重签前把旧证书/私钥备份成 .bak-<时间戳>。
func TestEnsureSelfSignedResignsLegacyNoSANWithBackup(t *testing.T) {
	dir := t.TempDir()
	writeLegacyCertOnlyCN(t, dir) // 复用 san_test.go 里的造证书逻辑（同包）
	oldCert := mustReadFile(t, filepath.Join(dir, "cert.pem"))
	oldKey := mustReadFile(t, filepath.Join(dir, "key.pem"))

	certFile, keyFile, err := ensureSelfSigned(dir, "")
	if err != nil {
		t.Fatalf("ensureSelfSigned: %v", err)
	}
	leaf := parseCertPEM(t, mustReadFile(t, certFile))
	if len(leaf.IPAddresses) == 0 || len(leaf.DNSNames) == 0 {
		t.Fatalf("重签后必须带完整 SAN，实际 DNS=%v IP=%v", leaf.DNSNames, leaf.IPAddresses)
	}
	// 0.3.15 行为保留：DNS 里必须有 localhost 与主机名
	if !slices.Contains(leaf.DNSNames, "localhost") {
		t.Fatalf("SAN DNSNames 应含 localhost，实际 %v", leaf.DNSNames)
	}
	if h, herr := os.Hostname(); herr == nil && h != "" && h != "localhost" && !slices.Contains(leaf.DNSNames, h) {
		t.Fatalf("SAN DNSNames 应含主机名 %q，实际 %v", h, leaf.DNSNames)
	}

	certBaks := globBackups(t, certFile)
	keyBaks := globBackups(t, keyFile)
	if len(certBaks) != 1 || len(keyBaks) != 1 {
		t.Fatalf("重签前应各留 1 份备份，实际 cert=%v key=%v", certBaks, keyBaks)
	}
	if got := mustReadFile(t, certBaks[0]); string(got) != string(oldCert) {
		t.Fatal("备份的 cert.pem 应与重签前的旧证书逐字节一致")
	}
	if got := mustReadFile(t, keyBaks[0]); string(got) != string(oldKey) {
		t.Fatal("备份的 key.pem 应与重签前的旧私钥逐字节一致")
	}
	if !filepath.IsAbs(certBaks[0]) || filepath.Dir(certBaks[0]) != dir {
		t.Fatalf("备份应留在证书同目录: %s", certBaks[0])
	}
}

// TestEnsureSelfSignedResignsExpiringSoonWithBackup：24 小时内到期同样重签，且备份旧证书。
func TestEnsureSelfSignedResignsExpiringSoonWithBackup(t *testing.T) {
	dir := t.TempDir()
	// 有 SAN、覆盖当前地址，但只剩 2 小时：必须重签
	writeSANCert(t, dir, []string{"localhost"}, []net.IP{net.IPv4(127, 0, 0, 1)},
		time.Now().Add(2*time.Hour))
	oldCert := mustReadFile(t, filepath.Join(dir, "cert.pem"))

	certFile, _, err := ensureSelfSigned(dir, "")
	if err != nil {
		t.Fatalf("ensureSelfSigned: %v", err)
	}
	leaf := parseCertPEM(t, mustReadFile(t, certFile))
	if time.Until(leaf.NotAfter) <= 24*time.Hour {
		t.Fatalf("即将过期的证书应被换成长期证书，实际到期 %s", leaf.NotAfter)
	}
	baks := globBackups(t, certFile)
	if len(baks) != 1 || string(mustReadFile(t, baks[0])) != string(oldCert) {
		t.Fatalf("重签前应备份旧证书，实际 %v", baks)
	}
}

// TestEnsureSelfSignedFirstRunNoBackup：首次运行（目录里没有证书）不该产生备份文件。
func TestEnsureSelfSignedFirstRunNoBackup(t *testing.T) {
	dir := t.TempDir()
	if _, _, err := ensureSelfSigned(dir, ""); err != nil {
		t.Fatalf("ensureSelfSigned: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() != "cert.pem" && e.Name() != "key.pem" {
			t.Fatalf("首次运行不该产生额外文件，出现 %q", e.Name())
		}
	}
}

// TestCertBackupNameAvoidsOverwrite 同一秒内连续重签不能把上一份备份覆盖掉
// （时间戳只精确到秒，必须靠序号后缀区分）。
func TestCertBackupNameAvoidsOverwrite(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "cert.pem")
	first := certBackupName(src)
	if err := os.WriteFile(first, []byte("old-cert"), 0o600); err != nil {
		t.Fatal(err)
	}
	second := certBackupName(src)
	if second == first {
		t.Fatalf("已有备份 %s 时不应复用同名路径", first)
	}
	if string(mustReadFile(t, first)) != "old-cert" {
		t.Fatal("旧备份被覆盖了")
	}
}

// writeSANCert 造一张带指定 SAN 的自签证书（模拟用户手工替换的证书）。
func writeSANCert(t *testing.T, dir string, dns []string, ips []net.IP, notAfter time.Time) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("生成测试私钥失败: %v", err)
	}
	tmpl := x509.Certificate{
		SerialNumber: big.NewInt(42),
		Subject:      pkix.Name{CommonName: "user-supplied"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     dns,
		IPAddresses:  ips,
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("签发测试证书失败: %v", err)
	}
	kb, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatalf("编码测试私钥失败: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cert.pem"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatalf("写入测试证书失败: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "key.pem"), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}), 0o600); err != nil {
		t.Fatalf("写入测试私钥失败: %v", err)
	}
}

// parseCertPEM 解析 PEM 里的首张证书。
func parseCertPEM(t *testing.T, raw []byte) *x509.Certificate {
	t.Helper()
	blk, _ := pem.Decode(raw)
	if blk == nil {
		t.Fatalf("不是 PEM 格式: %q", string(raw[:min(len(raw), 64)]))
	}
	leaf, err := x509.ParseCertificate(blk.Bytes)
	if err != nil {
		t.Fatalf("解析证书失败: %v", err)
	}
	return leaf
}

// globBackups 列出某个证书/私钥文件的 .bak-<时间戳> 备份。
func globBackups(t *testing.T, src string) []string {
	t.Helper()
	matches, err := filepath.Glob(src + ".bak-*")
	if err != nil {
		t.Fatalf("匹配备份失败: %v", err)
	}
	return matches
}

// certBackups 列出目录里所有证书/私钥备份。
func certBackups(t *testing.T, dir string) []string {
	t.Helper()
	out := globBackups(t, filepath.Join(dir, "cert.pem"))
	return append(out, globBackups(t, filepath.Join(dir, "key.pem"))...)
}
