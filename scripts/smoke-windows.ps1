param(
  [string]$WorkDir = (Join-Path $env:TEMP 'rb-smoke2'),
  [int]$WebPort = 18080,
  [int]$AgentPort = 19443
)

# Сквозная дымовая проверка собранных исполняемых файлов (dist\server,
# dist\client-windows-386). Сначала выполните build.cmd.
# Требуется Windows PowerShell 5.1+ или PowerShell 7.
$ErrorActionPreference = 'Stop'
$repo = Split-Path -Parent $PSScriptRoot
$root = $WorkDir
$base = "http://127.0.0.1:$WebPort"
$agent = "127.0.0.1:$AgentPort"
$srcSlash = (("$root\src") -replace '\\', '/')
$serverExe = Join-Path $repo 'dist\server\remote-backup-server.exe'
$clientExe = Join-Path $repo 'dist\client-windows-386\remote-backup-client.exe'
foreach ($exe in @($serverExe, $clientExe)) {
  if (-not (Test-Path $exe)) { throw "отсутствует $exe; сначала выполните build.cmd" }
}

if (Test-Path $root) { Remove-Item -Recurse -Force $root }
New-Item -ItemType Directory -Force -Path "$root\src\sub", "$root\data", "$root\client" | Out-Null
Set-Content -Path "$root\src\hello.txt" -Value 'hello remote backup v1' -Encoding UTF8 -NoNewline
Set-Content -Path "$root\src\sub\deep.txt" -Value 'deep file contents' -Encoding UTF8 -NoNewline
Set-Content -Path "$root\src\sub\extra.txt" -Value 'extra file in sub' -Encoding UTF8 -NoNewline

$srv = Start-Process -FilePath $serverExe -ArgumentList @('-listen', "127.0.0.1:$WebPort", '-agent-listen', $agent, '-data', "$root\data", '-admin-password', 'smoke-pass-123', '-poll-interval', '300ms') -RedirectStandardOutput "$root\server-out.log" -RedirectStandardError "$root\server-err.log" -WindowStyle Hidden -PassThru
$serverArgs = @('-listen', "127.0.0.1:$WebPort", '-agent-listen', $agent, '-data', "$root\data", '-admin-password', 'smoke-pass-123', '-poll-interval', '300ms')
Set-Content -Path "$root\server.pid" -Value $srv.Id
$deadline = (Get-Date).AddSeconds(40)
$ready = $false
while (-not $ready -and (Get-Date) -lt $deadline) {
  Start-Sleep -Milliseconds 300
  try {
    $me = Invoke-RestMethod -Uri "$base/api/me" -TimeoutSec 2
    if ($null -ne $me) { $ready = $true }
  } catch {}
}
if (-not $ready) { Stop-Process -Id $srv.Id -Force -ErrorAction SilentlyContinue; throw 'сервер не запустился вовремя' }

function Start-Client {
  $env:RB_CLIENT_WORKDIR = "$root\client"
  $env:RB_CLIENT_ROOTS = $srcSlash
  # Единственный обязательный параметр развёртывания: -server.
  $p = Start-Process -FilePath $clientExe -ArgumentList @('-server', $agent) -RedirectStandardOutput "$root\client-out.log" -RedirectStandardError "$root\client-err.log" -WindowStyle Hidden -PassThru
  Set-Content -Path "$root\client.pid" -Value $p.Id
  return $p
}
function Stop-Client {
  $p = Join-Path $root 'client.pid'
  if (Test-Path $p) {
    $id = [int](Get-Content $p)
    try { Stop-Process -Id $id -Force -ErrorAction Stop } catch {}
    Start-Sleep -Milliseconds 600
  }
}
function Stop-Server {
  $p = Join-Path $root 'server.pid'
  if (Test-Path $p) {
    $id = [int](Get-Content $p)
    try { Stop-Process -Id $id -Force -ErrorAction Stop } catch {}
  }
}

