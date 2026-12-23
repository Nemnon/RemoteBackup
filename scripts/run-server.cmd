@echo off
setlocal EnableExtensions
chcp 65001 >nul
rem ============================================================================
rem  Remote Backup — запуск сервера (в том числе из планировщика заданий Windows)
rem
rem  Скрипт кладётся рядом с remote-backup-server.exe (в dist\server или в
rem  папке развёрнутого сервера). Сервер работает в том же процессе, поэтому
rem  задача планировщика остаётся активной, пока сервер запущен, и её можно
rem  перезапускать при сбое («Перезапускать при сбое»).
rem
rem  По умолчанию все рабочие папки находятся рядом с исполняемым файлом:
rem    <папка сервера>\data\                каталог данных (база, архивы, загрузки)
rem    <папка сервера>\data\archives\       архивы
rem    <папка сервера>\data\uploads\        временные загрузки
rem    <папка сервера>\data\logs\server.log журнал сервера
rem    <папка сервера>\data\clients\       актуальные сборки клиентов для
rem                                         автообновления:
rem                                         <версия>\<os>-<arch>\remote-backup-client[.exe]
rem
rem  Необязательные переменные окружения (можно задать в системе или в задаче):
rem    RB_DATA_DIR        каталог данных (по умолчанию <папка сервера>\data)
rem    RB_WEB_LISTEN      адрес веб-интерфейса (по умолчанию :8080)
rem    RB_AGENT_LISTEN    адрес шлюза агентов (по умолчанию :9443)
rem    RB_POLL_INTERVAL   интервал опроса клиентов (по умолчанию 1s)
rem    RB_UPLOAD_CONCURRENCY  очередь загрузки: сколько архивов сервер принимает
rem                       одновременно, остальные ждут (по умолчанию 5)
rem    RB_LOG_LEVEL       уровень подробности журнала: debug, info, warn, error, off (по умолчанию info)
rem    RB_RUN_HISTORY_LIMIT  сколько последних завершённых запусков хранить для каждого задания (по умолчанию 100)
rem    RB_ADMIN_PASSWORD  пароль администратора (переопределяет ADMIN_PASSWORD ниже)
rem    RB_CLIENTS_DIR     каталог сборок клиентов для автообновления (по умолчанию <каталог данных>\clients)
rem
rem  Пример действия задачи планировщика:
rem    Программа или сценарий:  C:\RemoteBackup\Server\run-server.cmd
rem    Рабочая папка:           C:\RemoteBackup\Server
rem    Запускать с:             NT AUTHORITY\SYSTEM (или учётная запись с правами
rem                             записи в папку сервера)
rem ============================================================================

rem ---- пароль администратора -------------------------------------------------
rem Начальный пароль администратора задайте здесь или через RB_ADMIN_PASSWORD.
rem Пароль передаётся серверу как -admin-password и применяется, пока в базе ещё
rem нет пароля (первый запуск). Если не задан, сервер сгенерирует случайный пароль
rem и запишет его в <каталог данных>\ADMIN_PASSWORD.txt. После первого запуска
rem пароль хранится в базе; для его смены используйте set-server-password.cmd.
rem Пароль не должен содержать двойных кавычек.
set "ADMIN_PASSWORD="
if defined RB_ADMIN_PASSWORD set "ADMIN_PASSWORD=%RB_ADMIN_PASSWORD%"

set "SCRIPT_DIR=%~dp0"
set "SERVER_EXE=%SCRIPT_DIR%remote-backup-server.exe"
if not exist "%SERVER_EXE%" set "SERVER_EXE=%SCRIPT_DIR%..\dist\server\remote-backup-server.exe"
if not exist "%SERVER_EXE%" (
  echo ОШИБКА: не найден remote-backup-server.exe рядом со скриптом ^(%SCRIPT_DIR%^) или в ..\dist\server.
  exit /b 1
)

for %%I in ("%SERVER_EXE%") do set "EXE_DIR=%%~dpI"
for %%I in ("%SERVER_EXE%") do set "SERVER_EXE=%%~fI"
cd /d "%EXE_DIR%"

if not defined RB_DATA_DIR set "RB_DATA_DIR=%EXE_DIR%data"
if not defined RB_WEB_LISTEN set "RB_WEB_LISTEN=:8080"
if not defined RB_AGENT_LISTEN set "RB_AGENT_LISTEN=:9443"
if not defined RB_POLL_INTERVAL set "RB_POLL_INTERVAL=1s"
if not defined RB_UPLOAD_CONCURRENCY set "RB_UPLOAD_CONCURRENCY=5"
if not defined RB_LOG_LEVEL set "RB_LOG_LEVEL=info"
if not defined RB_RUN_HISTORY_LIMIT set "RB_RUN_HISTORY_LIMIT=100"

set "DATA_DIR=%RB_DATA_DIR%"
if not defined RB_CLIENTS_DIR set "RB_CLIENTS_DIR=%DATA_DIR%\clients"
set "LOG_DIR=%DATA_DIR%\logs"
set "LOG_FILE=%LOG_DIR%\server.log"
if not exist "%LOG_DIR%" mkdir "%LOG_DIR%" >nul 2>&1
if not exist "%LOG_DIR%" (
  echo ОШИБКА: не удалось создать каталог журнала "%LOG_DIR%".
  exit /b 1
)
if not exist "%RB_CLIENTS_DIR%" mkdir "%RB_CLIENTS_DIR%" >nul 2>&1

rem Ротация журнала при запуске: файл больше 10 МиБ переименовывается в server.log.1.
if exist "%LOG_FILE%" (
  for %%A in ("%LOG_FILE%") do if %%~zA GEQ 10485760 move /Y "%LOG_FILE%" "%LOG_FILE%.1" >nul 2>&1
)

set "ARGS=-listen %RB_WEB_LISTEN% -agent-listen %RB_AGENT_LISTEN% -data "%DATA_DIR%" -clients-dir "%RB_CLIENTS_DIR%" -poll-interval %RB_POLL_INTERVAL% -upload-concurrency %RB_UPLOAD_CONCURRENCY% -run-history-limit %RB_RUN_HISTORY_LIMIT% -log-level %RB_LOG_LEVEL%"
set "LOG_ARGS=%ARGS%"
if defined ADMIN_PASSWORD (
  set "ARGS=%ARGS% -admin-password "%ADMIN_PASSWORD%""
  set "LOG_ARGS=%LOG_ARGS% -admin-password "***""
)

echo [%DATE% %TIME%] запуск "%SERVER_EXE%" %LOG_ARGS% >> "%LOG_FILE%"
"%SERVER_EXE%" %ARGS% >> "%LOG_FILE%" 2>&1
set "RC=%ERRORLEVEL%"
echo [%DATE% %TIME%] сервер завершился с кодом %RC% >> "%LOG_FILE%"
exit /b %RC%
