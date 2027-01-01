// SPDX-License-Identifier: Apache-2.0
// Copyright (C) 2026 plainfate <https://github.com/plainfate>
/* ============================================================
   IotaPanel 国际化（中英双语）
   用法：
     setLang(code)  切换语言（自动翻译 [data-i18n] 元素）
     t('key')       取当前语言的字符串（app.js 动态内容用）
   语言持久化：localStorage('mp-lang') + 服务端 settings.lang
   ============================================================ */
const I18N_LANGS = [
  { code: 'zh-CN', name: '简体中文' },
  { code: 'en', name: 'English' },
];

const I18N = {
'zh-CN': {
  overview:'概览', plugins:'插件', settings:'设置', about:'关于', system:'系统', logout:'退出',
  running:'运行中', stopped:'已停止', keepalive:'保活', manage:'管理', open:'打开',
  ovTitle:'概览', ovSub:'面板核心状态与已安装插件一览。', ovVersion:'版本', ovUptime:'运行时长',
  ovPlugins:'插件', ovHome:'安装目录', ovListen:'监听地址', ovIdle:'空闲超时', ovInstalled:'已安装插件', ovNone:'（未安装插件）',
  ovLoading:'加载中…',
  plTitle:'插件', plSub:'从 URL / GitHub Release 安装插件包（.tar.gz，自动 SHA256 校验）；也可手动放入 plugins/ 目录后重启面板自动登记。',
  plUrlInstall:'从 URL / GitHub 安装', plUrlPh:'https://github.com/xxx/plugin/releases/download/v1/plugin.tar.gz',
  plShaPh:'SHA256（可选）', plDownload:'下载并安装', plManualHint:'GitHub Release 的 .tar.gz 直链可直接粘贴；手动安装：把插件目录复制到 PANEL_HOME/plugins/<name>/ 后 panel restart。',
  plNone:'（未安装插件，可从上方的 URL 安装，或手动放入 plugins/ 目录）',
  stTitle:'设置', stSub:'外观、账户安全、面板服务与插件策略。', thTitle:'外观主题', lang:'语言', langHint:'插件页会跟随这里的语言切换中英文。',
  appearanceMode:'外观模式', modeLight:'浅色', modeDark:'深色',
  themeSage:'鼠尾草绿', themeOcean:'睡莲蓝', themeRose:'玫瑰园', themeLilac:'丁香紫', themeMono:'黑白简约',
  storeTitle:'官方插件中心', storeSub:'官方内嵌插件目录：一键安装或更新，安装后即可在侧边栏打开。',
  storeInstall:'安装', storeUpdate:'更新', storeProcessing:'处理中…', storeInstalled:'已安装', storeUpdateAvail:'可更新',
  storeInstallOk:'插件「{name}」安装成功', storeUpdateOk:'插件「{name}」更新成功', storeUpdatedVer:'已更新到 v{ver}',
  storeLoadFail:'加载官方插件目录失败',
  close:'关闭', menu:'菜单', retry:'重试', anonymous:'匿名', minutesUnit:'分钟', firstLogin:'（首次登录）',
  pluginDetails:'插件详情', bootLoadFailed:'面板数据加载失败：{msg}。请检查网络或面板服务后重试。',
  unameLenErr:'用户名需为 3-32 个字符', unameChanged:'用户名已修改为 {name}',
  confirmRestart:'确定重启面板？保活插件不受影响，页面将短暂断开后恢复。', restartTriggered:'重启已触发',
  savedNeedRestart:'端口已保存，重启面板后生效（systemctl restart iotapanel）', savedOk:'已保存',
  urlRequired:'请输入插件包下载地址', downloading:'下载中…', installOkToast:'「{plugin}」安装成功 v{version}',
  oldPwRequired:'请输入原密码', newPwShort:'新密码至少 6 位', newPwMismatch:'两次输入的新密码不一致',
  pwChanged:'密码已修改', pwRevokeSuffix:'，其他 {n} 个会话已下线', secSaved:'登录安全策略已保存',
  confirmRevokeOthers:'确定下线除当前会话外的所有登录会话？', revokedCount:'已下线 {n} 个会话',
  confirmRevokeOne:'确定强制下线该登录会话？', revokedOneOk:'已强制下线该会话', currentTag:'当前', revokeBtn:'强制下线',
  idleRangeErr:'请输入 1-1440 之间的分钟数', idleSaved:'已保存：插件空闲 {n} 分钟后自动退出',
  portMapEmpty:'（暂无运行中的插件进程）', sessionsEmpty:'（暂无活跃会话）', noLogTip:'（暂无日志）',
  statusRunning:'● 运行中', statusStopped:'○ 已停止',
  openStarting:'正在启动插件「{name}」…（首次约 1-2 秒）', openStartFail:'插件「{name}」启动失败：{msg}',
  openTimeout:'插件页面加载超时，可点侧边栏的 ⚙ 查看该插件日志',
  keepaliveOnMsg:'已开启后台保活', keepaliveOffMsg:'已关闭后台保活',
  confirmUninstall:'确定卸载插件「{name}」？将删除其目录与配置。', pluginUninstalled:'插件已卸载',
  ovPluginsStat:'{total} 个（{running} 运行中）',
  portRangeErr:'端口需在 1-65535 之间', durDay:' 天', durHour:' 小时', durMin:' 分', durSec:' 秒',
  acTitle:'账户与安全', acUsername:'用户名', acCreated:'创建时间', acLastLogin:'最近登录',
  acChangePw:'修改密码（改密后其他登录会话将强制下线）', acOldPw:'原密码', acNewPw:'新密码（至少 6 位）', acConfirmPw:'确认新密码',
  acChangePwBtn:'修改密码', acPolicy:'登录安全策略', acFailLimit:'密码错误次数上限', acLockMinutes:'锁定时间（分钟）',
  acSavePolicy:'保存策略', acSessions:'登录会话（可强制下线）', acRevokeAll:'下线其他全部会话', acRevoke:'强制下线',
  acTime:'登录时间', acIp:'IP', acBrowser:'浏览器', acAction:'操作',
  acChangeUser:'修改用户名', acSaveUser:'保存', acCancel:'取消',
  svTitle:'面板服务', svListenPort:'监听端口（保存后重启生效）', svSavePort:'保存端口', svInstallDir:'安装目录（PANEL_HOME）', svCurrentListen:'当前监听地址',
  soTitle:'系统操作', soRestart:'重启面板', soRestartHint:'等价于命令行 panel restart（或 systemctl restart iotapanel）',
  soCoreLog:'核心日志（logs/panel.log）', soRefreshLog:'刷新日志',
  ppTitle:'插件策略', ppIdleTimeout:'空闲退出时间（分钟）', ppSave:'保存', ppPortMapFile:'端口映射文件', ppPortPool:'端口池',
  ppPortMapTable:'端口映射表（port-map.json）', ppPlugin:'插件', ppPort:'端口', ppPid:'PID', ppStartedAt:'启动时间',
  drKeepalive:'后台保活', drStart:'启动', drStop:'停止', drRestart:'重启', drLog:'插件日志', drUninstall:'卸载插件', drDanger:'危险操作',
  drStatus:'运行状态', drPortPid:'端口 / PID', noLog:'（暂无日志）', loading:'加载中…', adopted:'已接管',
  abTitle:'关于 IotaPanel', abSub:'极简微内核 · 进程级隔离 · 按需启动 —— 服务器领域的「Chrome 浏览器」。',
  lgTitle:'登录', lgUsername:'用户名', lgPassword:'密码', lgRemember:'记住我（30 天内免登录）', lgBtn:'登 录',
  spWelcome:'首次使用，请创建你自己的管理员账号（系统无默认账号）', spStep1:'创建你的管理员账号',
  spUsernamePh:'设置你的用户名（至少 3 个字符）', spPasswordPh:'至少 6 位', spConfirmPw:'确认密码',
  spNext:'创建账号并继续', spStep2:'选择基础功能插件', spStep2Sub:'可自由勾选，或跳过进入极简模式（随时可在「插件」页安装）',
  spInstall:'开始安装', spSkip:'跳过，进入极简模式', spStep3:'正在安装…', spPreparing:'准备中…', spDone:'完成',
  spDoneText:'初始化完成，即将跳转到登录页…', spNoPlugins:'暂无可用插件',
  spTokenTitle:'初始化令牌', spTokenLabel:'令牌', spTokenBtn:'验证令牌', spTokenPh:'粘贴 PANEL_SETUP_TOKEN 的值',
  spTokenHint:'为防他人抢先创建管理员，首次初始化需要一次性令牌。令牌保存在服务器安装目录下的 etc/.env（PANEL_SETUP_TOKEN 一行），面板启动日志也会打印一次；初始化完成后立即作废。',
  ovAdopted:'已接管',
  spErrTokenRequired:'请填写初始化令牌', spErrTokenWrong:'初始化令牌不正确',
  spErrUserShort:'用户名至少 3 个字符', spErrPwShort:'密码至少 6 位', spErrPwMismatch:'两次输入的密码不一致',
  spErrStore:'加载插件目录失败', spErrSetup:'初始化失败',
  spErrSetupHint:'管理员可能已创建，请尝试登录；插件可在登录后于「插件」页安装/更新。',
  spGoLogin:'前往登录', spErrNetwork:'网络错误', spVerifyFail:'验证失败', spLogHint:'（详见面板日志）',
  lgNoScript:'当前浏览器未启用 JavaScript，无法完成登录。请启用 JavaScript 后刷新页面。/ JavaScript is disabled. Please enable JavaScript and reload to sign in.',
  abCore:'核心只做三件事：用户认证、反向代理网关、插件进程调度。插件是独立同级进程，可用任意语言编写；默认休眠、按需冷启动、空闲自动退出释放内存；开启「后台保活」后进程常驻，核心重启也不受影响。',
  abStar:'觉得好用的话给我点一个 star',
},

'en': {
  overview:'Overview', plugins:'Plugins', settings:'Settings', about:'About', system:'System', logout:'Logout',
  running:'Running', stopped:'Stopped', keepalive:'Keep-alive', manage:'Manage', open:'Open',
  ovTitle:'Overview', ovSub:'Panel core status and installed plugins.', ovVersion:'Version', ovUptime:'Uptime',
  ovPlugins:'Plugins', ovHome:'Install dir', ovListen:'Listen addr', ovIdle:'Idle timeout', ovInstalled:'Installed plugins', ovNone:'(no plugins installed)',
  ovLoading:'Loading…',
  plTitle:'Plugins', plSub:'Install a plugin package (.tar.gz) from a URL / GitHub Release with optional SHA-256 check, or drop a folder into plugins/ and restart.',
  plUrlInstall:'Install from URL / GitHub', plUrlPh:'https://github.com/xxx/plugin/releases/download/v1/plugin.tar.gz',
  plShaPh:'SHA256 (optional)', plDownload:'Download & install', plManualHint:'Paste a .tar.gz direct link (GitHub Releases work). Manual: copy the plugin folder to PANEL_HOME/plugins/<name>/ then run panel restart.',
  plNone:'(no plugins installed — use the URL above or drop a folder into plugins/)',
  stTitle:'Settings', stSub:'Appearance, account security, panel service and plugin policy.', thTitle:'Theme', lang:'Language', langHint:'Plugin pages follow this language setting.',
  appearanceMode:'Appearance mode', modeLight:'Light', modeDark:'Dark',
  themeSage:'Sage', themeOcean:'Ocean', themeRose:'Rose', themeLilac:'Lilac', themeMono:'Mono',
  storeTitle:'Official Plugin Store', storeSub:'Built-in official plugins: install or update in one click, then open from the sidebar.',
  storeInstall:'Install', storeUpdate:'Update', storeProcessing:'Working…', storeInstalled:'Installed', storeUpdateAvail:'Update available',
  storeInstallOk:'Plugin "{name}" installed', storeUpdateOk:'Plugin "{name}" updated', storeUpdatedVer:'Updated to v{ver}',
  storeLoadFail:'Failed to load the official plugin catalog',
  close:'Close', menu:'Menu', retry:'Retry', anonymous:'Anonymous', minutesUnit:'min', firstLogin:'(first sign-in)',
  pluginDetails:'Plugin details', bootLoadFailed:'Failed to load panel data: {msg}. Check the network or panel service and retry.',
  unameLenErr:'Username must be 3-32 characters', unameChanged:'Username changed to {name}',
  confirmRestart:'Restart the panel now? Keep-alive plugins are unaffected; this page will briefly disconnect.', restartTriggered:'Restart triggered',
  savedNeedRestart:'Port saved; restart the panel to apply (systemctl restart iotapanel)', savedOk:'Saved',
  urlRequired:'Please enter a plugin package URL', downloading:'Downloading…', installOkToast:'"{plugin}" installed (v{version})',
  oldPwRequired:'Please enter your current password', newPwShort:'New password must be at least 6 characters', newPwMismatch:'New passwords do not match',
  pwChanged:'Password changed', pwRevokeSuffix:' ({n} other sessions revoked)', secSaved:'Login security policy saved',
  confirmRevokeOthers:'Sign out all sessions except this one?', revokedCount:'Signed out {n} sessions',
  confirmRevokeOne:'Revoke this session?', revokedOneOk:'Session revoked', currentTag:'Current', revokeBtn:'Revoke',
  idleRangeErr:'Enter minutes between 1 and 1440', idleSaved:'Saved: idle plugins exit after {n} minutes',
  portMapEmpty:'(no running plugin processes)', sessionsEmpty:'(no active sessions)', noLogTip:'(no log yet)',
  statusRunning:'● Running', statusStopped:'○ Stopped',
  openStarting:'Starting plugin "{name}"… (first cold start takes ~1-2s)', openStartFail:'Failed to start plugin "{name}": {msg}',
  openTimeout:'Plugin page timed out loading. Click ⚙ in the sidebar to view its log.',
  keepaliveOnMsg:'Keep-alive enabled', keepaliveOffMsg:'Keep-alive disabled',
  confirmUninstall:'Uninstall plugin "{name}"? Its directory and config will be deleted.', pluginUninstalled:'Plugin uninstalled',
  ovPluginsStat:'{total} ({running} running)',
  portRangeErr:'Port must be between 1 and 65535', durDay:'d', durHour:'h', durMin:'m', durSec:'s',
  acTitle:'Account & Security', acUsername:'Username', acCreated:'Created', acLastLogin:'Last login',
  acChangePw:'Change password (other sessions will be signed out)', acOldPw:'Current password', acNewPw:'New password (min 6 chars)', acConfirmPw:'Confirm new password',
  acChangePwBtn:'Change password', acPolicy:'Login security policy', acFailLimit:'Max failed attempts', acLockMinutes:'Lockout (minutes)',
  acSavePolicy:'Save policy', acSessions:'Sessions (revocable)', acRevokeAll:'Sign out all other sessions', acRevoke:'Revoke',
  acTime:'Login time', acIp:'IP', acBrowser:'Browser', acAction:'Action',
  acChangeUser:'Change username', acSaveUser:'Save', acCancel:'Cancel',
  svTitle:'Panel Service', svListenPort:'Listen port (restart to apply)', svSavePort:'Save port', svInstallDir:'Install dir (PANEL_HOME)', svCurrentListen:'Current listen addr',
  soTitle:'System Actions', soRestart:'Restart panel', soRestartHint:'Same as panel restart (or systemctl restart iotapanel)',
  soCoreLog:'Core log (logs/panel.log)', soRefreshLog:'Refresh log',
  ppTitle:'Plugin Policy', ppIdleTimeout:'Idle exit time (minutes)', ppSave:'Save', ppPortMapFile:'Port map file', ppPortPool:'Port pool',
  ppPortMapTable:'Port map (port-map.json)', ppPlugin:'Plugin', ppPort:'Port', ppPid:'PID', ppStartedAt:'Started at',
  drKeepalive:'Keep alive', drStart:'Start', drStop:'Stop', drRestart:'Restart', drLog:'Plugin log', drUninstall:'Uninstall', drDanger:'Danger zone',
  drStatus:'Status', drPortPid:'Port / PID', noLog:'(no log yet)', loading:'Loading…', adopted:'Adopted',
  abTitle:'About IotaPanel', abSub:'Microkernel · process isolation · lazy start — the "Chrome browser" for servers.',
  lgTitle:'Sign in', lgUsername:'Username', lgPassword:'Password', lgRemember:'Remember me (30 days)', lgBtn:'Sign in',
  spWelcome:'Create your own admin account (no default account)', spStep1:'Create your admin account',
  spUsernamePh:'Pick a username (min 3 chars)', spPasswordPh:'min 6 chars', spConfirmPw:'Confirm password',
  spNext:'Create & continue', spStep2:'Choose basic plugins', spStep2Sub:'Pick freely, or skip for minimal mode (install later in Plugins page)',
  spInstall:'Install', spSkip:'Skip, minimal mode', spStep3:'Installing…', spPreparing:'Preparing…', spDone:'Done',
  spDoneText:'Setup complete, redirecting to sign-in…', spNoPlugins:'(no plugins available)',
  spTokenTitle:'Setup token', spTokenLabel:'Token', spTokenBtn:'Verify token', spTokenPh:'Paste the PANEL_SETUP_TOKEN value',
  spTokenHint:'To stop anyone else from creating the first admin account, setup requires a one-time token. It is stored in <install dir>/etc/.env as PANEL_SETUP_TOKEN, printed once in the startup log, and voided as soon as setup completes.',
  ovAdopted:'Adopted',
  spErrTokenRequired:'Please enter the setup token', spErrTokenWrong:'Invalid setup token',
  spErrUserShort:'Username must be at least 3 characters', spErrPwShort:'Password must be at least 6 characters', spErrPwMismatch:'Passwords do not match',
  spErrStore:'Failed to load the plugin catalog', spErrSetup:'Setup failed',
  spErrSetupHint:'The admin account may already have been created. Try signing in; you can install or update plugins later on the Plugins page.',
  spGoLogin:'Go to sign in', spErrNetwork:'Network error', spVerifyFail:'Verification failed', spLogHint:'(see the panel log for details)',
  lgNoScript:'JavaScript is disabled, so sign-in cannot complete. Please enable JavaScript and reload. / 请启用 JavaScript 后刷新页面完成登录。',
  abCore:'The core does exactly three things: authentication, a reverse-proxy gateway, and plugin process scheduling. Plugins are separate sibling processes in any language; they sleep by default, start on demand, and exit when idle to free memory. With keep-alive on, they stay resident across core restarts.',
  abStar:'If you find it useful, please give it a star.',
},
};

