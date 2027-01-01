// SPDX-License-Identifier: Apache-2.0
// Copyright (C) 2026 plainfate <https://github.com/plainfate>
/* ============================================================
   插件页共享中英文切换脚本
   用法：
     1. 页面先在 <head> 里定义字典：
        window.PLUGIN_I18N = {
          'zh-CN': { title: '终端', connect: '连接中…' },
          'en':    { title: 'Terminal', connect: 'Connecting…' }
        };
     2. 再引入本脚本：<script src="/js/panel-plugin-i18n.js"></script>
     3. 静态文本加 data-i18n / data-i18n-ph / data-i18n-title / data-i18n-aria；
        动态文本用 MPI18N.t('key')，并监听 mpi18n:change 事件重绘。
   语言来源：面板设置写入的 localStorage('mp-lang')；父页面也会 postMessage 同步。
   ============================================================ */
(function () {
  'use strict';

  var LANGS = ['zh-CN', 'en'];
  var DEFAULT_LANG = 'zh-CN';
  var current = DEFAULT_LANG;

  function normalize(lang) {
    return LANGS.indexOf(lang) >= 0 ? lang : DEFAULT_LANG;
  }

  function readLang() {
    try {
      var saved = localStorage.getItem('mp-lang');
      if (saved) return normalize(saved);
    } catch (e) { /* 隐私模式下 localStorage 不可用，退回默认语言 */ }
    return normalize(document.documentElement.lang || DEFAULT_LANG);
  }

  function t(key, vars) {
    var all = window.PLUGIN_I18N || {};
    var table = all[current] || all[DEFAULT_LANG] || {};
    var text = table[key];
    if (text == null) {
      var fallback = all[DEFAULT_LANG] || {};
      text = fallback[key];
    }
    if (text == null) return key;
    if (vars) {
      Object.keys(vars).forEach(function (k) {
        text = text.replace(new RegExp('\\{' + k + '\\}', 'g'), String(vars[k]));
      });
    }
    return text;
  }

  // 把字典应用到带 data-i18n* 属性的静态元素上
  function apply() {
    document.querySelectorAll('[data-i18n]').forEach(function (el) {
      el.textContent = t(el.getAttribute('data-i18n'));
    });
    document.querySelectorAll('[data-i18n-ph]').forEach(function (el) {
      el.setAttribute('placeholder', t(el.getAttribute('data-i18n-ph')));
    });
    document.querySelectorAll('[data-i18n-title]').forEach(function (el) {
      el.setAttribute('title', t(el.getAttribute('data-i18n-title')));
    });
    document.querySelectorAll('[data-i18n-aria]').forEach(function (el) {
      el.setAttribute('aria-label', t(el.getAttribute('data-i18n-aria')));
    });
    document.documentElement.lang = current;
  }

  function setLang(lang) {
    var next = normalize(lang);
    var changed = next !== current;
    current = next;
    apply();
    if (changed) {
      document.dispatchEvent(new CustomEvent('mpi18n:change', { detail: { lang: current } }));
    }
  }

  current = readLang();
  window.MPI18N = {
    t: t,
    apply: apply,
    lang: function () { return current; },
    setLang: setLang,
    languages: LANGS.slice()
  };

  if (document.readyState === 'loading') {
    document.addEventListener('DOMContentLoaded', apply);
  } else {
    apply();
  }

  // 面板设置切换语言时，父页面会 postMessage；同源其它标签页则触发 storage 事件
  window.addEventListener('storage', function (e) {
    if (!e.key || e.key === 'mp-lang') setLang(readLang());
  });
  window.addEventListener('message', function (e) {
    if (e.origin !== window.location.origin) return;
    if (e.data && e.data.type === 'mp-lang') setLang(e.data.lang);
  });
})();
