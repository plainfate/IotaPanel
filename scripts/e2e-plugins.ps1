# 六插件端到端冒烟脚本（Windows / 面板式验收，PowerShell 5.1 与 7 均可运行）
#
# 用途：不依赖 bash，模拟 build.sh 的「编译插件 → 放进 PANEL_HOME/plugins/<name>/bin」步骤，
#       然后启动面板核心，逐个冷启动插件并请求其真实接口，确认「装得上、起得来、页面能开、
#       自带 API 有响应」。只需 go 与 PowerShell，Windows 开发机上可直接跑。
#
# 与 scripts/e2e-plugins.sh 的分工（两者都真起进程，别重复维护同一套断言）：
#   - e2e-plugins.sh 是跨平台主入口（Linux/macOS/Git Bash），断言「页面 200 + HTML」；
#   - 本脚本保留两处它没有的差异：① 额外探测每个插件自带的 JSON 接口（验证网关路径改写）；
#     ② 完全走 PowerShell 原生命令，便于在只有 Windows 的机器上验收。
#   若要扩断言，优先加在 internal/e2e/e2e_test.go（go test 里可跑、可回归），其次 .sh。
#
# 用法：powershell -ExecutionPolicy Bypass -File scripts\e2e-plugins.ps1
#       （有 PowerShell 7 时：pwsh -File scripts\e2e-plugins.ps1）
# 说明：仅用于本地/CI 验收，不参与发布构建。
#
# 注意：本文件必须保存为「UTF-8 带 BOM」。Windows PowerShell 5.1 在没有 BOM 时按
# 系统 ANSI 代码页解析脚本，中文注释会被拆成非法字节，导致整份脚本解析失败
# （报 "Unexpected token"）——这正是上一版脚本从未跑通的原因之一，别把 BOM 去掉。

$ErrorActionPreference = 'Stop'

# ---------- 公共部分 ----------
$repo = Split-Path -Parent (Split-Path -Parent $MyInvocation.MyCommand.Path)
if (-not (Test-Path (Join-Path $repo 'go.mod'))) { throw "找不到仓库根目录（go.mod）: $repo" }
if (-not (Get-Command go -ErrorAction SilentlyContinue)) { throw "找不到 go：请先把 Go 工具链放进 PATH（go version 应能输出）" }

# 插件清单（与 package.sh 的 linux 列表一致）
$script:plugins = @('hello', 'file-manager', 'resource-monitor', 'terminal', 'https-front', 'mcp-agent')
$script:user = 'admin'
$script:pass = 'AdminPass123'

$script:work = Join-Path ([System.IO.Path]::GetTempPath()) ('iotae2e-' + [guid]::NewGuid().ToString('N').Substring(0, 8))
$script:homeDir = Join-Path $script:work 'home'
$script:panelLog = Join-Path $script:work 'panel.err.log'
$script:panelOut = Join-Path $script:work 'panel.out.log'
$script:base = ''
$script:panelProc = $null
$script:setupSession = $null
$script:web = $null
$script:installed = @()
$script:rows = @()

function Write-Step([string]$msg) { Write-Host "`n==> $msg" -ForegroundColor Yellow }
function Write-Ok([string]$msg) { Write-Host "  ✓ $msg" -ForegroundColor Green }
function Write-Note([string]$msg) { Write-Host "  $msg" -ForegroundColor DarkGray }

