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
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// setRoot 把包级根目录指向测试临时目录（模拟 FM_ROOT），返回根路径。
func setRoot(t *testing.T, dir string) string {
	t.Helper()
	old := root
	root = dir
	t.Cleanup(func() { root = old })
	return dir
}

// symlinkOrSkip 创建符号链接；Windows 上没有开发者模式/管理员权限时会失败，
// 这种环境下「软链越界」这条用例无从构造，跳过而不是误报失败。
func symlinkOrSkip(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("当前环境无法创建符号链接，跳过用例: %v", err)
	}
}

// dirLinkOrSkip 创建「指向目录的链接」：Unix 用符号链接，Windows 上符号链接需要特权，
// 于是退化为 junction（mklink /J，普通用户即可创建）。
//
// 两者的差别正是 Windows 侧必须写清的地方：Go 的 Lstat 只在 IO_REPARSE_TAG_SYMLINK 上
// 置 ModeSymlink，junction 的属性里既没有目录位也没有链接位（只有 REPARSE_POINT），
// 所以按「普通文件」去复制它会在 io.Copy 阶段报出难以理解的错误；
// copyPath 的 default 分支因此把这类条目统一归入「非普通文件」跳过。
func dirLinkOrSkip(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err == nil {
		return
	}
	if runtime.GOOS != "windows" {
		t.Skip("当前环境无法创建符号链接，跳过用例")
	}
	if err := exec.Command("cmd", "/c", "mklink", "/J", link, target).Run(); err != nil {
		t.Skipf("当前环境无法创建 junction，跳过用例: %v", err)
	}
	// junction 不是链接，RemoveAll 清理时会顺着它删目标内容，必须先用 rmdir 拆掉联接
	t.Cleanup(func() { _ = exec.Command("cmd", "/c", "rmdir", link).Run() })
}

func mustWrite(t *testing.T, path, content string) {
	t.Helper()
	if dir := filepath.Dir(path); dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func mustRead(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取 %s 失败: %v", path, err)
	}
	return string(b)
}

// TestCopyPathSkipsDirLink 守 P1：根目录内一个指向根外目录的链接，
// 递归复制绝不能读取它的内容，只能跳过并上报。
// Unix 用符号链接，Windows 用 junction（无需特权的等价物），因此这条用例在
// 两个平台上都能真跑，只是链接机制不同。
func TestCopyPathSkipsDirLink(t *testing.T) {
	rootDir := t.TempDir()
	outside := t.TempDir()
	mustWrite(t, filepath.Join(outside, "secret.txt"), "TOP-SECRET")
	mustWrite(t, filepath.Join(rootDir, "src", "a.txt"), "hello")
	dirLinkOrSkip(t, outside, filepath.Join(rootDir, "src", "linkdir"))

	dst := filepath.Join(rootDir, "dst")
	skipped, err := copyPath(filepath.Join(rootDir, "src"), dst)
	if err != nil {
		t.Fatalf("copyPath: %v", err)
	}
	if len(skipped) != 1 || !strings.HasSuffix(filepath.ToSlash(skipped[0]), "/src/linkdir") {
		t.Fatalf("应跳过 1 个目录链接，实际 %v", skipped)
	}
	if got := mustRead(t, filepath.Join(dst, "a.txt")); got != "hello" {
		t.Fatalf("普通文件应被复制，实际内容 %q", got)
	}
	// 关键断言：链接条目不得出现在目标目录里（既没复制链接，也没读出链接目标）
	if _, err := os.Lstat(filepath.Join(dst, "linkdir")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("目录链接不应被复制（err=%v）", err)
	}
	// 再确认目标目录里只有普通文件，secret.txt 的内容没被读出来
	entries, err := os.ReadDir(dst)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() != "a.txt" {
			t.Fatalf("目标目录出现意外条目 %q", e.Name())
		}
	}
}

