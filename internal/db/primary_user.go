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

package db

import "errors"

// ErrNoPrimaryUser 表示数据库中还没有任何用户（面板尚未初始化）。
var ErrNoPrimaryUser = errors.New("面板尚未初始化")

// PrimaryUser 返回面板的主管理员账号。
// 面板按单管理员设计（取第一条用户记录）；没有任何用户时返回 ErrNoPrimaryUser。
func (d *DB) PrimaryUser() (User, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.data.Users) == 0 {
		return User{}, ErrNoPrimaryUser
	}
	return d.data.Users[0], nil
}
