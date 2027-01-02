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

//go:build !windows

// 平台相关：Unix（Linux / macOS）上的 PTY 桥接实现。
//
// github.com/creack/pty 依赖 unix 的伪终端接口，Windows 上既不能编译也不能工作，
// 因此所有 PTY 代码都放在本文件；Windows 侧见 term_windows.go。
package main

import (
	"encoding/json"
	"log"
	"net/http"
	"os"
	"os/exec"
	"sync"
	"time"

	"github.com/creack/pty"
	"github.com/gorilla/websocket"
)

const (
	// platformTermSupported 本平台是否支持网页终端
	platformTermSupported = true
	// platformTermReason 不支持时的原因（本平台为空）
	platformTermReason = ""

	// pongWait 读超时：客户端须在此期间内回 pong（浏览器自动回）或有任何上行数据，
	// 否则认定连接已半开并主动断开，避免 PTY 输出协程一直挂到内核超时。
	pongWait = 60 * time.Second
	// pingPeriod 服务端主动 ping 的间隔，需明显小于 pongWait 以留出重试余量
	pingPeriod = 25 * time.Second
	// writeWait 单次写入（含 ping 控制帧）的超时时间
	writeWait = 10 * time.Second
	// maxMessageSize 单帧上限 1MB：足够一次大段粘贴，同时挡住恶意超大帧
	maxMessageSize = 1 << 20

	// defaultCols/defaultRows 建立 PTY 后的默认窗口尺寸（前端连上后会立即发 resize 覆盖）
	defaultCols = 80
	defaultRows = 24
)

// wsResizeMsg 前端发来的控制消息。普通文本/二进制直接写入 PTY，
// 只有 {"type":"resize","cols":..,"rows":..} 会调整窗口尺寸。
type wsResizeMsg struct {
	Type string `json:"type"`
	Cols uint16 `json:"cols"`
	Rows uint16 `json:"rows"`
}

// handleWS 建立 WebSocket，桥接浏览器与 PTY。
func handleWS(w http.ResponseWriter, r *http.Request) {
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return // Upgrade 内部已回写握手错误响应
	}
	defer conn.Close()

	// 防恶意超大帧，并启用读超时：任何一次 pong 都会把超时往后推
	conn.SetReadLimit(maxMessageSize)
	_ = conn.SetReadDeadline(time.Now().Add(pongWait))
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(pongWait))
	})

	cmd := exec.Command(shellPath())
	cmd.Env = buildShellEnv() // 白名单环境变量，绝不透传面板密钥
	if dir := homeDir(); dir != "" {
		cmd.Dir = dir
	}
	f, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: defaultCols, Rows: defaultRows})
	if err != nil {
		log.Printf("[terminal] 启动 shell 失败: %v", err)
		_ = writeWS(conn, &sync.Mutex{}, websocket.TextMessage,
			[]byte("\r\n\x1b[31m[启动 shell 失败: "+err.Error()+"]\x1b[0m\r\n"))
		return
	}
	// 清理阶段的 Close/Kill/Wait 失败不会改变「连接已结束」的事实；主流程错误已单独处理，
	// 这里只做尽力回收，避免清理错误掩盖真正的失败原因。
	defer func() {
		// 连接结束时关闭 PTY 并回收 shell 进程，避免留下孤儿进程
		_ = f.Close()
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		_ = cmd.Wait()
	}()

	var writeMu sync.Mutex // gorilla/websocket 不允许并发写，所有写操作共用此锁
	done := make(chan struct{})
	defer close(done)

	// PTY -> WebSocket（输出）
	go func() {
		buf := make([]byte, 32*1024)
		for {
			n, err := f.Read(buf)
			if n > 0 {
				if werr := writeWS(conn, &writeMu, websocket.BinaryMessage, buf[:n]); werr != nil {
					_ = conn.Close() // 写失败：关闭连接让读循环退出
					return
				}
			}
			if err != nil {
				// shell 退出（pty 返回 EIO）时明确告诉前端，并关闭连接触发重连 UI
				_ = writeWS(conn, &writeMu, websocket.TextMessage,
					[]byte("\r\n\x1b[33m[shell 已退出]\x1b[0m\r\n"))
				_ = conn.Close()
				return
			}
		}
	}()

	// 定期 ping：探测半开连接，并让中间设备保持映射
	go func() {
		ticker := time.NewTicker(pingPeriod)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				if err := writeWS(conn, &writeMu, websocket.PingMessage, nil); err != nil {
					_ = conn.Close()
					return
				}
			}
		}
	}()

	// WebSocket -> PTY（输入 + 尺寸调整）
	for {
		_, data, err := conn.ReadMessage()
		if err != nil {
			return
		}
		_ = conn.SetReadDeadline(time.Now().Add(pongWait)) // 上行数据同样视为存活

		var msg wsResizeMsg
		if json.Unmarshal(data, &msg) == nil && msg.Type == "resize" && msg.Cols > 0 && msg.Rows > 0 {
			_ = pty.Setsize(f, &pty.Winsize{Rows: msg.Rows, Cols: msg.Cols})
			continue
		}
		if _, werr := f.Write(data); werr != nil {
			return
		}
	}
}

// writeWS 带写超时与互斥的写入，避免并发写导致 panic 或半开连接一直阻塞
func writeWS(conn *websocket.Conn, mu *sync.Mutex, messageType int, data []byte) error {
	mu.Lock()
	defer mu.Unlock()
	if err := conn.SetWriteDeadline(time.Now().Add(writeWait)); err != nil {
		return err
	}
	return conn.WriteMessage(messageType, data)
}

// shellPath 选择要启动的 shell：优先 $SHELL，其次 bash，最后 sh
func shellPath() string {
	if s := os.Getenv("SHELL"); s != "" {
		if st, err := os.Stat(s); err == nil && !st.IsDir() {
			return s
		}
	}
	for _, cand := range []string{"/bin/bash", "/bin/sh"} {
		if st, err := os.Stat(cand); err == nil && !st.IsDir() {
			return cand
		}
	}
	return "/bin/sh"
}

// homeDir 返回可用的家目录作为 shell 工作目录（不可用时返回空串，表示继承当前目录）。
// 具体解析与 systemd 下 HOME 缺失的兜底见 main.go 的 defaultHome。
func homeDir() string {
	return defaultHome()
}
