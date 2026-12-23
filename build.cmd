@echo off
setlocal EnableExtensions EnableDelayedExpansion
chcp 65001 >nul
rem ============================================================================
rem  Remote Backup - сборка всех исполняемых файлов
rem
rem  Использование:  build.cmd [--skip-web]
rem
rem    --skip-web   не запускать npm / Vite; встроить существующий internal\webui\dist
rem
rem  Результаты:
rem    dist\server\remote-backup-server.exe   сервер (windows/amd64)
rem    dist\server\run-server.cmd             запуск сервера (в т. ч. из планировщика заданий)
rem    dist\server\set-server-password.cmd    установка/смена пароля администратора
rem    dist\client-windows-386\remote-backup-client.exe
rem                                           клиент Windows (windows/386, собирается
rem                                           обязательным Go 1.27.4)
rem    dist\client-linux-amd64\remote-backup-client
rem                                           клиент Linux (linux/amd64)
rem    dist\server\data\clients\<версия>\windows-386\remote-backup-client.exe
rem    dist\server\data\clients\<версия>\linux-amd64\remote-backup-client
rem                                           актуальные сборки клиентов для
rem                                           автоматического обновления сервером
rem    (сервер раздаёт их из <каталог данных>\clients; версия берётся из
rem     собранного клиента)
rem
rem  Необязательные переопределения через переменные окружения:
rem    RB_GO       go.exe для сервера и клиента Linux
rem                (по умолчанию: C:\Program Files\Go\bin\go.exe, затем go из PATH)
rem    RB_WIN_GO   инструментарий Go для 32-битного клиента Windows
rem                (по умолчанию: тот же go, что и для сервера; для Windows 7
rem                укажите путь к сборке Go с поддержкой Windows 7)
rem ============================================================================

cd /d "%~dp0"
set "ROOT=%CD%"
set "DIST=%ROOT%\dist"

set "SKIP_WEB=0"
if /I "%~1"=="--skip-web" set "SKIP_WEB=1"
if /I "%~1"=="--help" goto :usage
if /I "%~1"=="-h" goto :usage

rem ---- инструментарии Go -----------------------------------------------------
set "GO_HOST=%RB_GO%"
if not defined GO_HOST goto :pick_host_go
goto :have_host_go
:pick_host_go
set "GO_HOST=go"
if exist "C:\Program Files\Go\bin\go.exe" set "GO_HOST=C:\Program Files\Go\bin\go.exe"
:have_host_go

set "GO_WIN386=%RB_WIN_GO%"
if not defined GO_WIN386 set "GO_WIN386=%GO_HOST%"

echo === Сборка Remote Backup ===
echo Go хоста:         %GO_HOST%
echo Go Windows 386:   %GO_WIN386%
echo.

if not exist "%GO_WIN386%" goto :no_win_go

rem ---- 1. веб-интерфейс ------------------------------------------------------
if "%SKIP_WEB%"=="1" goto :skip_web
echo [1/5] Сборка веб-интерфейса Vue 3...
where npm >nul 2>nul
if errorlevel 1 goto :no_npm
pushd "%ROOT%\web"
if not exist "node_modules" (
  echo       npm install...
  call npm install --no-audit --no-fund
  if errorlevel 1 goto :web_install_failed
)
call npm run build
if errorlevel 1 goto :web_build_failed
popd
goto :build_server

:skip_web
echo [1/5] Веб-интерфейс: пропущено (--skip-web), используется существующий internal\webui\dist
if not exist "%ROOT%\internal\webui\dist\index.html" goto :no_dist
goto :build_server

:build_server
echo.
echo [2/5] Сборка сервера (windows/amd64)...
if not exist "%DIST%\server" mkdir "%DIST%\server"
set "GOTOOLCHAIN=local"
set "CGO_ENABLED=0"
set "GOOS=windows"
set "GOARCH=amd64"
"%GO_HOST%" build -trimpath -ldflags "-s -w" -o "%DIST%\server\remote-backup-server.exe" .\cmd\server
if errorlevel 1 goto :server_failed
copy /Y "%ROOT%\scripts\run-server.cmd" "%DIST%\server\run-server.cmd" >nul
if errorlevel 1 goto :run_server_copy_failed
copy /Y "%ROOT%\scripts\set-server-password.cmd" "%DIST%\server\set-server-password.cmd" >nul
if errorlevel 1 goto :run_server_copy_failed

rem ---- 3. 32-битный клиент Windows -------------------------------------------
echo.
echo [3/5] Сборка клиента Windows (windows/386, Go 1.27.4)...
if not exist "%DIST%\client-windows-386" mkdir "%DIST%\client-windows-386"
set "GOTOOLCHAIN=local"
set "CGO_ENABLED=0"
set "GOOS=windows"
set "GOARCH=386"
"%GO_WIN386%" version
if errorlevel 1 goto :win_go_failed
"%GO_WIN386%" build -trimpath -ldflags "-s -w" -o "%DIST%\client-windows-386\remote-backup-client.exe" .\cmd\client
if errorlevel 1 goto :win_client_failed

