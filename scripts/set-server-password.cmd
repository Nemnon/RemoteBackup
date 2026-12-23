@echo off
setlocal EnableExtensions
chcp 65001 >nul
rem ============================================================================
rem  Remote Backup — установка (смена) пароля администратора
rem
rem  Использование:
rem    set-server-password.cmd <новый_пароль>
rem    set-server-password.cmd            (пароль запрашивается в консоли)
rem
rem  Каталог данных по умолчанию — <папка remote-backup-server.exe>\data.
rem  Переопределяется переменной окружения RB_DATA_DIR.
rem  Пароль можно менять и при запущенном сервере: он читается из базы данных
rem  при каждой проверке входа в веб-интерфейс.
rem ============================================================================

set "SCRIPT_DIR=%~dp0"
set "SERVER_EXE=%SCRIPT_DIR%remote-backup-server.exe"
if not exist "%SERVER_EXE%" set "SERVER_EXE=%SCRIPT_DIR%..\dist\server\remote-backup-server.exe"
if not exist "%SERVER_EXE%" (
  echo ОШИБКА: не найден remote-backup-server.exe рядом со скриптом ^(%SCRIPT_DIR%^) или в ..\dist\server.
  exit /b 1
)

for %%I in ("%SERVER_EXE%") do set "EXE_DIR=%%~dpI"
for %%I in ("%SERVER_EXE%") do set "SERVER_EXE=%%~fI"
if not defined RB_DATA_DIR set "RB_DATA_DIR=%EXE_DIR%data"

set "NEW_PASSWORD=%~1"
if not defined NEW_PASSWORD set /p "NEW_PASSWORD=Новый пароль администратора: "
if not defined NEW_PASSWORD (
  echo ОШИБКА: пароль не задан.
  exit /b 1
)

"%SERVER_EXE%" -data "%RB_DATA_DIR%" -set-password "%NEW_PASSWORD%"
exit /b %ERRORLEVEL%
