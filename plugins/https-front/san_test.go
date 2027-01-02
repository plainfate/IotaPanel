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
	"crypto/tls"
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

// TestSelfSignedSANs 守的是「自签证书必须覆盖本机地址」。
// 现代客户端（Chromium / Node / .NET）不回退到 CN 校验：证书没有 subjectAltName 时，
// 即使导入系统信任库也会报 ERR_CERT_AUTHORITY_INVALID，表现为「配置全对却连不上」。
func TestSelfSignedSANs(t *testing.T) {
	dns, ips := selfSignedSANs("panel.lan,10.1.2.3")

	if !slices.Contains(dns, "localhost") {
		t.Errorf("DNSNames 应包含 localhost，实际 %v", dns)
	}
	if !slices.Contains(dns, "panel.lan") {
		t.Errorf("配置里的域名应进 DNSNames，实际 %v", dns)
	}
	if !slices.ContainsFunc(ips, func(ip net.IP) bool { return ip.Equal(net.IPv4(127, 0, 0, 1)) }) {
		t.Errorf("IPAddresses 应包含 127.0.0.1，实际 %v", ips)
	}
	// 配置里写的是 IP 时必须进 IPAddresses，放进 DNSNames 依然匹配不上
	if !slices.ContainsFunc(ips, func(ip net.IP) bool { return ip.Equal(net.ParseIP("10.1.2.3")) }) {
		t.Errorf("配置里的 IP 应进 IPAddresses，实际 %v", ips)
	}
}

// TestEnsureSelfSignedWritesSAN 验证落盘的自签证书确实带 SAN（不只是模板里填了）。
func TestEnsureSelfSignedWritesSAN(t *testing.T) {
	dir := t.TempDir()
	certFile, keyFile, err := ensureSelfSigned(dir, "")
	if err != nil {
		t.Fatalf("ensureSelfSigned: %v", err)
	}
	pair, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		t.Fatalf("加载生成的自签证书失败: %v", err)
	}
	leaf := leafCert(&pair)
	if leaf == nil {
		t.Fatal("证书无法解析")
	}
	if len(leaf.DNSNames) == 0 || len(leaf.IPAddresses) == 0 {
		t.Fatalf("证书缺少 SAN：DNS=%v IP=%v", leaf.DNSNames, leaf.IPAddresses)
	}
	if !certCoversAddrs(leaf, []net.IP{net.IPv4(127, 0, 0, 1)}) {
		t.Error("证书未覆盖 127.0.0.1，本机 localhost 访问会被客户端拒绝")
	}
}

// TestEnsureSelfSignedUpgradesLegacyCNOnly 守升级路径：
// 旧版本生成的是「只有 CN、没有 SAN」的证书，必须被识别并重签，
// 否则老用户升级后客户端照样连不上。
func TestEnsureSelfSignedUpgradesLegacyCNOnly(t *testing.T) {
	dir := t.TempDir()
	writeLegacyCertOnlyCN(t, dir)

	certFile, _, err := ensureSelfSigned(dir, "")
	if err != nil {
		t.Fatalf("ensureSelfSigned: %v", err)
	}
	raw, err := os.ReadFile(certFile)
	if err != nil {
		t.Fatal(err)
	}
	blk, _ := pem.Decode(raw)
	if blk == nil {
		t.Fatal("证书不是 PEM 格式")
	}
	leaf, err := x509.ParseCertificate(blk.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if len(leaf.IPAddresses) == 0 {
		t.Fatal("旧式无 SAN 证书没有被重签（IPAddresses 仍为空）")
	}
}

// writeLegacyCertOnlyCN 造一张「只有 CN、没有 SAN」的旧式自签证书。
func writeLegacyCertOnlyCN(t *testing.T, dir string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "IotaPanel HTTPS"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(365 * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	kb, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cert.pem"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "key.pem"), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}), 0o600); err != nil {
		t.Fatal(err)
	}
}