rem ---- 4. клиент Linux -------------------------------------------------------
echo.
echo [4/5] Сборка клиента Linux (linux/amd64)...
if not exist "%DIST%\client-linux-amd64" mkdir "%DIST%\client-linux-amd64"
set "GOTOOLCHAIN=local"
set "CGO_ENABLED=0"
set "GOOS=linux"
set "GOARCH=amd64"
"%GO_HOST%" build -trimpath -ldflags "-s -w" -o "%DIST%\client-linux-amd64\remote-backup-client" .\cmd\client
if errorlevel 1 goto :linux_client_failed

rem ---- 5. сборки клиентов для автообновления ---------------------------------
echo.
echo [5/5] Раскладка сборок клиентов для автообновления...
set "CLIENT_VERSION="
for /F "tokens=2" %%V in ('"%DIST%\client-windows-386\remote-backup-client.exe" -version') do set "CLIENT_VERSION=%%V"
if not defined CLIENT_VERSION (
  echo ОШИБКА: не удалось определить версию собранного клиента
  exit /b 1
)
set "CLIENTS_DIR=%DIST%\server\data\clients"
set "WIN_RELEASE_DIR=%CLIENTS_DIR%\%CLIENT_VERSION%\windows-386"
set "LINUX_RELEASE_DIR=%CLIENTS_DIR%\%CLIENT_VERSION%\linux-amd64"
if not exist "%WIN_RELEASE_DIR%" mkdir "%WIN_RELEASE_DIR%"
if not exist "%LINUX_RELEASE_DIR%" mkdir "%LINUX_RELEASE_DIR%"
copy /Y "%DIST%\client-windows-386\remote-backup-client.exe" "%WIN_RELEASE_DIR%\remote-backup-client.exe" >nul
if errorlevel 1 goto :clients_copy_failed
copy /Y "%DIST%\client-linux-amd64\remote-backup-client" "%LINUX_RELEASE_DIR%\remote-backup-client" >nul
if errorlevel 1 goto :clients_copy_failed

echo.
echo === Сборка завершена (версия клиента %CLIENT_VERSION%) ===
for %%F in (
  "%DIST%\server\remote-backup-server.exe"
  "%DIST%\server\run-server.cmd"
  "%DIST%\server\set-server-password.cmd"
  "%DIST%\client-windows-386\remote-backup-client.exe"
  "%DIST%\client-linux-amd64\remote-backup-client"
  "%WIN_RELEASE_DIR%\remote-backup-client.exe"
  "%LINUX_RELEASE_DIR%\remote-backup-client"
) do echo   %%~fF  ^(%%~zF байт^)
echo.
echo Развёртывание:
echo   сервер:          скопируйте dist\server на хост сервера (run-server.cmd, set-server-password.cmd, data\clients\ — рядом с exe)
echo   клиент Windows:  dist\client-windows-386\remote-backup-client.exe
echo   клиент Linux:    dist\client-linux-amd64\remote-backup-client
echo   автообновление:  новые сборки кладите в data\clients\^<версия^>\^<os^>-\^<arch^>\ на сервере
exit /b 0

rem ---- ошибки / справка ------------------------------------------------------
:usage
echo Использование: build.cmd [--skip-web]
echo   --skip-web   не пересобирать веб-интерфейс Vue
exit /b 0

:no_win_go
echo ОШИБКА: не найден инструментарий Go для Windows 386: "%GO_WIN386%"
echo Задайте RB_WIN_GO - путь к go.exe для сборки 32-битного клиента Windows.
exit /b 1

:no_npm
echo ОШИБКА: npm не найден в PATH. Установите Node.js или выполните: build.cmd --skip-web
exit /b 1

:no_dist
echo ОШИБКА: отсутствует internal\webui\dist\index.html; запустите build.cmd без --skip-web.
exit /b 1

:web_install_failed
popd
echo ОШИБКА: не удалось выполнить npm install в web\
exit /b 1

:web_build_failed
popd
echo ОШИБКА: не удалось собрать веб-интерфейс
exit /b 1

:server_failed
echo ОШИБКА: не удалось собрать сервер
exit /b 1

:run_server_copy_failed
echo ОШИБКА: не удалось скопировать run-server.cmd или set-server-password.cmd рядом с исполняемым файлом сервера
exit /b 1

:win_go_failed
echo ОШИБКА: не удалось запустить инструментарий Go для Windows 386: "%GO_WIN386%"
exit /b 1

:win_client_failed
echo ОШИБКА: не удалось собрать клиент Windows 386
exit /b 1

:linux_client_failed
echo ОШИБКА: не удалось собрать клиент Linux
exit /b 1

:clients_copy_failed
echo ОШИБКА: не удалось разложить сборки клиентов в "%CLIENTS_DIR%"
exit /b 1
