// SPDX-License-Identifier: Apache-2.0
// Copyright (C) 2026 plainfate <https://github.com/plainfate>
/* ============================================================
   IotaPanel 主界面逻辑（纯原生 JavaScript）
   ============================================================ */

/* ---------- 通用工具 ---------- */
const $ = (sel) => document.querySelector(sel);

/** 封装 fetch：统一 JSON、错误处理与未登录跳转 */
async function api(path, opts = {}) {
  const res = await fetch(path, {
    headers: { 'Content-Type': 'application/json' },
    ...opts,
  });
  let data = null;
  try { data = await res.json(); } catch { /* 非 JSON 响应忽略 */ }
  if (res.status === 401) { location.href = '/login'; throw new Error('401'); }
  if (!res.ok) throw new Error((data && data.error) || ('HTTP ' + res.status));
  return data;
}

/** 顶部轻提示 */
function toast(msg, type = 'ok') {
  const el = $('#toast');
  el.textContent = msg;
  el.className = type === 'err' ? 'err' : '';
  el.setAttribute('role', type === 'err' ? 'alert' : 'status');
  el.setAttribute('aria-live', type === 'err' ? 'assertive' : 'polite');
  clearTimeout(toast._t);
  toast._t = setTimeout(() => el.classList.add('hidden'), 2600);
}