# Invoke-Panel 统一封装一次 REST 调用，把 4xx/5xx 当成「返回状态码」而不是异常。
# 为什么不用 -SkipHttpErrorCheck：那是 PowerShell 7 才有的参数，5.1 会直接报「无法识别」，
# 而本脚本要在 5.1 上也能跑，所以统一走 try/catch 取状态码。
function Invoke-Panel {
  param(
    [string]$Method = 'GET',
    [string]$Path,
    [string]$Body,
    $Session,
    [hashtable]$AuthHeaders
  )
  $req = @{
    Uri             = "$script:base$Path"
    Method          = $Method
    UseBasicParsing = $true
    TimeoutSec      = 60
  }
  if ($Session) { $req.WebSession = $Session }
  if ($Body) { $req.Body = $Body; $req.ContentType = 'application/json' }
  if ($AuthHeaders) { $req.Headers = $AuthHeaders }
  try {
    $r = Invoke-WebRequest @req
    return @{ Status = [int]$r.StatusCode; Body = [string]$r.Content; Headers = $r.Headers }
  } catch {
    $resp = $null
    try { $resp = $_.Exception.Response } catch { }
    if ($null -eq $resp) { throw }
    $code = 0
    try { $code = [int]$resp.StatusCode } catch { $code = 0 }
    $text = ''
    try {
      $stream = $resp.GetResponseStream()
      if ($stream) { $text = (New-Object System.IO.StreamReader($stream)).ReadToEnd() }
    } catch { }
    return @{ Status = $code; Body = $text; Headers = $null }
  }
}

function Wait-Ready {
  # 轮询 /api/setup/state 代替 sleep：机器慢就多等几轮，而不是写死等 15 秒。
  $deadline = (Get-Date).AddSeconds(60)
  while ((Get-Date) -lt $deadline) {
    if ($script:panelProc -and $script:panelProc.HasExited) { throw '面板进程在就绪前退出' }
    try {
      $r = Invoke-Panel -Path '/api/setup/state'
      if ($r.Status -eq 200) { return }
    } catch { }
    Start-Sleep -Milliseconds 150
  }
  throw "面板在 60 秒内没有就绪（GET $script:base/api/setup/state 一直失败）"
}

function Get-EnvValue([string]$key) {
  # 只按 UTF-8 读 etc/.env：5.1 的 Get-Content 默认按 ANSI 解码，会把非 ASCII 内容读坏。
  $path = Join-Path $script:homeDir 'etc/.env'
  $value = ''
  foreach ($line in [System.IO.File]::ReadAllLines($path, [System.Text.Encoding]::UTF8)) {
    $t = $line.Trim()
    if ($t.StartsWith("$key=")) { $value = $t.Substring($key.Length + 1).Trim().Trim('"', "'") }
  }
  return $value
}

function Test-PortFree([int]$port) {
  # 能不能绑上回环端口，就是「有没有人在听」的判据（比试连更少受防火墙影响）
  $listener = $null
  try {
    $listener = New-Object System.Net.Sockets.TcpListener([System.Net.IPAddress]::Loopback, $port)
    $listener.Start()
    return $true
  } catch {
    return $false
  } finally {
    if ($listener) { $listener.Stop() }
  }
}

function Stop-Panel {
  if (-not $script:panelProc) { return }
  # 先请核心自己停插件：核心被强杀时插件子进程会变孤儿，继续占着 19000-19999 端口，
  # 下一次跑验收就会撞上「插件启动超时」，表现为莫名其妙的 502。
  if ($script:web) {
    foreach ($p in $script:installed) {
      try { $null = Invoke-Panel -Method POST -Path "/api/plugins/$p/stop" -Session $script:web } catch { }
    }
  }
  # Windows 上 Stop-Process 只结束核心自己，taskkill /T 才会连插件子进程一起收掉
  & taskkill /F /T /PID $script:panelProc.Id 2>$null | Out-Null
  try { Stop-Process -Id $script:panelProc.Id -Force -ErrorAction SilentlyContinue } catch { }
  $script:panelProc = $null
}

function Remove-WorkDir {
  if (-not $script:work) { return }
  # 被杀的子进程可能还短暂持有临时目录里的 exe 句柄，重试几次再放弃
  for ($i = 0; $i -lt 5; $i++) {
    try {
      Remove-Item -LiteralPath $script:work -Recurse -Force -ErrorAction Stop
      return
    } catch {
      Start-Sleep -Milliseconds 300
    }
  }
}

function Show-PanelTail {
  Write-Host "`n---- 面板日志尾部（最后 60 行）----" -ForegroundColor DarkGray
  foreach ($f in @($script:panelErr, $script:panelOut)) {
    if ($f -and (Test-Path $f)) {
      Get-Content -LiteralPath $f -Tail 60 -ErrorAction SilentlyContinue | ForEach-Object { Write-Host $_ }
    }
  }
}

