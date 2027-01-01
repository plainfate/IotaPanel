// SPDX-License-Identifier: Apache-2.0
// Copyright (C) 2026 plainfate <https://github.com/plainfate>
/* ============================================================
   IotaPanel 共享主题脚本
   核心面板与插件页面都引入它：
     <link rel="stylesheet" href="/css/panel-theme.css">
     <script src="/js/panel-theme.js"></script>
   读取 localStorage 的 mp-theme / mp-mode，写到 <html data-theme data-mode>；
   同时监听 storage 与父页面 postMessage，主题切换后 iframe 内即时跟随。
   ============================================================ */
(function () {
  'use strict';

  var THEMES = ['sage', 'ocean', 'rose', 'lilac', 'mono'];
  var MODES = ['light', 'dark'];

  function normalizeTheme(t) {
    return THEMES.indexOf(t) >= 0 ? t : 'sage';
  }
  function normalizeMode(m) {
    return MODES.indexOf(m) >= 0 ? m : 'light';
  }
  function readTheme() {
    try { return normalizeTheme(localStorage.getItem('mp-theme')); } catch (e) { return 'sage'; }
  }
  function readMode() {
    try { return normalizeMode(localStorage.getItem('mp-mode')); } catch (e) { return 'light'; }
  }
  function apply(theme, mode) {
    theme = normalizeTheme(theme || readTheme());
    mode = normalizeMode(mode || readMode());
    var root = document.documentElement;
    root.dataset.theme = theme;
    root.dataset.mode = mode;
    if (document.body) {
      document.body.dataset.theme = theme;
      document.body.dataset.mode = mode;
    }
    root.style.colorScheme = mode === 'dark' ? 'dark' : 'light';
  }

  apply();
  if (document.readyState === 'loading') {
    document.addEventListener('DOMContentLoaded', function () { apply(); });
  }

  // 同源其它文档（父页面或 iframe）改了 localStorage 时，storage 事件会送达这里。
  window.addEventListener('storage', function (e) {
    if (!e.key || e.key === 'mp-theme' || e.key === 'mp-mode') apply();
  });

  // 父页面主动 postMessage（主题切换时立即同步，不依赖 storage 事件时序）。
  window.addEventListener('message', function (e) {
    if (e.origin !== window.location.origin) return;
    var d = e.data;
    if (d && d.type === 'mp-theme') apply(d.theme, d.mode);
  });

  window.MPTheme = {
    themes: THEMES.slice(),
    modes: MODES.slice(),
    apply: apply,
    getTheme: readTheme,
    getMode: readMode,
    /** 写入 localStorage 并立即应用（核心面板设置页调用） */
    set: function (theme, mode) {
      theme = normalizeTheme(theme);
      mode = normalizeMode(mode);
      try {
        localStorage.setItem('mp-theme', theme);
        localStorage.setItem('mp-mode', mode);
      } catch (e) { /* 隐私模式下 localStorage 可能不可用，仍然应用本次主题 */ }
      apply(theme, mode);
      return { theme: theme, mode: mode };
    }
  };
})();
