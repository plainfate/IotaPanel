// SPDX-License-Identifier: Apache-2.0
// Copyright (C) 2026 plainfate <https://github.com/plainfate>
/* ============================================================
   插件页与核心主界面共用的纯工具脚本
     - esc: HTML 转义
     - api: JSON 请求封装（默认不处理 401；核心主界面传 redirectOn401: true）
     - pageToast: 绑定页面内 #toast 的轻提示（保持各页面原有显示时长）
   复制/浮动提示等交互仍在 panel-plugin-ui.js。
   用法：先引入本脚本，再引入 panel-plugin-ui.js（插件页）或 app.js（核心主界面）。
   ============================================================ */
(function () {
  'use strict';

  function esc(s) {
    return String(s == null ? '' : s)
      .replace(/&/g, '&amp;').replace(/</g, '&lt;')
      .replace(/>/g, '&gt;').replace(/"/g, '&quot;')
      .replace(/'/g, '&#39;').replace(/`/g, '&#96;');
  }

  async function api(path, opts, behavior) {
    var res = await fetch(path, Object.assign({ headers: { 'Content-Type': 'application/json' } }, opts || {}));
    var data = null;
    try { data = await res.json(); } catch (e) { /* 非 JSON 响应 */ }
    if (res.status === 401 && behavior && behavior.redirectOn401) {
      location.href = '/login';
      throw new Error('401');
    }
    if (!res.ok) {
      var err = new Error((data && data.error) || ('HTTP ' + res.status));
      err.data = data;
      throw err;
    }
    return data;
  }

  // pageToast 返回一个 toast(msg, isErr) 函数：使用页面自己的 #toast 元素，
  // 保持各页面原有的显示时长与样式（className = 'show' + (isErr ? ' err' : '')）。
  function pageToast(selector, timeout) {
    var timer = null;
    return function (msg, isErr) {
      var el = document.querySelector(selector);
      el.textContent = msg;
      el.className = 'show' + (isErr ? ' err' : '');
      clearTimeout(timer);
      timer = setTimeout(function () { el.className = ''; }, timeout);
    };
  }

  window.MPUI = window.MPUI || {};
  window.MPUI.esc = esc;
  window.MPUI.api = api;
  window.MPUI.pageToast = pageToast;
})();
