# Windows 安装程序验收：静默安装 → 检查文件、快捷方式、登记信息、后台服务和本地接口 →
# 后台服务意外退出后自动重启 →（给了 -UpdateZip 时）后台服务自动更新并用新版本重新启动 →
# 覆盖安装（升级路径）→ 静默卸载 → 检查清理干净。CI 在 windows-latest 上运行，也可以在虚拟机里手动运行：
#
#   powershell -ExecutionPolicy Bypass -File deploy\windows\install-test.ps1 -Setup dist\MeshNet-Setup-windows-amd64.exe
#
# -UpdateZip 是版本号为 99.0.0 的 meshnet-windows-amd64.zip（MESHNET_VERSION=99.0.0 ./build.sh windows），
# 由脚本里的临时更新服务器提供给后台服务。
#
# 需要管理员身份（安装后台服务）。GitHub 的 Windows 运行环境默认是管理员且不弹 UAC 确认。
param([Parameter(Mandatory = $true)][string]$Setup, [string]$UpdateZip)

$ErrorActionPreference = 'Stop'
$Setup = (Resolve-Path $Setup).Path
$dir = Join-Path $env:LOCALAPPDATA 'Programs\MeshNet'
$svcDir = Join-Path $env:ProgramFiles 'MeshNet'
$uninstKey = 'HKCU:\Software\Microsoft\Windows\CurrentVersion\Uninstall\MeshNet'
$links = @(
  (Join-Path ([Environment]::GetFolderPath('Programs')) 'MeshNet.lnk'),
  (Join-Path ([Environment]::GetFolderPath('Desktop')) 'MeshNet.lnk')
)

function Step($msg) { Write-Host "==> $msg" }
function Fail($msg) { Write-Host "::error::$msg"; exit 1 }
function Check($cond, $msg) { if (-not $cond) { Fail $msg } else { Write-Host "  ok  $msg" } }

# 安装程序和卸载程序都是窗口程序（没有控制台），用 Start-Process -Wait 取退出码
function Run($exe, $argList) {
  $p = Start-Process -FilePath $exe -ArgumentList $argList -Wait -PassThru
  return $p.ExitCode
}

# 等待条件成立，最多 $seconds 秒
function WaitFor([scriptblock]$cond, $seconds) {
  for ($i = 0; $i -lt $seconds; $i++) {
    if (& $cond) { return $true }
    Start-Sleep -Seconds 1
  }
  return (& $cond)
}

function Status {
  try { return Invoke-RestMethod -Uri 'http://127.0.0.1:41641/status' -TimeoutSec 3 } catch { return $null }
}

function StatusState { $s = Status; if ($s) { return $s.state } return $null }

function ServicePid { return (Get-CimInstance Win32_Service -Filter "Name='MeshNet'").ProcessId }

function ServiceLog {
  $log = Join-Path $env:ProgramData 'MeshNet\meshnet.log'
  if (Test-Path $log) { Get-Content $log -Tail 25 | Write-Host }
}

# 后台服务的访问权限、意外退出后的自动重启
function CheckRecovery {
  Step '后台服务的访问权限和自动重启'
  $sd = (sc.exe sdshow MeshNet) -join ''
  Check ($sd -match '\(A;;[A-Z]*RP[A-Z]*;;;IU\)') "本机登录的用户可以启动后台服务（$sd）"
  $old = ServicePid
  Stop-Process -Id $old -Force
  Check (WaitFor { $p = ServicePid; (Get-Service MeshNet).Status -eq 'Running' -and $p -and $p -ne $old } 30) '后台服务被强制结束后自动重启'
  Check (WaitFor { $null -ne (StatusState) } 30) '重启后本地接口可用'
}