/** HTML 转义，防止插件元信息注入 */
function esc(s) {
  return String(s == null ? '' : s)
    .replace(/&/g, '&amp;').replace(/</g, '&lt;')
    .replace(/>/g, '&gt;').replace(/"/g, '&quot;')
    // 单引号与反引号也要转：插件名/标题来自 manifest，可能被拼进单引号或模板字符串上下文
    .replace(/'/g, '&#39;').replace(/`/g, '&#96;');
}

/** 按当前界面语言选择中文/英文字段（manifest 的 title_en / description_en 等） */
function pickLang(zh, en) {
  return (document.documentElement.lang === 'en' && en) ? en : zh;
}

/** 把秒数说成人话：刚启动的面板不该显示「0 小时 0 分」 */
function humanDuration(sec) {
  sec = Math.max(0, Math.floor(sec || 0));
  const d = Math.floor(sec / 86400);
  const h = Math.floor(sec % 86400 / 3600);
  const m = Math.floor(sec % 3600 / 60);
  const s = sec % 60;
  if (d > 0) return d + t('durDay') + ' ' + h + t('durHour');
  if (h > 0) return h + t('durHour') + ' ' + m + t('durMin');
  if (m > 0) return m + t('durMin') + ' ' + s + t('durSec');
  return s + t('durSec');
}

/* ---------- 全局状态 ---------- */
let plugins = [];       // 已安装插件列表（含菜单与运行状态）
let curPlugin = null;   // 抽屉当前展示的插件名
let storeItems = [];    // 官方插件中心目录缓存
const storeBusy = new Set(); // 正在安装/更新中的插件名，防止重复点击
let lastDrawerTrigger = null; // 抽屉关闭后焦点归还对象

/* ============================================================
   主题（共享主题预设，写入 <html data-theme data-mode>）
   ============================================================ */
const THEMES = [
  { id: 'sage',  label: '鼠尾草绿', labelKey: 'themeSage' },
  { id: 'ocean', label: '睡莲蓝',   labelKey: 'themeOcean' },
  { id: 'rose',  label: '玫瑰园',   labelKey: 'themeRose' },
  { id: 'lilac', label: '丁香紫',   labelKey: 'themeLilac' },
  { id: 'mono',  label: '黑白简约', labelKey: 'themeMono' },
];

function normalizeThemeId(id) {
  return THEMES.some(t => t.id === id) ? id : 'sage';
}

function currentMode() {
  if (window.MPTheme && MPTheme.getMode) return MPTheme.getMode();
  try { return localStorage.getItem('mp-mode') === 'dark' ? 'dark' : 'light'; } catch { return 'light'; }
}

function currentTheme() {
  if (window.MPTheme && MPTheme.getTheme) return MPTheme.getTheme();
  try { return normalizeThemeId(localStorage.getItem('mp-theme')); } catch { return 'sage'; }
}

/** 向所有插件 iframe 广播当前主题与深浅模式（同源） */
function broadcastTheme(theme, mode) {
  document.querySelectorAll('iframe').forEach((frame) => {
    try {
      if (frame.contentWindow) frame.contentWindow.postMessage({ type: 'mp-theme', theme, mode }, location.origin);
    } catch { /* iframe 尚未就绪时忽略，load 时会补发 */ }
  });
}

/** 向所有插件 iframe 广播当前界面语言（同源）；插件页据此切换中英文 */
function broadcastLang(lang) {
  const next = lang || document.documentElement.lang || 'zh-CN';
  document.querySelectorAll('iframe').forEach((frame) => {
    try {
      if (frame.contentWindow) frame.contentWindow.postMessage({ type: 'mp-lang', lang: next }, location.origin);
    } catch { /* iframe 尚未就绪时忽略，load 时会补发 */ }
  });
}

/** 应用主题与模式：优先走共享 MPTheme.set（写 localStorage + 更新 html/body 属性），并通知 iframe */
function applyTheme(id, mode) {
  const theme = normalizeThemeId(id);
  const nextMode = (mode === 'light' || mode === 'dark') ? mode : currentMode();
  if (window.MPTheme && typeof MPTheme.set === 'function') {
    MPTheme.set(theme, nextMode);
  } else {
    document.documentElement.dataset.theme = theme;
    document.documentElement.dataset.mode = nextMode;
    document.body.dataset.theme = theme;
    document.body.dataset.mode = nextMode;
  }
  try {
    localStorage.setItem('mp-theme', theme);
    localStorage.setItem('mp-mode', nextMode);
  } catch { /* 隐私模式忽略 */ }
  broadcastTheme(theme, nextMode);
  syncAppearanceActive();
}

function syncAppearanceActive() {
  const theme = currentTheme(), mode = currentMode();
  document.querySelectorAll('#theme-picker .theme-item').forEach(el => {
    el.classList.toggle('active', el.dataset.theme === theme);
  });
  document.querySelectorAll('#mode-picker .theme-item').forEach(el => {
    el.classList.toggle('active', el.dataset.mode === mode);
  });
}

/* ============================================================
   初始化：拉取状态与插件列表，渲染侧边栏
   ============================================================ */
let statusTimer = null;

function showBootError(msg) {
  const box = $('#boot-error');
  if (!box) return;
  $('#boot-error-msg').textContent = t('bootLoadFailed', { msg: msg || 'HTTP error' });
  box.classList.remove('hidden');
}

function hideBootError() {
  const box = $('#boot-error');
  if (box) box.classList.add('hidden');
}

async function init() {
  // 先用本地记住的主题与模式立即应用，避免闪烁
  applyTheme(currentTheme(), currentMode());
  // 事件绑定与首次路由不依赖任何接口成功，且 bindGlobalEvents 幂等（重试不会重复绑定）
  bindGlobalEvents();
  route();

  const [stR, meR, plR, setR] = await Promise.allSettled([
    api('/api/status'), api('/api/me'), api('/api/plugins'), api('/api/settings'),
  ]);
  const errs = [];
  [stR, meR, plR, setR].forEach(r => {
    if (r.status === 'rejected') errs.push((r.reason && r.reason.message) || String(r.reason));
  });
  if (stR.status === 'fulfilled') window.__status = stR.value;
  if (meR.status === 'fulfilled') $('#user-name').textContent = meR.value.username || '-';
  if (plR.status === 'fulfilled') plugins = (plR.value && plR.value.plugins) || [];
  renderNav();
  if (setR.status === 'fulfilled' && setR.value) {
    const sd = setR.value;
    if (sd.theme) applyTheme(sd.theme, currentMode());
    if (sd.lang && typeof I18N !== 'undefined' && I18N[sd.lang] && sd.lang !== document.documentElement.lang) setLang(sd.lang);
  }
  if (errs.length) showBootError(errs.join('; ')); else hideBootError();
  route(); // 数据就绪后重绘当前页
  clearInterval(statusTimer);
  statusTimer = setInterval(refreshStatusDots, 15000); // 定期刷新运行状态小圆点
}

function setNavOpen(open) {
  document.body.classList.toggle('nav-open', !!open);
  const mask = $('#sidebar-mask');
  if (mask) mask.classList.toggle('hidden', !open);
  const btn = $('#btn-menu');
  if (btn) btn.setAttribute('aria-expanded', open ? 'true' : 'false');
}

/* ============================================================
   侧边栏渲染：由每个插件的 manifest.yaml 菜单动态注入
   ============================================================ */
function renderNav() {
  const nav = $('#plugin-nav');
  nav.innerHTML = '';
  plugins.forEach((p) => {
    if (!p.menus || !p.menus.length) return; // 无菜单的插件不进侧边栏
    const group = document.createElement('div');
    group.className = 'nav-group';
    // 组头：插件名 + 运行状态圆点 + 「管理」入口（打开详情抽屉）
    group.innerHTML = `
      <button type="button" class="nav-group-head" data-plugin="${esc(p.name)}">
        <span class="dot ${p.status.running ? 'on' : ''}"></span>
        <span>${esc(pickLang(p.title, p.title_en))}</span>
        <span class="manage" title="${esc(t('pluginDetails'))}">⚙</span>
      </button>`;
    // 子菜单：点击后 iframe 嵌入对应插件页面
    p.menus.forEach((m) => {
      const path = (m.path || '/').startsWith('/') ? m.path : '/' + m.path;
      const item = document.createElement('a');
      item.className = 'nav-item';
      item.href = '#/p/' + encodeURIComponent(p.name) + path;
      item.textContent = (m.icon ? m.icon + ' ' : '') + pickLang(m.title, m.title_en);
      group.appendChild(item);
    });
    nav.appendChild(group);
  });
}

/* 侧边栏点击：插件组头 → 打开抽屉 */
function bindGlobalEvents() {
  if (bindGlobalEvents._bound) return;
  bindGlobalEvents._bound = true;

  document.addEventListener('click', (e) => {
    const head = e.target.closest('.nav-group-head');
    if (head) { openDrawer(head.dataset.plugin, head); return; }
    const item = e.target.closest('#sys-nav .nav-item');
    if (item) setActive(item);
    if (e.target.closest('#sidebar .nav-item')) setNavOpen(false);
  });
  // 移动端汉堡按钮与侧栏遮罩
  const btnMenu = $('#btn-menu');
  if (btnMenu) btnMenu.addEventListener('click', () => setNavOpen(!document.body.classList.contains('nav-open')));
  const sidebarMask = $('#sidebar-mask');
  if (sidebarMask) sidebarMask.addEventListener('click', () => setNavOpen(false));
  // 启动失败重试按钮
  const btnRetry = $('#btn-boot-retry');
  if (btnRetry) btnRetry.addEventListener('click', () => init());
  $('#btn-logout').addEventListener('click', async () => {
    try { await api('/api/logout', { method: 'POST' }); } catch { /* 忽略 */ }
    location.href = '/login';
  });
  // 修改用户名：用页面内的行内编辑，不用 prompt()（原生弹窗无法校验、无法取消、样式割裂）
  $('#btn-change-username').addEventListener('click', () => {
    $('#acc-username-input').value = $('#acc-username').textContent;
    $('#acc-username-wrap').classList.add('hidden');
    $('#acc-username-edit').classList.remove('hidden');
    $('#acc-username-input').focus();
  });
  const cancelUsername = () => {
    $('#acc-username-edit').classList.add('hidden');
    $('#acc-username-wrap').classList.remove('hidden');
  };
  $('#btn-cancel-username').addEventListener('click', cancelUsername);
  $('#acc-username-input').addEventListener('keydown', (e) => {
    if (e.key === 'Escape') cancelUsername();
    if (e.key === 'Enter') $('#btn-save-username').click();
  });
  $('#btn-save-username').addEventListener('click', async () => {
    const cur = $('#acc-username').textContent;
    const name = $('#acc-username-input').value.trim();
    if (name === cur) { cancelUsername(); return; }
    if (name.length < 3 || name.length > 32) return toast(t('unameLenErr'), 'err');
    try {
      await api('/api/account/username', {
        method: 'POST',
        body: JSON.stringify({ new_username: name }),
      });
      toast(t('unameChanged', { name }));
      cancelUsername();
      renderAccount();
    } catch (e) { toast(e.message, 'err'); }
  });
  // 重启面板（异步触发，页面会短暂断开）
  $('#btn-restart').addEventListener('click', async () => {
    if (!confirm(t('confirmRestart'))) return;
    try {
      const d = await api('/api/system/restart', { method: 'POST' });
      toast(d.msg || t('restartTriggered'));
    } catch (e) { toast(e.message, 'err'); }
  });
  // 核心日志
  $('#btn-core-log').addEventListener('click', renderCoreLog);
  // 主题切换：本地立即生效，PUT 成功后再从服务端刷新；失败 toast 并回读服务端状态
  $('#theme-picker').addEventListener('click', (e) => {
    const item = e.target.closest('.theme-item');
    if (!item) return;
    applyTheme(item.dataset.theme, currentMode());
    api('/api/settings', { method: 'PUT', body: JSON.stringify({ theme: item.dataset.theme }) })
      .then(() => renderSettings())
      .catch((err) => { toast(err.message, 'err'); renderSettings(); });
  });
  // 深浅模式切换：本地立即生效并写入 mp-mode，同时广播给插件 iframe
  $('#mode-picker').addEventListener('click', (e) => {
    const item = e.target.closest('.theme-item');
    if (!item) return;
    applyTheme(currentTheme(), item.dataset.mode);
    syncAppearanceActive();
  });
  // 语言切换（简体中文 / English）
  $('#lang-picker').addEventListener('click', (e) => {
    const item = e.target.closest('.theme-item');
    if (!item) return;
    setLang(item.dataset.lang);
    api('/api/settings', { method: 'PUT', body: JSON.stringify({ lang: item.dataset.lang }) })
      .then(() => renderSettings())
      .catch((err) => { toast(err.message, 'err'); renderSettings(); });
  });
  // 语言变化后重绘当前页，并同步给已打开的插件 iframe
  document.addEventListener('langchange', () => { renderNav(); route(); broadcastLang(document.documentElement.lang); });
  // Esc 关闭插件详情抽屉 / 移动端侧栏；Tab 焦点限制在模态抽屉内
  document.addEventListener('keydown', (e) => {
    if ((e.key === 'Enter' || e.key === ' ') && e.target && e.target.classList && e.target.classList.contains('theme-item')) {
      e.preventDefault(); e.target.click(); return;
    }
    const drawer = $('#drawer');
    const drawerOpen = drawer && !drawer.classList.contains('hidden');
    if (e.key === 'Escape') {
      if (drawerOpen) { e.preventDefault(); closeDrawer(); }
      else if (document.body.classList.contains('nav-open')) setNavOpen(false);
    } else if (e.key === 'Tab' && drawerOpen) {
      const focusables = drawer.querySelectorAll('button:not(:disabled), input:not(:disabled), a[href], [tabindex]:not([tabindex="-1"])');
      if (!focusables.length) { e.preventDefault(); drawer.focus(); return; }
      const first = focusables[0], last = focusables[focusables.length - 1];
      if (e.shiftKey && (document.activeElement === first || document.activeElement === drawer)) {
        e.preventDefault(); last.focus();
      } else if (!e.shiftKey && document.activeElement === last) {
        e.preventDefault(); first.focus();
      }
    }
  });
  // 保存监听端口（重启生效）
  $('#btn-save-port').addEventListener('click', async () => {
    const p = parseInt($('#listen-port').value, 10);
    if (isNaN(p) || p < 1 || p > 65535) return toast(t('portRangeErr'), 'err');
    try {
      const d = await api('/api/settings', { method: 'PUT', body: JSON.stringify({ listen_port: p }) });
      toast(d.need_restart ? t('savedNeedRestart') : t('savedOk'));
    } catch (e) { toast(e.message, 'err'); }
  });
  // 远程 URL 安装插件
  $('#btn-url-install').addEventListener('click', async () => {
    const url = $('#url-input').value.trim();
    const sha = $('#url-sha256').value.trim();
    if (!url) return toast(t('urlRequired'), 'err');
    const btn = $('#btn-url-install');
    btn.disabled = true; btn.textContent = t('downloading');
    try {
      const d = await api('/api/store/install-url', { method: 'POST', body: JSON.stringify({ url, sha256: sha }) });
      toast(t('installOkToast', { plugin: d.plugin, version: d.version }));
      $('#url-input').value = ''; $('#url-sha256').value = '';
      await refreshPlugins();
      renderPlugins();
      renderStore();
    } catch (e) { toast(e.message, 'err'); }
    btn.disabled = false; btn.textContent = t('plDownload');
  });
  // 官方插件中心：安装 / 更新按钮（事件委托）
  $('#store-list').addEventListener('click', (e) => {
    const reload = e.target.closest('[data-store-reload]');
    if (reload) { renderStore(); return; }
    const btn = e.target.closest('[data-store-install]');
    if (btn) installStorePlugin(btn.dataset.storeInstall);
  });
  // 修改密码
  $('#btn-change-pw').addEventListener('click', async () => {
    const oldPw = $('#pw-old').value, newPw = $('#pw-new').value, newPw2 = $('#pw-new2').value;
    if (!oldPw) return toast(t('oldPwRequired'), 'err');
    if (newPw.length < 6) return toast(t('newPwShort'), 'err');
    if (newPw !== newPw2) return toast(t('newPwMismatch'), 'err');
    try {
      const d = await api('/api/account/password', {
        method: 'POST',
        body: JSON.stringify({ old_password: oldPw, new_password: newPw }),
      });
      $('#pw-old').value = $('#pw-new').value = $('#pw-new2').value = '';
      toast(t('pwChanged') + (d.revoked_sessions ? t('pwRevokeSuffix', { n: d.revoked_sessions }) : ''));
    } catch (e) { toast(e.message, 'err'); }
  });
  // 保存登录安全策略
  $('#btn-save-sec').addEventListener('click', async () => {
    try {
      await api('/api/security', {
        method: 'PUT',
        body: JSON.stringify({
          fail_limit: parseInt($('#sec-fail').value, 10),
          lock_minutes: parseInt($('#sec-lock').value, 10),
        }),
      });
      toast(t('secSaved'));
    } catch (e) { toast(e.message, 'err'); }
  });
  // 下线其他全部会话
  $('#btn-revoke-all').addEventListener('click', async () => {
    if (!confirm(t('confirmRevokeOthers'))) return;
    try {
      const d = await api('/api/account/sessions/revoke-all', { method: 'POST' });
      toast(t('revokedCount', { n: d.revoked || 0 }));
      renderAccount();
    } catch (e) { toast(e.message, 'err'); }
  });
}

/** 高亮当前侧边栏项 */
function setActive(el) {
  document.querySelectorAll('.nav-item').forEach(n => n.classList.remove('active'));
  if (el) el.classList.add('active');
}

/* 只刷新运行状态小圆点（不重建 DOM） */
async function refreshStatusDots() {
  try {
    const pl = await api('/api/plugins');
    const map = {};
    (pl.plugins || []).forEach(p => map[p.name] = p.status.running);
    document.querySelectorAll('.nav-group-head').forEach(h => {
      const on = map[h.dataset.plugin];
      const dot = h.querySelector('.dot');
      if (dot) dot.classList.toggle('on', !!on);
    });
  } catch { /* 忽略 */ }
}

/* ============================================================
   路由：#/overview  #/plugins  #/settings  #/about  #/p/<插件>/<路径>
   ============================================================ */
function route() {
  const hash = location.hash || '';
  setNavOpen(false);
  const pages = ['overview', 'plugins', 'settings', 'about'];
  const pageEls = {
    overview: $('#page-overview'), plugins: $('#page-plugins'),
    settings: $('#page-settings'), about: $('#page-about'),
  };
  const pluginView = $('#plugin-view');

  // 插件页面路由：#/p/<name>/<plugin-path>
  const m = hash.match(/^#\/p\/([^/]+)(\/.*)?$/);
  if (m) {
    pages.forEach(p => pageEls[p].classList.add('hidden'));
    pluginView.classList.remove('hidden');
    const name = decodeURIComponent(m[1]);
    const pluginPath = m[2] || '/';
    // 高亮侧边栏中对应的菜单项
    document.querySelectorAll('#plugin-nav .nav-item').forEach(n => n.classList.remove('active'));
    const anchor = document.querySelector(`#plugin-nav a[href="${CSS.escape(hash)}"]`);
    if (anchor) anchor.classList.add('active');
    openPlugin(name, pluginPath);
    return;
  }
  pluginView.classList.add('hidden');

  // 系统页面路由（默认概览）
  let page = pages.find(p => hash === '#/' + p) || 'overview';
  pages.forEach(p => pageEls[p].classList.toggle('hidden', p !== page));
  setActive(document.querySelector(`a[href="#/${page}"]`));
  if (page === 'overview') renderOverview();
  if (page === 'plugins') { renderPlugins(); renderStore(); }
  if (page === 'settings') renderSettings();
  if (page === 'about') renderAbout();
}

window.addEventListener('hashchange', route);

/* ============================================================
   插件页面嵌入（先确保进程就绪，再切换 iframe）
   ============================================================ */
let frameTimer = null;

async function openPlugin(name, pluginPath) {
  const frame = $('#plugin-frame');
  const overlay = $('#loading-overlay');
  const txt = $('#loading-text');
  overlay.classList.remove('hidden');
  clearTimeout(frameTimer);
  txt.textContent = t('openStarting', { name });
  // 先显式拉起插件：失败时能拿到后端的真实原因（例如「启动超时：<日志尾部>」），
  // 而不是把一页 502 JSON 塞进 iframe 让用户猜。Start 是幂等的，已在运行时几乎无开销。
  try {
    await api('/api/plugins/' + encodeURIComponent(name) + '/start', { method: 'POST' });
  } catch (e) {
    txt.textContent = t('openStartFail', { name, msg: e.message });
    return; // 停在遮罩上，用户能读到原因与下一步
  }
  frameTimer = setTimeout(() => {
    txt.textContent = t('openTimeout');
  }, 12000);
  frame.onload = () => {
    clearTimeout(frameTimer);
    overlay.classList.add('hidden'); // 页面就绪即隐藏遮罩
    // iframe 每次加载完成后补发一次当前主题与深浅模式
    const theme = currentTheme(), mode = currentMode();
    try {
      if (frame.contentWindow) {
        frame.contentWindow.postMessage({ type: 'mp-theme', theme, mode }, location.origin);
        frame.contentWindow.postMessage({ type: 'mp-lang', lang: document.documentElement.lang || 'zh-CN' }, location.origin);
      }
    } catch { /* 跨源时忽略 */ }
  };
  frame.src = '/p/' + encodeURIComponent(name) + (pluginPath.startsWith('/') ? pluginPath : '/' + pluginPath);
}

/* ============================================================
   插件详情抽屉
   ============================================================ */
function openDrawer(name, triggerEl) {
  const p = plugins.find(x => x.name === name);
  if (!p) return;
  const drawer = $('#drawer');
  if (drawer.classList.contains('hidden')) {
    lastDrawerTrigger = triggerEl || document.activeElement;
  }
  curPlugin = name;
  $('#drawer-mask').classList.remove('hidden');
  drawer.classList.remove('hidden');
  $('#dr-title').textContent = pickLang(p.title, p.title_en) + '（' + p.name + '）';
  $('#dr-meta').textContent = 'v' + p.version + ' · ' + (p.author || t('anonymous')) + ' · ' + (pickLang(p.description, p.description_en) || '');
  refreshDrawer(p);
  refreshLog();
  const closeBtn = $('#drawer-close');
  if (closeBtn) closeBtn.focus();
}

function refreshDrawer(p) {
  const st = p.status || {};
  $('#dr-status').textContent = st.running ? t('statusRunning') : t('statusStopped');
  $('#dr-status').style.color = st.running ? 'var(--ok)' : 'var(--muted)';
  $('#dr-port').textContent = st.running ? (st.port + ' / ' + st.pid) : '-';
  $('#dr-keepalive').checked = !!p.keepalive;
  $('#dr-start').disabled = st.running;
  $('#dr-stop').disabled = !st.running;
  $('#dr-restart').disabled = !st.running;
}

function closeDrawer() {
  const wasOpen = !$('#drawer').classList.contains('hidden');
  curPlugin = null;
  $('#drawer-mask').classList.add('hidden');
  $('#drawer').classList.add('hidden');
  if (wasOpen && lastDrawerTrigger && document.contains(lastDrawerTrigger) && typeof lastDrawerTrigger.focus === 'function') {
    try { lastDrawerTrigger.focus(); } catch { /* 忽略 */ }
  }
  lastDrawerTrigger = null;
}
$('#drawer-mask').addEventListener('click', closeDrawer);
$('#drawer-close').addEventListener('click', closeDrawer);

/* 保活开关：开启后进程常驻，面板核心重启也不受影响 */
$('#dr-keepalive').addEventListener('change', async (e) => {
  if (!curPlugin) return;
  try {
    await api('/api/plugins/' + encodeURIComponent(curPlugin) + '/keepalive', {
      method: 'POST',
      body: JSON.stringify({ enabled: e.target.checked }),
    });
    toast(e.target.checked ? t('keepaliveOnMsg') : t('keepaliveOffMsg'));
    await refreshPlugins();
  } catch (err) { toast(err.message, 'err'); }
});

/* 启停 / 重启 */
async function pluginAction(action) {
  if (!curPlugin) return;
  try {
    await api('/api/plugins/' + encodeURIComponent(curPlugin) + '/' + action, { method: 'POST' });
    await refreshPlugins();
  } catch (err) { toast(err.message, 'err'); }
}
$('#dr-start').addEventListener('click', () => pluginAction('start'));
$('#dr-stop').addEventListener('click', () => pluginAction('stop'));
$('#dr-restart').addEventListener('click', () => pluginAction('restart'));

/* 日志查看 */
async function refreshLog() {
  if (!curPlugin) return;
  try {
    const d = await api('/api/plugins/' + encodeURIComponent(curPlugin) + '/log');
    $('#dr-log').textContent = d.log || t('noLog');
    $('#dr-log').scrollTop = $('#dr-log').scrollHeight;
  } catch { /* 忽略 */ }
}
$('#dr-log-refresh').addEventListener('click', refreshLog);

/* 卸载：停止进程 → 删除插件目录 → 删除数据库记录 → 刷新界面 */
$('#dr-uninstall').addEventListener('click', async () => {
  if (!curPlugin) return;
  if (!confirm(t('confirmUninstall', { name: curPlugin }))) return;
  try {
    await api('/api/plugins/' + encodeURIComponent(curPlugin), { method: 'DELETE' });
    toast(t('pluginUninstalled'));
    closeDrawer();
    await refreshPlugins();
    route(); // 若正在使用该插件页面则切回默认视图
    renderStore();
  } catch (err) { toast(err.message, 'err'); }
});

/* 重新拉取插件列表并重绘（操作后调用） */
async function refreshPlugins() {
  const pl = await api('/api/plugins');
  plugins = pl.plugins || [];
  renderNav();
  const p = plugins.find(x => x.name === curPlugin);
  if (p) refreshDrawer(p);
}

/* ============================================================
   概览页
   ============================================================ */
async function renderOverview() {
  try {
    const [st, pl] = await Promise.all([api('/api/status'), api('/api/plugins')]);
    $('#ov-version').textContent = 'v' + st.version;
    $('#ov-uptime').textContent = humanDuration(st.uptime_seconds);
    $('#ov-plugins').textContent = t('ovPluginsStat', { total: st.plugins_installed, running: st.plugins_running });
    $('#ov-home').textContent = st.home;
    $('#ov-listen').textContent = st.listen_addr;
    $('#ov-idle').textContent = st.idle_timeout_minutes + ' ' + t('minutesUnit');
    // 插件快捷入口
    const box = $('#ov-plugins-list');
    box.innerHTML = '';
    const list = pl.plugins || [];
    if (!list.length) { box.innerHTML = t('ovNone'); return; }
    list.forEach(p => {
      const row = document.createElement('div');
      row.className = 'kv';
      const firstMenu = p.menus && p.menus.length ? esc((p.menus[0].icon || '🧩') + ' ' + pickLang(p.title, p.title_en)) : esc('🧩 ' + pickLang(p.title, p.title_en));
      const run = p.status.running;
      // 「已接管」= 核心重启后复用的既有进程；标出来运维才知道重启面板没把插件一起重启
      const adopted = run && p.status.adopted ? ' <span class="badge">' + t('adopted') + '</span>' : '';
      row.innerHTML = `
        <span class="k">${firstMenu} <span class="muted">(${esc(p.name)})</span></span>
        <span>${run ? '<span class="badge badge-ok">' + t('running') + '</span>' : '<span class="badge">' + t('stopped') + '</span>'}${adopted}
        ${p.menus && p.menus.length ? `<button class="btn btn-ghost btn-sm" data-open="${esc(p.name)}">${t('open')}</button>` : ''}
        <button class="btn btn-ghost btn-sm" data-manage="${esc(p.name)}">${t('manage')}</button></span>`;
      box.appendChild(row);
    });
    box.querySelectorAll('[data-open]').forEach(btn => {
      btn.addEventListener('click', () => {
        const p = list.find(x => x.name === btn.dataset.open);
        if (p && p.menus.length) location.hash = '#/p/' + encodeURIComponent(p.name) + (p.menus[0].path || '/');
      });
    });
        box.querySelectorAll('[data-manage]').forEach(btn => {
      btn.addEventListener('click', () => openDrawer(btn.dataset.manage, btn));
    });
  } catch (err) { toast(err.message, 'err'); }
}

/* ============================================================
   插件页（安装管理）
   ============================================================ */
async function renderPlugins() {
  const box = $('#plugins-manage');
  try {
    const pl = await api('/api/plugins');
    const list = pl.plugins || [];
    if (!list.length) {
      // 没有已安装插件时只提示空列表，绝不提前隐藏/跳过下方的官方插件中心
      box.innerHTML = '<div class="muted" style="font-size:13px">' + t('plNone') + '</div>';
      return;
    }
    box.innerHTML = '';
    list.forEach(p => {
      const row = document.createElement('div');
      row.className = 'kv';
      row.innerHTML = `
        <span class="k">${esc(pickLang(p.title, p.title_en))} <span class="muted">v${esc(p.version)} · ${esc(p.name)}</span></span>
        <span>${p.status.running ? '<span class="badge badge-ok">' + t('running') + '</span>' : '<span class="badge">' + t('stopped') + '</span>'}
        ${p.keepalive ? '<span class="badge badge-ok">' + t('keepalive') + '</span>' : ''}
        <button class="btn btn-ghost btn-sm" data-manage="${esc(p.name)}">${t('manage')}</button></span>`;
      box.appendChild(row);
    });
    box.querySelectorAll('[data-manage]').forEach(btn => {
      btn.addEventListener('click', () => openDrawer(btn.dataset.manage, btn));
    });
  } catch (err) { box.innerHTML = '<div class="error-text">' + esc(err.message) + '</div>'; }
}

/* ============================================================
   官方插件中心（GET /api/store + POST /api/store/{name}/install）
   ============================================================ */
async function renderStore() {
  const box = $('#store-list');
  if (!box) return;
  try {
    const d = await api('/api/store');
    storeItems = (d && Array.isArray(d.store)) ? d.store : [];
    renderStoreCards();
  } catch (err) {
    box.innerHTML = `<div class="error-text" style="display:flex;align-items:center;gap:10px;flex-wrap:wrap">
      <span>${esc(t('storeLoadFail'))}: ${esc(err.message)}</span>
      <button type="button" class="btn btn-sm" data-store-reload="1">${esc(t('retry'))}</button></div>`;
  }
}

function renderStoreCards() {
  const box = $('#store-list');
  if (!box) return;
  if (!storeItems.length) {
    box.innerHTML = '<div class="muted" style="font-size:13px">' + esc(t('spNoPlugins')) + '</div>';
    return;
  }
  const grid = document.createElement('div');
  grid.className = 'store-grid';
  storeItems.forEach((item) => {
    const card = document.createElement('div');
    card.className = 'store-card';
    const busy = storeBusy.has(item.name);
    const installedVer = item.installed_version || item.version || '';
    let badgesHtml = '', btnHtml = '';
    if (!item.installed) {
      btnHtml = `<button type="button" class="btn btn-primary btn-sm" data-store-install="${esc(item.name)}"${busy ? ' disabled' : ''}>${esc(busy ? t('storeProcessing') : t('storeInstall'))}</button>`;
    } else if (item.update_available) {
      badgesHtml = `<span class="badge">${esc(t('storeInstalled'))} v${esc(installedVer)}</span>
        <span class="badge badge-warn">${esc(t('storeUpdateAvail'))} v${esc(item.version || '')}</span>`;
      btnHtml = `<button type="button" class="btn btn-primary btn-sm" data-store-install="${esc(item.name)}"${busy ? ' disabled' : ''}>${esc(busy ? t('storeProcessing') : t('storeUpdate'))}</button>`;
    } else {
      badgesHtml = `<span class="badge badge-ok">✓ ${esc(t('storeInstalled'))}</span>`;
    }
    const metaHtml = [
      item.language ? `<span>${esc(item.language)}</span>` : '',
      item.author ? `<span>· ${esc(item.author)}</span>` : '',
    ].join('');
    card.innerHTML = `
      <div class="sc-head">
        <div class="sc-icon">🧩</div>
        <div>
          <div class="sc-title">${esc(pickLang(item.title, item.title_en) || item.name)}</div>
          <div class="sc-ver">v${esc(item.version || '')} · ${esc(item.name)}</div>
        </div>
      </div>
      <div class="sc-desc">${esc(pickLang(item.description, item.description_en) || '')}</div>
      ${metaHtml ? `<div class="sc-meta">${metaHtml}</div>` : ''}
      <div class="sc-actions">
        <div class="sc-badges">${badgesHtml}</div>
        ${btnHtml}
      </div>`;
    grid.appendChild(card);
  });
  box.innerHTML = '';
  box.appendChild(grid);
}

async function installStorePlugin(name) {
  if (!name || storeBusy.has(name)) return; // 安装/更新期间防重复点击
  const item = storeItems.find(x => x.name === name);
  const wasUpdate = !!(item && item.installed && item.update_available);
  storeBusy.add(name);
  renderStoreCards();
  try {
    const d = await api('/api/store/' + encodeURIComponent(name) + '/install', {
      method: 'POST',
      body: JSON.stringify({}),
    });
    if (d && d.updated) {
      toast(t('storeUpdatedVer', { ver: d.version || (item && item.version) || '' }));
    } else {
      toast(wasUpdate ? t('storeUpdateOk', { name: (d && d.plugin) || name }) : t('storeInstallOk', { name: (d && d.plugin) || name }));
    }
  } catch (err) {
    toast(err.message, 'err');
  } finally {
    storeBusy.delete(name);
    // 同时刷新插件列表（侧栏菜单、已安装列表、抽屉状态）与商店目录
    await Promise.allSettled([
      refreshPlugins(),
      renderStore(),
      renderPlugins(),
    ]);
  }
}

/* ============================================================
   设置页
   ============================================================ */
function renderAppearancePickers() {
  const activeTheme = currentTheme(), activeMode = currentMode();
  // 主题选择器（5 套预设，名称走 i18n）
  const picker = $('#theme-picker');
  picker.innerHTML = '';
  THEMES.forEach((th) => {
    const el = document.createElement('div');
    el.className = 'theme-item' + (th.id === activeTheme ? ' active' : '');
    el.dataset.theme = th.id;
    el.tabIndex = 0;
    el.setAttribute('role', 'button');
    el.innerHTML = `<span class="sw" data-c="${esc(th.id)}"></span>${esc(t(th.labelKey) || th.label)}`;
    picker.appendChild(el);
  });
  // 外观模式选择器（浅色 / 深色）
  const modePicker = $('#mode-picker');
  if (modePicker) {
    modePicker.innerHTML = '';
    [['light', t('modeLight')], ['dark', t('modeDark')]].forEach(([m, label]) => {
      const el = document.createElement('div');
      el.className = 'theme-item' + (m === activeMode ? ' active' : '');
      el.dataset.mode = m;
      el.tabIndex = 0;
      el.setAttribute('role', 'button');
      el.textContent = label;
      modePicker.appendChild(el);
    });
  }
  // 语言选择器
  const langPicker = $('#lang-picker');
  langPicker.innerHTML = '';
  I18N_LANGS.forEach(l => {
    const el = document.createElement('div');
    el.className = 'theme-item' + (l.code === (document.documentElement.lang || 'zh-CN') ? ' active' : '');
    el.dataset.lang = l.code;
    el.tabIndex = 0;
    el.setAttribute('role', 'button');
    el.textContent = l.name;
    langPicker.appendChild(el);
  });
}

async function renderSettings() {
  renderAppearancePickers();
  try {
    const d = await api('/api/settings');
    $('#idle-min').value = d.idle_timeout_minutes;
    $('#port-pool').textContent = d.port_pool || '19000 - 19999';
    // 收到服务端 theme 后同步应用主题（保留当前深浅模式）并刷新选中态
    if (d.theme) applyTheme(d.theme, currentMode());
    renderAppearancePickers();
    // 同步服务端语言
    if (d.lang && I18N[d.lang] && d.lang !== document.documentElement.lang) setLang(d.lang);
    // 面板服务：端口 + 路径
    const m = (d.listen_addr || '').match(/:(\d+)$/);
    $('#listen-port').value = m ? m[1] : '8787';
    $('#set-home').textContent = d.home || '-';
    $('#set-listen').textContent = d.listen_addr || '-';
    // 端口映射表
    const tbody = $('#portmap-body');
    tbody.innerHTML = '';
    const entries = Object.entries(d.port_map || {});
    if (!entries.length) {
      tbody.innerHTML = '<tr><td colspan="4" style="color:var(--muted)">' + esc(t('portMapEmpty')) + '</td></tr>';
    }
    entries.forEach(([name, v]) => {
      const tr = document.createElement('tr');
      tr.innerHTML = `<td>${esc(name)}</td><td>${esc(v.port)}</td><td>${esc(v.pid)}</td><td>${esc(v.started_at || '-')}</td>`;
      tbody.appendChild(tr);
    });
  } catch (err) { toast(err.message, 'err'); }
  renderAccount();
}

/* 账户与安全：资料、密码策略、会话列表 */
async function renderAccount() {
  try {
    const [acc, sec] = await Promise.all([api('/api/account'), api('/api/security')]);
    $('#acc-username').textContent = acc.username;
    $('#acc-created').textContent = acc.created_at || '-';
    $('#acc-last-login').textContent = acc.last_login_at || t('firstLogin');
    $('#sec-fail').value = sec.fail_limit;
    $('#sec-lock').value = sec.lock_minutes;
    // 会话列表
    const d = await api('/api/account/sessions');
    const tbody = $('#sessions-body');
    tbody.innerHTML = '';
    const active = (d.sessions || []).filter(s => !s.revoked);
    if (!active.length) {
      tbody.innerHTML = '<tr><td colspan="4" style="color:var(--muted)">' + esc(t('sessionsEmpty')) + '</td></tr>';
      return;
    }
    active.forEach(s => {
      const tr = document.createElement('tr');
      tr.innerHTML = `
        <td>${esc(s.created_at)}${s.current ? ' <span class="badge badge-ok">' + esc(t('currentTag')) + '</span>' : ''}</td>
        <td class="mono" style="font-family:var(--font-mono)">${esc(s.ip || '-')}</td>
        <td class="muted" style="max-width:220px;overflow:hidden;text-overflow:ellipsis;white-space:nowrap">${esc(s.user_agent || '-')}</td>
        <td style="text-align:right">${s.current ? '<span class="muted">-</span>'
          : `<button class="btn btn-danger btn-sm" data-revoke="${esc(s.jti)}">${esc(t('revokeBtn'))}</button>`}</td>`;
      tbody.appendChild(tr);
    });
    tbody.querySelectorAll('[data-revoke]').forEach(btn => {
      btn.addEventListener('click', async () => {
        if (!confirm(t('confirmRevokeOne'))) return;
        try {
          await api('/api/account/sessions/revoke', {
            method: 'POST',
            body: JSON.stringify({ jti: btn.dataset.revoke }),
          });
          toast(t('revokedOneOk'));
          renderAccount();
        } catch (e) { toast(e.message, 'err'); }
      });
    });
  } catch (err) { toast(err.message, 'err'); }
}

/* 核心日志查看 */
async function renderCoreLog() {
  try {
    const d = await api('/api/log');
    $('#core-log').textContent = d.log || t('noLog');
    $('#core-log').scrollTop = $('#core-log').scrollHeight;
  } catch (e) { toast(e.message, 'err'); }
}

/* 保存空闲退出时间：立刻生效并持久化 */
$('#btn-save-idle').addEventListener('click', async () => {
  const min = parseInt($('#idle-min').value, 10);
  if (isNaN(min) || min < 1 || min > 1440) { toast(t('idleRangeErr'), 'err'); return; }
  try {
    await api('/api/settings', {
      method: 'PUT',
      body: JSON.stringify({ idle_timeout_minutes: min }),
    });
    toast(t('idleSaved', { n: min }));
  } catch (err) { toast(err.message, 'err'); }
});

/* ============================================================
   关于页
   ============================================================ */
async function renderAbout() {
  try {
    const st = window.__status || await api('/api/status');
    $('#about-version').textContent = 'v' + st.version;
    $('#about-home').textContent = st.home;
    $('#about-listen').textContent = st.listen_addr;
    $('#about-uptime').textContent = humanDuration(st.uptime_seconds);
  } catch { /* 忽略 */ }
}

/* ---------- 启动 ---------- */
init();