/* ---------- 运行时 ---------- */
let _curLang = 'zh-CN';

function detectLang() {
  const saved = localStorage.getItem('mp-lang');
  if (saved && I18N[saved]) return saved;
  const nav = (navigator.language || 'en').toLowerCase();
  return nav.startsWith('zh') ? 'zh-CN' : 'en';
}

function t(key, vars) {
  const dict = I18N[_curLang] || I18N['zh-CN'];
  let s = dict[key] || I18N['zh-CN'][key] || key;
  if (vars) Object.keys(vars).forEach(k => { s = s.replace(new RegExp('\\{' + k + '\\}', 'g'), String(vars[k])); });
  return s;
}

function setLang(code) {
  _curLang = I18N[code] ? code : 'zh-CN';
  localStorage.setItem('mp-lang', _curLang);
  document.documentElement.lang = _curLang;
  applyStaticI18n();
  document.dispatchEvent(new CustomEvent('langchange', { detail: _curLang }));
}

/* 翻译静态 [data-i18n] 元素（支持 input 用 data-i18n-ph 翻译占位符） */
function applyStaticI18n() {
  document.querySelectorAll('[data-i18n]').forEach(el => {
    const key = el.dataset.i18n;
    const txt = t(key);
    if (el.dataset.i18nPh !== undefined) el.setAttribute('placeholder', txt);
    else el.textContent = txt;
  });
  document.querySelectorAll('[data-i18n-aria]').forEach(el => {
    el.setAttribute('aria-label', t(el.dataset.i18nAria));
  });
  document.querySelectorAll('[data-lang]').forEach(el => {
    el.classList.toggle('active', el.dataset.lang === _curLang);
  });
}

/* 自动初始化 */
(function () {
  const lang = localStorage.getItem('mp-lang') || detectLang();
  setLang(lang);
})();
