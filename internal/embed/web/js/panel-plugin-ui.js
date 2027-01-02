// SPDX-License-Identifier: Apache-2.0
// Copyright (C) 2026 plainfate <https://github.com/plainfate>
/* ============================================================
   插件页共享交互增强脚本
   解决的问题：
     - 页面里不少命令预览/代码块看起来像按钮，但点了没有任何反应；
       这里统一让 [data-copy]、code、.cmd、pre 支持「点击复制」并给出提示。
     - 复制结果用轻提示反馈，中英文跟随 MPI18N（没有引入 i18n 脚本时用中文兜底）。
   纯工具（esc/api/pageToast）在 panel-shared.js；本脚本只负责复制与浮动提示。
   用法：先引入 panel-shared.js，再引入 <script src="/js/panel-plugin-ui.js"></script>
   （放在页面末尾或 <head> 均可）。
   ============================================================ */
(function () {
  'use strict';

  var TEXT = {
    'zh-CN': { copied: '已复制', copyFailed: '复制失败，请手动选择文本复制' },
    'en': { copied: 'Copied', copyFailed: 'Copy failed. Please select the text and copy manually.' }
  };

  function currentLang() {
    if (window.MPI18N && typeof MPI18N.lang === 'function') return MPI18N.lang();
    return 'zh-CN';
  }

  function text(key) {
    var table = TEXT[currentLang()] || TEXT['zh-CN'];
    return table[key] || key;
  }

  function legacyCopy(value) {
    var ta = document.createElement('textarea');
    ta.value = value;
    ta.style.position = 'fixed';
    ta.style.opacity = '0';
    ta.style.pointerEvents = 'none';
    document.body.appendChild(ta);
    ta.select();
    var ok = false;
    try { ok = document.execCommand('copy'); } catch (e) { ok = false; }
    document.body.removeChild(ta);
    return ok;
  }

  function copyText(value) {
    if (navigator.clipboard && window.isSecureContext) {
      return navigator.clipboard.writeText(value).then(function () {
        return true;
      }).catch(function () {
        return legacyCopy(value);
      });
    }
    return Promise.resolve(legacyCopy(value));
  }

  var toastTimer = null;

  // 轻提示：固定在底部居中，不阻塞操作
  function toast(msg, kind) {
    var el = document.getElementById('mp-plugin-toast');
    if (!el) {
      el = document.createElement('div');
      el.id = 'mp-plugin-toast';
      el.style.cssText = [
        'position:fixed', 'left:50%', 'bottom:24px', 'transform:translateX(-50%)',
        'z-index:100000', 'padding:8px 14px', 'border-radius:999px',
        'font-size:13px', 'line-height:1.4', 'box-shadow:0 6px 24px rgba(0,0,0,.18)',
        'transition:opacity .2s', 'pointer-events:none', 'max-width:80vw', 'text-align:center'
      ].join(';');
      document.body.appendChild(el);
    }
    el.textContent = msg;
    el.style.background = kind === 'err' ? 'var(--danger, #c2715f)' : 'var(--text, #333)';
    el.style.color = kind === 'err' ? '#fff' : 'var(--panel, #fff)';
    el.style.opacity = '1';
    clearTimeout(toastTimer);
    toastTimer = setTimeout(function () { el.style.opacity = '0'; }, 1800);
  }

  function copyTarget(el) {
    var explicit = el.getAttribute('data-copy');
    if (explicit) return explicit;
    return (el.innerText || el.textContent || '').trim();
  }

  // 给可复制的代码块一个明确的可点击提示（复制光标），避免「看起来像按钮却没反应」
  (function injectCursorStyle() {
    if (document.getElementById('mp-plugin-copy-style')) return;
    var style = document.createElement('style');
    style.id = 'mp-plugin-copy-style';
    style.textContent = '[data-copy], code, .cmd, pre.out { cursor: copy; }';
    (document.head || document.documentElement).appendChild(style);
  })();

  // 统一处理「点击复制」：代码块、命令预览、带 data-copy 的元素
  document.addEventListener('click', function (e) {
    var el = e.target.closest('[data-copy], code, .cmd, pre');
    if (!el) return;
    // 按钮/链接/表单控件保持自身行为；除非它自己显式声明了 data-copy
    if (!el.hasAttribute('data-copy') && e.target.closest('button, a, input, select, textarea, label')) return;
    // 用户正在拖选文本时不抢点击
    var selection = window.getSelection ? String(window.getSelection()) : '';
    if (selection && selection.length > 0) return;
    var value = copyTarget(el);
    if (!value) return;
    copyText(value).then(function (ok) {
      toast(ok ? text('copied') : text('copyFailed'), ok ? 'ok' : 'err');
    });
  });

  // 不覆盖 panel-shared.js 已经挂在 MPUI 上的纯工具。
  window.MPUI = window.MPUI || {};
  window.MPUI.copyText = copyText;
  window.MPUI.toast = toast;
})();
