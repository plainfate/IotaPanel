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

// Package auth 实现口令哈希（PBKDF2）与会话令牌（HMAC-SHA256 签名 cookie）。
package auth

import (
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// iterations 为 PBKDF2-SHA256 迭代次数（OWASP 2023 建议 ≥ 60 万次）。
	iterations = 600_000
	// legacyIterations 兼容旧版 10 万次迭代存储的哈希（登录成功后自动升级）。
	legacyIterations = 100_000
	keyLen           = 32
	saltLen          = 16
	CookieName       = "mp_session"
)

// HashPassword 生成 salt（格式 "iterations:hex"，带迭代次数便于未来调整）与 PBKDF2 哈希。
func HashPassword(pw string) (salt, hashHex string, err error) {
	saltBytes := make([]byte, saltLen)
	if _, err = rand.Read(saltBytes); err != nil {
		return "", "", err
	}
	// Go 1.25+ 的 pbkdf2.Key：签名变为 Key(h func() Hash, password string, salt, iter, keyLen) ([]byte, error)
	dk, err := pbkdf2.Key(sha256.New, pw, saltBytes, iterations, keyLen)
	if err != nil {
		return "", "", err
	}
	return fmt.Sprintf("%d:%s", iterations, hex.EncodeToString(saltBytes)), hex.EncodeToString(dk), nil
}

// parseSalt 解析盐：支持 "iterations:hex" 新格式与旧版纯 hex 格式（按 10 万次处理）。
func parseSalt(s string) (iter int, salt []byte, ok bool) {
	if i := strings.IndexByte(s, ':'); i > 0 {
		if n, err := strconv.Atoi(s[:i]); err == nil && n > 0 {
			b, err := hex.DecodeString(s[i+1:])
			if err != nil {
				return 0, nil, false
			}
			return n, b, true
		}
	}
	b, err := hex.DecodeString(s)
	if err != nil {
		return 0, nil, false
	}
	return legacyIterations, b, true
}

func VerifyPassword(pw, salt, hashHex string) bool {
	iter, saltBytes, ok := parseSalt(salt)
	if !ok {
		return false
	}
	dk, err := pbkdf2.Key(sha256.New, pw, saltBytes, iter, keyLen)
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(hex.EncodeToString(dk)), []byte(hashHex)) == 1
}

// NeedsRehash 判断存储的盐是否为旧格式（迭代次数与当前不一致）。
// 登录验证成功后调用，命中则用新参数重新哈希并写回。
func NeedsRehash(salt string) bool {
	iter, _, ok := parseSalt(salt)
	return ok && iter != iterations
}

// dummySalt/dummyHash 用于「用户不存在」时执行一次等价的 PBKDF2，
// 使响应耗时与「用户存在但口令错误」一致，避免被当作用户名枚举的侧信道。
// 这里的值只求格式合法，不参与任何鉴权判断。
var (
	dummySaltOnce sync.Once
	dummySalt     string
	dummyHashHex  string
)

// DummyVerify 消耗与真实校验相当的算力（固定迭代次数），恒返回 false。
// 调用方在用户不存在时调用它，再统一返回「用户名或密码错误」。
func DummyVerify() bool {
	dummySaltOnce.Do(func() {
		s := make([]byte, saltLen)
		_, _ = rand.Read(s)
		dummySalt = fmt.Sprintf("%d:%s", iterations, hex.EncodeToString(s))
		dummyHashHex = hex.EncodeToString(make([]byte, keyLen))
	})
	_ = VerifyPassword("dummy-password-for-timing", dummySalt, dummyHashHex)
	return false
}

// Session 是登录态载荷。
type Session struct {
	UID      int64  `json:"uid"`
	Username string `json:"u"`
	Exp      int64  `json:"exp"`
	JTI      string `json:"j"` // 会话唯一 ID（随机），用于会话列表与强制下线
}

// NewSession 生成一个新会话（含随机 JTI）。
// ttl 为会话有效期：普通登录 24h；勾选「记住我」时 30 天。
func NewSession(uid int64, username string, ttl time.Duration) (*Session, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		// 随机源失败时绝不能悄悄用全零 JTI：那会让所有会话 ID 相同，
		// 「强制下线某个会话」就会变成「下线全部会话」。
		return nil, fmt.Errorf("生成会话 ID 失败: %w", err)
	}
	return &Session{
		UID:      uid,
		Username: username,
		Exp:      time.Now().Add(ttl).Unix(),
		JTI:      hex.EncodeToString(b),
	}, nil
}

// Token 返回 "payload.signature" 形式的 HMAC 签名令牌。
func (s *Session) Token(secret []byte) (string, error) {
	payload, err := json.Marshal(s)
	if err != nil {
		return "", err
	}
	b := base64.RawURLEncoding.EncodeToString(payload)
	return b + "." + sign(b, secret), nil
}

// ParseToken 校验签名与过期时间。
func ParseToken(token string, secret []byte) (*Session, bool) {
	parts := strings.Split(token, ".")
	if len(parts) != 2 {
		return nil, false
	}
	if !hmac.Equal([]byte(parts[1]), []byte(sign(parts[0], secret))) {
		return nil, false
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, false
	}
	var s Session
	if err := json.Unmarshal(payload, &s); err != nil {
		return nil, false
	}
	if s.Exp < time.Now().Unix() {
		return nil, false
	}
	return &s, true
}

// sign 用 HMAC-SHA256 对载荷生成 base64url 签名。
func sign(data string, secret []byte) string {
	mac := hmac.New(func() hash.Hash { return sha256.New() }, secret)
	mac.Write([]byte(data))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}
