@echo off
setlocal EnableExtensions EnableDelayedExpansion
chcp 65001 >nul
rem ============================================================================
rem  Remote Backup Desktop - сборка настольного приложения (Wails 3 + Vue 3)
rem
rem  Использование:  build-desktop.cmd [--skip-web]
rem
rem    --skip-web   не запускать npm / Vite; встроить существующий
rem                 cmd\desktop\assets
rem
rem  Результат: dist\desktop\remote-backup-desktop.exe (windows/amd64)
rem
rem  Требования: Go (windows/amd64), Node.js/npm (при первой сборке),
rem              Microsoft Edge WebView2 Runtime (есть в Windows 10/11).
rem ============================================================================

cd /d "%~dp0"
set "ROOT=%CD%"
set "DIST=%ROOT%\dist"
set "FRONTEND=%ROOT%\desktop\frontend"
set "ASSETS=%ROOT%\cmd\desktop\assets"
set "GO_HOST=go"
if exist "C:\Program Files\Go\bin\go.exe" set "GO_HOST=C:\Program Files\Go\bin\go.exe"
if defined RB_GO set "GO_HOST=%RB_GO%"

set "SKIP_WEB=0"
if /I "%~1"=="--skip-web" set "SKIP_WEB=1"
if /I "%~1"=="--help" goto :usage
if /I "%~1"=="-h" goto :usage

echo === Сборка Remote Backup Desktop ===
if "%SKIP_WEB%"=="1" goto :skip_web
echo [1/2] Сборка интерфейса Vue 3...
where npm >nul 2>nul
if errorlevel 1 goto :no_npm
pushd "%FRONTEND%"
if not exist "node_modules" (
  echo       npm install...
  call npm install --no-audit --no-fund
  if errorlevel 1 goto :web_failed
)
call npm run build
if errorlevel 1 goto :web_failed
popd
goto :build_go

:skip_web
echo [1/2] Интерфейс: пропущено (--skip-web), используется cmd\desktop\assets
if not exist "%ASSETS%\index.html" goto :no_assets

:build_go
echo.
echo [2/2] Сборка приложения (windows/amd64)...
if not exist "%DIST%\desktop" mkdir "%DIST%\desktop"
set "GOTOOLCHAIN=local"
set "CGO_ENABLED=0"
set "GOOS=windows"
set "GOARCH=amd64"
"%GO_HOST%" build -trimpath -tags production -ldflags "-s -w -H=windowsgui" -o "%DIST%\desktop\remote-backup-desktop.exe" .\cmd\desktop
if errorlevel 1 goto :go_failed

echo.
echo === Сборка завершена ===
for %%F in ("%DIST%\desktop\remote-backup-desktop.exe") do echo   %%~fF  ^(%%~zF байт^)
exit /b 0

:usage
echo Использование: build-desktop.cmd [--skip-web]
echo   --skip-web   не пересобирать веб-интерфейс Vue
exit /b 0

:no_npm
echo ОШИБКА: npm не найден в PATH. Установите Node.js или выполните: build-desktop.cmd --skip-web
exit /b 1

:no_assets
echo ОШИБКА: отсутствует cmd\desktop\assets\index.html; запустите build-desktop.cmd без --skip-web.
exit /b 1

:web_failed
popd
echo ОШИБКА: не удалось собрать интерфейс настольного приложения
exit /b 1

:go_failed
echo ОШИБКА: не удалось собрать настольное приложение
exit /b 1