# 后台服务自动更新：临时更新服务器提供 99.0.0，meshnet update 让后台服务下载、替换程序、退出，
# 然后应当由服务自己（不经过管理员授权）用新版本重新启动
function CheckSelfUpdate($zip) {
  Step '后台服务自动更新后重新启动'
  $zip = (Resolve-Path $zip).Path
  $port = 18089
  $base = "http://127.0.0.1:$port"
  $info = [ordered]@{
    version = '99.0.0'; published_at = (Get-Date).ToUniversalTime().ToString('yyyy-MM-ddTHH:mm:ssZ')
    url = "$base/dl/meshnet-windows-amd64.zip"; file_name = 'meshnet-windows-amd64.zip'
    size = (Get-Item $zip).Length; sha256 = (Get-FileHash $zip -Algorithm SHA256).Hash.ToLower(); page_url = "$base/"
  } | ConvertTo-Json -Compress
  $server = Start-Job -ArgumentList $port, $info, $zip -ScriptBlock {
    param($port, $info, $zip)
    $l = [System.Net.HttpListener]::new()
    $l.Prefixes.Add("http://127.0.0.1:$port/")
    $l.Start()
    while ($true) {
      $c = $l.GetContext()
      $path = $c.Request.Url.AbsolutePath
      if ($path -eq '/api/release/latest') { $b = [Text.Encoding]::UTF8.GetBytes($info); $c.Response.ContentType = 'application/json' }
      elseif ($path -like '/dl/*') { $b = [IO.File]::ReadAllBytes($zip) }
      else { $c.Response.StatusCode = 404; $b = [byte[]]@() }
      $c.Response.ContentLength64 = $b.Length
      if ($b.Length) { $c.Response.OutputStream.Write($b, 0, $b.Length) }
      $c.Response.Close()
    }
  }
  try {
    Check (WaitFor { try { (Invoke-RestMethod "$base/api/release/latest" -TimeoutSec 2).version -eq '99.0.0' } catch { $false } } 20) '临时更新服务器已启动'
    # 未登录的设备从状态文件里的服务器地址检查更新
    $statePath = Join-Path $env:ProgramData 'MeshNet\state.json'
    Set-Content -Path $statePath -Value ('{"server":"' + $base + '"}') -Encoding ascii
    $old = ServicePid
    $out = Join-Path $env:TEMP 'meshnet-update.txt'
    $p = Start-Process -FilePath (Join-Path $dir 'meshnet.exe') -ArgumentList 'update' -NoNewWindow -PassThru `
      -RedirectStandardOutput $out -RedirectStandardError "$out.err"
    if (-not $p.WaitForExit(240000)) { $p.Kill(); Get-Content $out, "$out.err" | Write-Host; ServiceLog; Fail 'meshnet update 4 分钟内没有结束' }
    Get-Content $out, "$out.err" | Write-Host
    ServiceLog
    Check ($p.ExitCode -eq 0) "meshnet update 退出码为 0（实际 $($p.ExitCode)）"
    $st = Status
    Check ($st -and $st.version -eq '99.0.0') "后台服务已用新版本运行（$($st.version)）"
    $new = ServicePid
    Check ((Get-Service MeshNet).Status -eq 'Running' -and $new -ne $old) "后台服务已重新启动（进程 $old → $new）"
  } finally {
    Stop-Job $server -ErrorAction SilentlyContinue
    Receive-Job $server -ErrorAction SilentlyContinue | Write-Host
    Remove-Job $server -Force -ErrorAction SilentlyContinue
  }
}

function CheckInstalled($label) {
  Step "检查安装结果（$label）"
  foreach ($f in 'meshnet-gui.exe', 'meshnet.exe', 'wintun.dll', 'uninstall.exe') {
    Check (Test-Path (Join-Path $dir $f)) "程序目录有 $f"
  }
  foreach ($l in $links) { Check (Test-Path $l) "快捷方式 $l" }
  $shell = New-Object -ComObject WScript.Shell
  Check ($shell.CreateShortcut($links[1]).TargetPath -ieq (Join-Path $dir 'meshnet-gui.exe')) '桌面快捷方式指向 meshnet-gui.exe'
  $reg = Get-ItemProperty -Path $uninstKey -ErrorAction SilentlyContinue
  Check ($null -ne $reg -and $reg.DisplayVersion) "「应用和功能」已登记（版本 $($reg.DisplayVersion)）"
  Check ($reg.QuietUninstallString -like '*uninstall.exe*/S*') '登记了静默卸载命令'
  foreach ($f in 'meshnet.exe', 'wintun.dll') {
    Check (Test-Path (Join-Path $svcDir $f)) "服务目录有 $f"
  }
  Check (WaitFor { (Get-Service MeshNet -ErrorAction SilentlyContinue).Status -eq 'Running' } 30) '后台服务 MeshNet 正在运行'
  $svc = Get-CimInstance Win32_Service -Filter "Name='MeshNet'"
  Check ($svc.StartMode -eq 'Auto') '后台服务开机自动启动'
  Check ($svc.PathName -like "*$svcDir*") "后台服务从 Program Files 运行（$($svc.PathName)）"
  WaitFor { $null -ne (StatusState) } 30 | Out-Null
  $state = StatusState
  Check ($state -eq 'needs_login') "本地接口可用，状态为未登录（$state）"
  try { & (Join-Path $dir 'meshnet.exe') status 2>&1 | Out-String | Write-Host } catch { Write-Host $_ }
}

Step '静默安装'
$code = Run $Setup '/S'
Check ($code -eq 0) "安装程序退出码为 0（实际 $code）"
CheckInstalled '首次安装'
CheckRecovery
if ($UpdateZip) { CheckSelfUpdate $UpdateZip }

Step '再次静默安装（覆盖安装 / 升级路径）'
$code = Run $Setup '/S'
Check ($code -eq 0) "覆盖安装退出码为 0（实际 $code）"
CheckInstalled '覆盖安装'

Step '静默卸载'
$code = Run (Join-Path $dir 'uninstall.exe') '/S'
Check ($code -eq 0) "卸载程序退出码为 0（实际 $code）"
Check (WaitFor { -not (Get-Service MeshNet -ErrorAction SilentlyContinue) } 30) '后台服务已移除'
Check (-not (Test-Path $uninstKey)) '「应用和功能」登记已删除'
foreach ($l in $links) { Check (-not (Test-Path $l)) "快捷方式已删除：$l" }
Check (WaitFor { -not (Test-Path (Join-Path $svcDir 'meshnet.exe')) } 15) '服务目录中的程序已删除'
# 卸载程序退出后由 cmd 延迟几秒删除整个目录
Check (WaitFor { -not (Test-Path $dir) } 30) '程序目录已删除'
Check ($null -eq (StatusState)) '本地接口已停止'

Step '全部通过'
