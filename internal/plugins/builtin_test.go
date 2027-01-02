// SPDX-License-Identifier: Apache-2.0
//
// Copyright (C) 2026 plainfate <https://github.com/plainfate>

package plugins

import (
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type memStore struct{ installed, keepalive map[string]bool }

func (s *memStore) IsInstalled(n string) bool           { return s.installed[n] }
func (s *memStore) IsKeepalive(n string) bool           { return s.keepalive[n] }
func (s *memStore) SetKeepalive(n string, v bool) error { s.keepalive[n] = v; return nil }

// 单进程多插件模式：内置插件在面板进程内直接以 HTTP handler 承载。
func TestBuiltinPluginRunsInProcess(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, "plugins", "hello")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	src, err := os.ReadFile("../../plugins/hello/manifest.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "manifest.yaml"), src, 0o644); err != nil {
		t.Fatal(err)
	}
	// 故意不创建任何可执行文件：进程内插件不应需要子进程入口。
	store := &memStore{installed: map[string]bool{"hello": true}, keepalive: map[string]bool{}}
	m := NewManager(home, 0, 20000, 20100, store, slog.New(slog.NewTextHandler(io.Discard, nil)))
	rt, err := m.Start("hello")
	if err != nil {
		t.Fatalf("Start builtin failed: %v", err)
	}
	if rt.PID() != os.Getpid() {
		t.Fatalf("in-process plugin should share panel PID %d, got %d", os.Getpid(), rt.PID())
	}
	resp, err := http.Get("http://127.0.0.1:" + itoa(rt.Port()) + "/api/info")
	if err != nil {
		t.Fatalf("GET plugin: %v", err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status=%d body=%s", resp.StatusCode, b)
	}
	if err := m.Stop("hello"); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	time.Sleep(50 * time.Millisecond)
	if _, err := http.Get("http://127.0.0.1:" + itoa(rt.Port()) + "/api/info"); err == nil {
		t.Fatal("plugin handler still responding after Stop")
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}