// TestCopyPathSkipsFileLink 覆盖「指向根外单个文件」的软链——这条只有真符号链接能造，
// Windows 上无特权时跳过（junction 只能指向目录）。
func TestCopyPathSkipsFileLink(t *testing.T) {
	rootDir := t.TempDir()
	outside := t.TempDir()
	mustWrite(t, filepath.Join(outside, "secret.txt"), "TOP-SECRET")
	mustWrite(t, filepath.Join(rootDir, "src", "a.txt"), "hello")
	symlinkOrSkip(t, filepath.Join(outside, "secret.txt"), filepath.Join(rootDir, "src", "linkfile.txt"))

	dst := filepath.Join(rootDir, "dst")
	skipped, err := copyPath(filepath.Join(rootDir, "src"), dst)
	if err != nil {
		t.Fatalf("copyPath: %v", err)
	}
	if len(skipped) != 1 {
		t.Fatalf("应跳过 1 个文件软链，实际 %v", skipped)
	}
	if _, err := os.Lstat(filepath.Join(dst, "linkfile.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("文件软链不应被复制（err=%v）", err)
	}
	if got := mustRead(t, filepath.Join(outside, "secret.txt")); got != "TOP-SECRET" {
		t.Fatalf("链接目标不应被改动: %q", got)
	}
}

// TestCopyAPIReturnsSkipped 确认跳过清单会经 API 返回给前端（否则用户以为链接内容也复制了）。
func TestCopyAPIReturnsSkipped(t *testing.T) {
	rootDir := t.TempDir()
	setRoot(t, rootDir)
	outside := t.TempDir()
	mustWrite(t, filepath.Join(outside, "secret.txt"), "TOP-SECRET")
	mustWrite(t, filepath.Join(rootDir, "src", "a.txt"), "hello")
	dirLinkOrSkip(t, outside, filepath.Join(rootDir, "src", "linkdir"))
	if err := os.MkdirAll(filepath.Join(rootDir, "dst"), 0o755); err != nil {
		t.Fatal(err)
	}

	body := `{"paths":["/src"],"dest":"/dst"}`
	rec := httptest.NewRecorder()
	handleCopy(rec, httptest.NewRequest(http.MethodPost, "/api/copy", strings.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("复制应成功，状态 %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		OK      bool     `json:"ok"`
		Done    []string `json:"done"`
		Failed  []string `json:"failed"`
		Skipped []string `json:"skipped"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("响应不是合法 JSON: %v (%s)", err, rec.Body.String())
	}
	if !resp.OK || len(resp.Done) != 1 {
		t.Fatalf("复制结果异常: %+v", resp)
	}
	if len(resp.Skipped) != 1 || !strings.HasSuffix(filepath.ToSlash(resp.Skipped[0]), "/src/linkdir") {
		t.Fatalf("skipped 应包含被跳过的软链，实际 %v", resp.Skipped)
	}
}

// TestVerifyWithinRejectsSymlinkSwap 模拟 TOCTOU：
// resolve 校验通过之后，把根内目录换成指向根外的软链，再执行破坏性操作必须被拒绝。
func TestVerifyWithinRejectsSymlinkSwap(t *testing.T) {
	rootDir := t.TempDir()
	setRoot(t, rootDir)
	outside := t.TempDir()
	mustWrite(t, filepath.Join(outside, "victim.txt"), "keep me")
	if err := os.MkdirAll(filepath.Join(rootDir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}

	// 第一步：正常状态下 resolve 通过（这一步等价于「用户点删除时」的校验）
	p, err := resolve("/sub")
	if err != nil {
		t.Fatalf("初始 resolve 应通过: %v", err)
	}
	rr, err := realRoot()
	if err != nil {
		t.Fatal(err)
	}
	if got, err := verifyWithin(p); err != nil || !within(rr, got) {
		t.Fatalf("初始状态应通过复核: %q, %v", got, err)
	}

	// 第二步：把 sub 换成指向根外的软链（攻击者做的事）
	if err := os.RemoveAll(filepath.Join(rootDir, "sub")); err != nil {
		t.Fatal(err)
	}
	symlinkOrSkip(t, outside, filepath.Join(rootDir, "sub"))

	// 第三步：再复核必须拒绝——否则 RemoveAll/Rename 会顺着链接打到根外
	if _, err := verifyWithin(p); !errors.Is(err, errOutOfRange) {
		t.Fatalf("软链换成根外目录后应返回 errOutOfRange，实际 %v", err)
	}
	// 同一路径重新 resolve 也必须拒绝（两道闸互相独立）
	if _, err := resolve("/sub"); !errors.Is(err, errOutOfRange) {
		t.Fatalf("resolve 也应拒绝根外软链，实际 %v", err)
	}
}

// TestDeleteHandlerDoesNotFollowSymlink 守「删除含软链的目录不会波及链接目标」。
func TestDeleteHandlerDoesNotFollowSymlink(t *testing.T) {
	rootDir := t.TempDir()
	setRoot(t, rootDir)
	outside := t.TempDir()
	mustWrite(t, filepath.Join(outside, "victim.txt"), "keep me")
	if err := os.MkdirAll(filepath.Join(rootDir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	symlinkOrSkip(t, outside, filepath.Join(rootDir, "sub", "linkdir"))

	rec := httptest.NewRecorder()
	handleDelete(rec, httptest.NewRequest(http.MethodPost, "/api/delete", strings.NewReader(`{"path":"/sub"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("删除应成功，状态 %d: %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(rootDir, "sub")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("sub 应被删除: %v", err)
	}
	// 链接目标必须完好——RemoveAll 只删链接本身，绝不能递归进目标
	if got := mustRead(t, filepath.Join(outside, "victim.txt")); got != "keep me" {
		t.Fatalf("链接目标被破坏: %q", got)
	}
}

// TestVerifyWithinAllowsMissingTail 新建文件/目录时目标尚不存在，复核不能误拒。
func TestVerifyWithinAllowsMissingTail(t *testing.T) {
	rootDir := t.TempDir()
	setRoot(t, rootDir)

	p, err := resolve("/newdir/newfile.txt")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	got, err := verifyWithin(p)
	if err != nil {
		t.Fatalf("不存在的目标应通过复核: %v", err)
	}
	rr, err := realRoot()
	if err != nil {
		t.Fatal(err)
	}
	if !within(rr, got) {
		t.Fatalf("复核结果越界: %q (root=%q)", got, rr)
	}
	if filepath.Base(got) != "newfile.txt" {
		t.Fatalf("复核结果应保留文件名，实际 %q", got)
	}
	// 根目录自身作为目标（如上传到 "/"）也要通过
	root2, err := resolve("/")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := verifyWithin(root2); err != nil {
		t.Fatalf("根目录应通过复核: %v", err)
	}
}

// TestWithinLexical 覆盖 within 的边界口径（相等 / 子目录 / 父目录 / 同前缀兄弟目录）。
func TestWithinLexical(t *testing.T) {
	base := filepath.Join(t.TempDir(), "root")
	cases := []struct {
		target string
		want   bool
	}{
		{base, true},
		{filepath.Join(base, "a"), true},
		{filepath.Join(base, "a", "b"), true},
		{filepath.Dir(base), false},
		{filepath.Join(base, "..", "evil"), false},
		// 同前缀但不是子目录（root 与 rootx）
		{base + "x", false},
	}
	for _, c := range cases {
		if got := within(base, c.target); got != c.want {
			t.Errorf("within(%q, %q) = %v, want %v", base, c.target, got, c.want)
		}
	}
}
