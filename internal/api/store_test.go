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

package api

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"testing"
)

// buildPluginPackage 构造内存中的 gzip+tar 插件包：entries 为 相对路径 -> 内容。
func buildPluginPackage(t *testing.T, entries map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, content := range entries {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(content)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// buildPluginPackageWithLink 构造含符号链接条目的插件包（用于验证「只接受普通文件」）。
func buildPluginPackageWithLink(t *testing.T, linkName, target string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	content := "name: demo\n"
	if err := tw.WriteHeader(&tar.Header{Name: "demo/manifest.yaml", Mode: 0o644, Size: int64(len(content)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte(content)); err != nil {
		t.Fatal(err)
	}
	if err := tw.WriteHeader(&tar.Header{Name: linkName, Linkname: target, Typeflag: tar.TypeSymlink}); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestUnpackPluginPackageValid(t *testing.T) {
	data := buildPluginPackage(t, map[string]string{
		"demo/manifest.yaml": "name: demo\n",
		"demo/bin/run":       "#!/bin/sh\n",
	})
	dir := t.TempDir()
	name, err := unpackPluginPackageTo(bytes.NewReader(data), dir)
	if err != nil {
		t.Fatalf("valid package rejected: %v", err)
	}
	if name != "demo" {
		t.Fatalf("top dir = %q, want demo", name)
	}
	if _, err := os.Stat(filepath.Join(dir, "manifest.yaml")); err != nil {
		t.Fatalf("manifest.yaml 未落盘: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "bin", "run")); err != nil {
		t.Fatalf("bin/run 未落盘: %v", err)
	}
}

func TestUnpackPluginPackageRejectsTraversal(t *testing.T) {
	data := buildPluginPackage(t, map[string]string{
		"../../etc/cron.d/evil": "x",
	})
	if _, err := unpackPluginPackageTo(bytes.NewReader(data), t.TempDir()); err == nil {
		t.Fatal("path traversal accepted")
	}
}

func TestUnpackPluginPackageRejectsMultipleTopDirs(t *testing.T) {
	data := buildPluginPackage(t, map[string]string{
		"a/manifest.yaml": "name: a\n",
		"b/manifest.yaml": "name: b\n",
	})
	if _, err := unpackPluginPackageTo(bytes.NewReader(data), t.TempDir()); err == nil {
		t.Fatal("multiple top-level dirs accepted")
	}
}

func TestUnpackPluginPackageRequiresManifest(t *testing.T) {
	data := buildPluginPackage(t, map[string]string{
		"demo/readme.txt": "hi",
	})
	if _, err := unpackPluginPackageTo(bytes.NewReader(data), t.TempDir()); err == nil {
		t.Fatal("package without manifest.yaml accepted")
	}
}

func TestUnpackPluginPackageRejectsNonGzip(t *testing.T) {
	if _, err := unpackPluginPackageTo(bytes.NewReader([]byte("this is not gzip")), t.TempDir()); err == nil {
		t.Fatal("non-gzip payload accepted")
	}
}

func TestUnpackPluginPackageRejectsSymlink(t *testing.T) {
	data := buildPluginPackageWithLink(t, "demo/link", "/etc/passwd")
	if _, err := unpackPluginPackageTo(bytes.NewReader(data), t.TempDir()); err == nil {
		t.Fatal("符号链接条目被接受了（可用来穿透目录读任意文件）")
	}
}