$script:panelErr = $script:panelLog
$exitCode = 0
try {
  New-Item -ItemType Directory -Force -Path `
    (Join-Path $script:homeDir 'bin'), (Join-Path $script:homeDir 'etc'), (Join-Path $script:homeDir 'data'), `
    (Join-Path $script:homeDir 'logs'), (Join-Path $script:homeDir 'plugins') | Out-Null
  Write-Host "仓库: $repo"
  Write-Host "工作目录: $script:work"

  # ---------- 1. 编译插件 + 核心 ----------
  Write-Step '[1/5] 编译插件与核心'
  foreach ($p in $script:plugins) {
    $dir = Join-Path $repo "plugins\$p"
    if (-not (Test-Path $dir)) { Write-Note "跳过不存在的插件: $p"; continue }
    $outDir = Join-Path $script:homeDir "plugins\$p\bin"
    New-Item -ItemType Directory -Force -Path $outDir | Out-Null
    Push-Location $dir
    try {
      & go build -trimpath -o (Join-Path $outDir "$p.exe") .
      if ($LASTEXITCODE -ne 0) { throw "插件编译失败: $p" }
    } finally { Pop-Location }
    # manifest 的 command 写的是 bin/<name>，而 Windows 产物带 .exe；
    # 核心用 os.Stat 校验入口路径，不改这一行就会直接报「插件入口不存在」。
    $mf = [System.IO.File]::ReadAllText((Join-Path $dir 'manifest.yaml'), [System.Text.Encoding]::UTF8)
    $mf = [regex]::Replace($mf, '(?m)^command:\s*bin/([A-Za-z0-9._-]+)', 'command: bin/$1.exe')
    [System.IO.File]::WriteAllText((Join-Path $script:homeDir "plugins\$p\manifest.yaml"), $mf,
      (New-Object System.Text.UTF8Encoding($false)))
    $script:installed += $p
    Write-Ok "$p"
  }
  if ($script:installed.Count -eq 0) { throw '没有任何插件被编译安装' }

  Push-Location $repo
  try {
    & go build -trimpath -o (Join-Path $script:homeDir 'bin\panel.exe') ./cmd/panel
    if ($LASTEXITCODE -ne 0) { throw '核心编译失败' }
  } finally { Pop-Location }
  Write-Ok 'panel core'

  # ---------- 2. 启动核心 ----------
  Write-Step '[2/5] 启动面板核心'
  $port = 0
  for ($p = 18900; $p -lt 18980; $p++) {
    if (Test-PortFree $p) { $port = $p; break }
  }
  if ($port -eq 0) { throw '在 18900-18979 范围内找不到空闲端口' }
  $script:base = "http://127.0.0.1:$port"

  $env:PANEL_HOME = $script:homeDir
  $env:LISTEN_ADDR = "127.0.0.1:$port"
  try {
    $script:panelProc = Start-Process -FilePath (Join-Path $script:homeDir 'bin\panel.exe') -PassThru -NoNewWindow `
      -RedirectStandardOutput $script:panelOut -RedirectStandardError $script:panelLog
  } finally {
    Remove-Item Env:PANEL_HOME -ErrorAction SilentlyContinue
    Remove-Item Env:LISTEN_ADDR -ErrorAction SilentlyContinue
  }
  Wait-Ready
  Write-Ok "监听 $script:base（pid $($script:panelProc.Id)）"

  # ---------- 3. 取初始化令牌并建管理员 ----------
  Write-Step '[3/5] 初始化向导（验证令牌门禁）'
  $state = (Invoke-Panel -Path '/api/setup/state').Body | ConvertFrom-Json
  if (-not $state.need_token) { throw '未初始化时 setup/state 应提示需要令牌' }

  # 无令牌必须先被拒（否则任何能连上端口的人都能抢先建号夺权）
  $r = Invoke-Panel -Method POST -Path '/api/setup/start' `
    -Body '{"username":"attacker","password":"Pwned12345","plugins":[]}'
  if ($r.Status -ne 401) { throw "严重：无令牌竟然可以初始化（状态 $($r.Status)）！" }
  Write-Ok '无令牌被拒绝（401）'

  $token = Get-EnvValue 'PANEL_SETUP_TOKEN'
  if (-not $token) { throw '未能从 etc/.env 读到 PANEL_SETUP_TOKEN' }
  Write-Ok "从 etc/.env 取到令牌（长度 $($token.Length)）"

  $script:setupSession = New-Object Microsoft.PowerShell.Commands.WebRequestSession
  $r = Invoke-Panel -Method POST -Path '/api/setup/verify' -Session $script:setupSession `
    -Body (@{ token = $token } | ConvertTo-Json)
  if ($r.Status -ne 200) { throw "令牌校验失败（$($r.Status)）：$($r.Body)" }
  Write-Ok '令牌验证通过，已取得向导通行证'

  $r = Invoke-Panel -Method POST -Path '/api/setup/start' -Session $script:setupSession `
    -Body (@{ username = $script:user; password = $script:pass; plugins = @() } | ConvertTo-Json)
  if ($r.Status -ne 202) { throw "提交初始化失败（$($r.Status)）：$($r.Body)" }

  $inited = $false
  $deadline = (Get-Date).AddSeconds(60)
  while ((Get-Date) -lt $deadline) {
    $st = Invoke-Panel -Path '/api/setup/status' -Session $script:setupSession
    if ($st.Status -eq 200) {
      $d = $st.Body | ConvertFrom-Json
      if ($d.error) { throw "初始化失败: $($d.error)" }
      if ($d.complete) { $inited = $true; break }
    } elseif ($st.Status -eq 400) {
      # 建号成功的一瞬间 setupAuth 就以「面板已初始化」挡掉 status，
      # 因此这里可能先看到 400 而不是 complete=true（面板现有行为，前端进度条同理会卡住）。
      Write-Note 'status 在收尾阶段返回 400（面板已初始化），视为完成'
      $inited = $true; break
    } else {
      throw "轮询 /api/setup/status 得到意外状态 $($st.Status)"
    }
    Start-Sleep -Milliseconds 50
  }
  if (-not $inited) { throw '初始化在 60 秒内没有完成' }
  Write-Ok "管理员 $($script:user) 已创建"

  # 初始化后令牌必须用毕即焚：.env 清空 + 旧令牌不可复用
  if ((Get-EnvValue 'PANEL_SETUP_TOKEN')) { throw '初始化完成后 etc/.env 里的令牌没有被清空' }
  $r = Invoke-Panel -Method POST -Path '/api/setup/verify' -Body (@{ token = $token } | ConvertTo-Json)
  if ($r.Status -ne 400) { throw "初始化完成后旧令牌仍然可用（状态 $($r.Status)），令牌没有失效" }
  Write-Ok '令牌用毕即焚（.env 已清空，旧令牌复用被拒 400）'

  # ---------- 4. 登录 + 逐个插件验收 ----------
  Write-Step '[4/5] 登录并逐个打开插件'
  $script:web = New-Object Microsoft.PowerShell.Commands.WebRequestSession
  $r = Invoke-Panel -Method POST -Path '/api/login' -Session $script:web `
    -Body (@{ username = $script:user; password = $script:pass } | ConvertTo-Json)
  if ($r.Status -ne 200) { throw "登录失败（$($r.Status)）：$($r.Body)" }
  Write-Ok '登录成功'

  $list = (Invoke-Panel -Path '/api/plugins' -Session $script:web).Body | ConvertFrom-Json
  Write-Note "已扫描到插件: $(($list.plugins | ForEach-Object { $_.name }) -join ', ')"
  foreach ($p in $script:installed) {
    if (-not ($list.plugins | Where-Object { $_.name -eq $p })) { throw "插件 $p 没有被自动登记（拷贝即安装失效）" }
  }

  $failed = $false
  foreach ($p in $script:installed) {
    $sw = [System.Diagnostics.Stopwatch]::StartNew()
    $start = Invoke-Panel -Method POST -Path "/api/plugins/$p/start" -Session $script:web
    if ($start.Status -ne 200) { throw "插件 $p 启动失败（$($start.Status)）：$($start.Body)" }
    # 轮询页面直到 200，而不是固定 sleep：端口就绪时间因机器而异
    $page = $null
    $deadline = (Get-Date).AddSeconds(30)
    while ((Get-Date) -lt $deadline) {
      $page = Invoke-Panel -Path "/p/$p/" -Session $script:web
      if ($page.Status -eq 200) { break }
      Start-Sleep -Milliseconds 200
    }
    $ct = ''
    if ($page.Headers) { $ct = [string]$page.Headers['Content-Type'] }
    $elapsed = [int]$sw.Elapsed.TotalMilliseconds

    # 各插件自带的信息接口（经网关路径改写后应仍可用）
    $probe = switch ($p) {
      'file-manager'     { 'api/info' }
      'resource-monitor' { 'api/stats' }
      'hello'            { 'api/info' }
      'terminal'         { 'api/info' }
      'https-front'      { 'api/status' }
      'mcp-agent'        { 'api/config' }
      default            { $null }
    }
    $apiCode = '-'
    if ($probe) {
      # mcp-agent 的配置接口要的是插件自己的 Bearer 令牌（面板登录不管用）：
      # 令牌在插件首次启动时写到 PANEL_HOME/etc/mcp-agent/token，读不到就按未授权期望。
      $auth = $null
      if ($p -eq 'mcp-agent') {
        $tokenFile = Join-Path $script:homeDir 'etc\mcp-agent\token'
        if (Test-Path $tokenFile) {
          $bearer = [System.IO.File]::ReadAllText($tokenFile, [System.Text.Encoding]::UTF8).Trim()
          if ($bearer) { $auth = @{ Authorization = "Bearer $bearer" } }
        }
      }
      $api = Invoke-Panel -Path "/p/$p/$probe" -Session $script:web -AuthHeaders $auth
      $apiCode = "$($api.Status)"
    }

    $script:rows += [pscustomobject]@{
      插件   = $p
      HTTP   = $page.Status
      类型   = $ct
      接口   = $apiCode
      耗时ms = $elapsed
    }
    if ($page.Status -ne 200) {
      Write-Host "  ✗ $p 页面返回 $($page.Status)" -ForegroundColor Red
      $failed = $true
    } elseif ($ct -notlike 'text/html*') {
      Write-Host "  ✗ $p 页面 Content-Type 不是 HTML：$ct" -ForegroundColor Red
      $failed = $true
    } elseif ($apiCode -ne '-' -and $apiCode -notmatch '^2\d\d$') {
      Write-Host "  ✗ $p 的 $probe 返回 $apiCode" -ForegroundColor Red
      $failed = $true
    } else {
      Write-Note "$p → 200 $ct（${elapsed}ms，$probe=$apiCode）"
    }
  }
  if ($failed) { throw '有插件页面或接口未通过验收' }

  # ---------- 5. 收尾 ----------
  Write-Step '[5/5] 收尾'
} catch {
  $exitCode = 1
  Write-Host "`n错误：$($_.Exception.Message)" -ForegroundColor Red
  Show-PanelTail
} finally {
  Stop-Panel
  Remove-WorkDir
}

if ($exitCode -ne 0) { exit $exitCode }

Write-Host "`n===== 验收结果 =====" -ForegroundColor Cyan
# 手排版而不是 Format-Table：中文表头是双宽字符，-AutoSize 算不准列宽，表格会散架
Write-Host ('{0,-16} {1,-6} {2,-28} {3,-5} {4}' -f 'plugin', 'HTTP', 'content-type', 'API', 'ms')
foreach ($row in $script:rows) {
  Write-Host ('{0,-16} {1,-6} {2,-28} {3,-5} {4}' -f $row.插件, $row.HTTP, $row.类型, $row.接口, $row.耗时ms)
}
Write-Host "`n全部 $($script:rows.Count) 个插件：页面 200、类型 HTML、自带接口 2xx" -ForegroundColor Green
Write-Host '面板进程已停止，临时目录已删除' -ForegroundColor DarkGray
exit 0