$sess = New-Object Microsoft.PowerShell.Commands.WebRequestSession
$H = @{ 'X-Requested-With' = 'remotebackup' }
function Post($url, $obj) {
  $json = if ($null -eq $obj) { '{}' } else { $obj | ConvertTo-Json -Depth 8 }
  Invoke-RestMethod -Method Post -Uri ($base + $url) -Body $json -ContentType 'application/json' -Headers $H -WebSession $sess
}
function GetApi($url) { Invoke-RestMethod -Uri ($base + $url) -WebSession $sess }
function Fail($msg) { throw "СБОЙ ПРОВЕРКИ: $msg" }

try {
  Post '/api/login' @{ password = 'smoke-pass-123' } | Out-Null
  $cl = Start-Client
  $deadline = (Get-Date).AddSeconds(25)
  $c = $null
  while ((Get-Date) -lt $deadline) {
    Start-Sleep -Milliseconds 400
    try {
      $ov = GetApi '/api/overview'
      $c = $ov.clients | Where-Object { $_.online } | Select-Object -First 1
      if ($c) { break }
    } catch {}
  }
  if (-not $c) { Fail 'клиент не появился в сети' }
  $cid = $c.id
  Write-Host "1. клиент зарегистрирован автоматически: id=$cid name=$($c.name) os=$($c.os)/$($c.arch) roots=$($c.roots[0].path)"
  $cfg = Get-Content "$root\client\config.json" -Raw | ConvertFrom-Json
  if ($cfg.client_id -ne $cid) { Fail "сохранённый в config.json id $($cfg.client_id) != $cid" }
  Write-Host "   config.json сохранён: client_id=$($cfg.client_id)"

  $job = (Post "/api/clients/$cid/jobs" @{
      name = 'Тестовое задание'; folders = @($srcSlash); schedule = '0 2 * * *';
      preset = 'fast'; max_full = 1; max_diff = 2
    }).job
  $jid = $job.id

  function TriggerAndWait($label) {
    $created = Post "/api/jobs/$jid/run" $null
    $runId = $created.run.id
    $deadline = (Get-Date).AddSeconds(90)
    while ((Get-Date) -lt $deadline) {
      $runs = (GetApi "/api/clients/$cid/runs").runs
      $r = $runs | Where-Object { $_.id -eq $runId } | Select-Object -First 1
      if ($r -and $r.status -in @('published', 'failed', 'empty')) {
        Write-Host ("   запуск '{0}': status={1} type={2} phase={3} err={4}" -f $label, $r.status, $r.type, $r.phase, $r.error)
        return $r
      }
      Start-Sleep -Milliseconds 250
    }
    Fail "истекло время ожидания запуска $label"
  }
  function Versions($key) { (GetApi ("/api/clients/$cid/versions?path_key=" + [uri]::EscapeDataString($key))).versions }
  function Download($vid, $name) {
    $out = Join-Path $root $name
    Invoke-WebRequest -Uri ($base + "/api/clients/$cid/versions/$vid/download") -WebSession $sess -OutFile $out
    return (Get-Content $out -Raw)
  }

  $r1 = TriggerAndWait 'первый полный'
  if ($r1.status -ne 'published' -or $r1.type -ne 'full') { Fail 'ожидался опубликованный полный архив' }

  $tree = GetApi "/api/clients/$cid/tree"
  $dnode = $tree.nodes | Where-Object { $_.is_dir } | Select-Object -First 1
  if (-not $dnode) { Fail 'в дереве нет корневого каталога' }
  Write-Host "2. корень дерева: $($dnode.key)"
  $cur = $dnode.key
  $foundSub = $false
  for ($i = 0; $i -lt 8; $i++) {
    $lvl = (GetApi ("/api/clients/$cid/tree?parent=" + [uri]::EscapeDataString($cur))).nodes
    $sub = $lvl | Where-Object { $_.is_dir -and $_.name -eq 'sub' } | Select-Object -First 1
    if ($sub) { Write-Host "   ленивое дерево нашло каталог: $($sub.path)"; $cur = $sub.key; $foundSub = $true; break }
    $next = $lvl | Where-Object { $_.is_dir } | Select-Object -First 1
    if (-not $next) { break }
    $cur = $next.key
  }
  if (-not $foundSub) { Fail 'каталог sub не найден в ленивом дереве' }
  $subNodes = (GetApi ("/api/clients/$cid/tree?parent=" + [uri]::EscapeDataString($cur))).nodes
  Write-Host "   содержимое sub: $(($subNodes | ForEach-Object { $_.name }) -join ', ')"

  $sh = GetApi ("/api/clients/$cid/search?q=" + [uri]::EscapeDataString('hello.txt'))
  if ($sh.results.Count -ne 1) { Fail 'поиск hello.txt' }
  $helloKey = $sh.results[0].key
  $hv = Versions $helloKey
  $txt = Download $hv[0].version_id 'dl-hello-v1.txt'
  if ($txt -ne 'hello remote backup v1') { Fail "несовпадение содержимого при скачивании: $txt" }
  Write-Host "3. скачивание v1 успешно: '$txt'"

  # diff 1: изменение + добавление
  Set-Content -Path "$root\src\hello.txt" -Value 'hello remote backup v2 changed' -Encoding UTF8 -NoNewline
  Set-Content -Path "$root\src\new.txt" -Value 'brand new file' -Encoding UTF8 -NoNewline
  $r2 = TriggerAndWait 'diff 1'
  if ($r2.status -ne 'published' -or $r2.type -ne 'diff') { Fail 'ожидался опубликованный diff 1' }
  $hv = Versions $helloKey
  if ($hv.Count -ne 2) { Fail "ожидалось 2 версии hello.txt, получено $($hv.Count)" }
  $t2 = Download $hv[0].version_id 'dl-hello-v2.txt'
  $t1 = Download $hv[1].version_id 'dl-hello-v1b.txt'
  if ($t2 -ne 'hello remote backup v2 changed' -or $t1 -ne 'hello remote backup v1') { Fail 'несовпадение содержимого версий' }
  Write-Host "4. diff 1 успешно: версии hello=$(($hv | ForEach-Object { $_.archive_type }) -join ',') скачивание проверено"

  # пустой запуск: изменений нет (не должен расходовать MaxDiff или запускать ротацию)
  $r3 = TriggerAndWait 'без изменений'
  if ($r3.status -ne 'empty') { Fail "ожидался пустой запуск, получено $($r3.status)" }
  $jv3 = GetApi "/api/jobs/$jid"
  if ($jv3.job.archives.Count -ne 2) { Fail "пустой запуск изменил число архивов на $($jv3.job.archives.Count)" }
  Write-Host "5. пустой запуск успешно: архив не добавлен, архивов=$($jv3.job.archives.Count)"

  # diff 2: удаление файла (в sub) вместе с другим изменением
  Remove-Item "$root\src\sub\deep.txt"
  Set-Content -Path "$root\src\sub\extra.txt" -Value 'extra changed' -Encoding UTF8 -NoNewline
  $r4 = TriggerAndWait 'diff 2 (удаление + изменение)'
  if ($r4.status -ne 'published' -or $r4.type -ne 'diff') { Fail 'ожидался опубликованный diff 2' }
  $sd = GetApi ("/api/clients/$cid/search?q=" + [uri]::EscapeDataString('deep'))
  if ($sd.results.Count -lt 1) { Fail 'удалённый файл отсутствует в индексе до ротации' }
  $dv = Versions $sd.results[0].key
  $dt = Download $dv[0].version_id 'dl-deep.txt'
  if ($dt -ne 'deep file contents') { Fail "несовпадение содержимого удалённого файла: $dt" }
  Write-Host "6. удалённый файл по-прежнему находится и скачивается: $($sd.results[0].path) версий=$($dv.Count)"

  # MaxDiff=2 исчерпан -> следующее изменение должно стать новым полным архивом с ротацией старой группы
  Set-Content -Path "$root\src\hello.txt" -Value 'hello remote backup v3 before restart' -Encoding UTF8 -NoNewline
  $r5 = TriggerAndWait 'после MaxDiff (новый полный)'
  if ($r5.status -ne 'published' -or $r5.type -ne 'full') { Fail "ожидался новый полный архив, получено $($r5.status)/$($r5.type)" }
  $sd2 = GetApi ("/api/clients/$cid/search?q=" + [uri]::EscapeDataString('deep'))
  if ($sd2.results.Count -ne 0) { Fail 'файлы старой группы остались в индексе после ротации' }
  $jv = GetApi "/api/jobs/$jid"
  $arcsOnDisk = @(Get-ChildItem -Recurse -File "$root\data\archives" -Filter '*.rbz' -ErrorAction SilentlyContinue)
  Write-Host "6. ротация: активных архивов=$($jv.job.archives.Count) (типы=$(($jv.job.archives | ForEach-Object { $_.type }) -join ',')) файлов rbz на диске=$($arcsOnDisk.Count) результатов поиска deep=$($sd2.results.Count)"
  if ($jv.job.archives.Count -ne 1 -or $arcsOnDisk.Count -ne 1) { Fail 'ротация не удалила старую группу с диска/из индекса' }

  # перезапуск клиента с тем же единственным параметром -server; ID должен взяться из сохранённого config.json
  Stop-Client
  Start-Sleep -Milliseconds 700
  $cl = Start-Client
  $deadline = (Get-Date).AddSeconds(20)
  do {
    Start-Sleep -Milliseconds 400
    $ov = GetApi '/api/overview'
    $c2 = $ov.clients | Where-Object { $_.id -eq $cid }
  } while (-not $c2.online -and (Get-Date) -lt $deadline)
  if (-not $c2.online) { Fail 'клиент не переподключился после перезапуска' }
  $clientsAfter = (GetApi '/api/overview').clients.Count
  $cfg2 = Get-Content "$root\client\config.json" -Raw | ConvertFrom-Json
  if ($cfg2.client_id -ne $cid -or $clientsAfter -ne 1) { Fail "перезапуск: id в config=$($cfg2.client_id) клиентов=$clientsAfter" }
  Write-Host "7. клиент перезапущен только с -server: прежний id=$($cfg2.client_id), в сети, записей клиентов=$clientsAfter"

  # diff относительно нового полного после перезапуска (снимок должен сохраниться в рабочем каталоге)
  Set-Content -Path "$root\src\hello.txt" -Value 'hello remote backup v3 after restart' -Encoding UTF8 -NoNewline
  $r6 = TriggerAndWait 'diff после перезапуска клиента'
  if ($r6.status -ne 'published' -or $r6.type -ne 'diff') { Fail "ожидался diff после перезапуска, получено $($r6.status)/$($r6.type)" }
  $hv = Versions $helloKey
  $t3 = Download $hv[0].version_id 'dl-hello-v3.txt'
  if ($t3 -ne 'hello remote backup v3 after restart') { Fail "несовпадение содержимого diff после перезапуска: $t3" }
  Write-Host "8. diff после перезапуска успешно: версий hello теперь $($hv.Count), последняя='$t3'"

  # перезапуск сервера; клиент должен переподключиться сам и продолжить работу
  Stop-Server
  Start-Sleep -Milliseconds 700
  $srv = Start-Process -FilePath $serverExe -ArgumentList $serverArgs -RedirectStandardOutput "$root\server-out2.log" -RedirectStandardError "$root\server-err2.log" -WindowStyle Hidden -PassThru
  Set-Content -Path "$root\server.pid" -Value $srv.Id
  $deadline = (Get-Date).AddSeconds(30)
  $c3 = $null
  while ((Get-Date) -lt $deadline) {
    Start-Sleep -Milliseconds 400
    try {
      $sess = New-Object Microsoft.PowerShell.Commands.WebRequestSession
      Post '/api/login' @{ password = 'smoke-pass-123' } | Out-Null
      $c3 = (GetApi '/api/overview').clients | Where-Object { $_.id -eq $cid }
      if ($c3 -and $c3.online) { break }
    } catch {}
  }
  if (-not $c3 -or -not $c3.online) { Fail 'клиент не переподключился после перезапуска сервера' }
  Write-Host "9. сервер перезапущен: клиент переподключился автоматически, online=$($c3.online)"
  Write-Host 'ПРОВЕРКА ПРОЙДЕНА (SMOKE OK)'
}
finally {
  Stop-Client
  Stop-Server
}
