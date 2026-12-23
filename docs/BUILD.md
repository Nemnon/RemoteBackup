# Сборка и тесты

## 1. Требования

- Go 1.27.4 (`GOTOOLCHAIN=local`), модули в `GOMODCACHE`.
- Для 32-битного клиента Windows — тулчейн Go 1.27.4; для запуска клиента на
  Windows 7 укажите сборку Go с поддержкой Windows 7 в `RB_WIN_GO`
  (по умолчанию используется тот же `go`, что и для сервера).
- Для сервера и Linux-клиента — `go` из `PATH` или `C:\Program Files\Go\bin\go.exe`
  (переопределяется `RB_GO`).
- Node.js/npm — для сборки веб-интерфейса (`web/`) и интерфейса настольного
  приложения (`desktop/frontend`).

## 2. `build.cmd`

```cmd
build.cmd              rem веб-интерфейс + сервер + клиенты + раскладка автообновления
build.cmd --skip-web   rem использовать существующий internal\webui\dist
```

Шаги:

1. `npm install` (если нет `web\node_modules`) и `npm run build` в `web/` — сборка
   складывается в `internal/webui/dist`.
2. Сервер: `GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build` →
   `dist\server\remote-backup-server.exe`; рядом копируются `scripts\run-server.cmd`,
   `scripts\set-server-password.cmd`.
3. Клиент Windows: `GOOS=windows GOARCH=386 CGO_ENABLED=0` тулчейном Go 1.27.4 →
   `dist\client-windows-386\remote-backup-client.exe`.
4. Клиент Linux: `GOOS=linux GOARCH=amd64 CGO_ENABLED=0` →
   `dist\client-linux-amd64\remote-backup-client`.
5. Раскладка для автообновления: версия берётся из `remote-backup-client.exe -version`
   (сейчас `3.0.1`), сборки копируются в
   `dist\server\data\clients\<версия>\windows-386\` и `...\linux-amd64\` (на сервере —
   `<data>\clients\<версия>\...`).

## 2.1 Настольное приложение (Windows 10/11)

```cmd
build-desktop.cmd              rem интерфейс Vue 3 + Wails 3 → dist\desktop\remote-backup-desktop.exe
build-desktop.cmd --skip-web   rem использовать существующий cmd\desktop\assets
```

Шаги:

1. `npm install` (если нет `desktop\frontend\node_modules`) и `npm run build` в
   `desktop/frontend` — сборка складывается в `cmd\desktop\assets`.
2. Приложение: `GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -tags production
   -ldflags "-s -w -H=windowsgui"` → `dist\desktop\remote-backup-desktop.exe`. Тег
   `production` нужен, чтобы отключить отладочный режим Wails (меню WebView2 по
   правой кнопке и инструменты разработчика).

Стили интерфейса основаны на теме Nozdor UI: `tokens.css` и `base.css` скопированы в
`desktop/frontend/src/style`, компоненты используют переменные `--nz-*`.

Иконка приложения взята из `web/index.html` (favicon): `cmd\desktop\icon.png` встроена в окно
(`Icon` в `main.go`), `cmd\desktop\icon.ico` и `rsrc_windows_amd64.syso` (собран из
`rsrc_windows_amd64.rc` через `windres`) задают значок exe.

Интерфейс вызывает Go-методы через bindings из `desktop/frontend/bindings` (пакет
`remotebackup/cmd/desktop`). После изменения публичных методов `App` обновите bindings:

```cmd
wails3 generate bindings -names -d desktop/frontend/bindings ./cmd/desktop
```

## 3. Ручная сборка

```powershell
cd web; npm install; npm run build; cd ..

$env:GOTOOLCHAIN='local'; $env:CGO_ENABLED='0'
$env:GOOS='windows'; $env:GOARCH='amd64'
go build -trimpath -ldflags '-s -w' -o dist\server\remote-backup-server.exe .\cmd\server

$env:GOOS='windows'; $env:GOARCH='386'
go build -trimpath -ldflags '-s -w' -o dist\client-windows-386\remote-backup-client.exe .\cmd\client

$env:GOOS='linux'; $env:GOARCH='amd64'
go build -trimpath -ldflags '-s -w' -o dist\client-linux-amd64\remote-backup-client .\cmd\client
```

Веб-интерфейс встроен в сервер через `internal/webui/embed.go`; после правок `web/src`
обязательно пересоберите `internal/webui/dist`.

## 4. Тесты

```cmd
go vet ./...
go test ./... -count=1
go test ./internal/archive ./internal/client -count=1
go test ./internal/server -count=1
go test ./internal/e2e -count=1
```

- `internal/archive` — формат архива (round-trip, независимое извлечение при повреждении
  соседней записи, пропуск нечитаемых файлов, отказы при неверной версии/обрезке/
  повреждённом индексе, пресеты).
- `cmd/desktop` — создание архива из папки, просмотр и извлечение, проверка ошибок.
- `internal/client` — сканирование, архивация с кириллицей, загрузка и докачка,
  восстановление файлов и папок, самообновление, временные каталоги.
- `internal/server` — загрузка и публикация архивов `.rbz`, проверка манифеста/индекса,
  ротация, индекс/поиск/дерево, скачивание и восстановление, планировщик, окно выходных
  и пропуск офлайн-клиента.
- `internal/e2e` — сквозные сценарии сервер + клиент, включая пресеты и восстановление
  файлов и папок.

32-битная проверка серверной логики (смещения, чанки) может выполняться отдельно:

```cmd
$env:GOOS='windows'; $env:GOARCH='386'
go test ./internal/server ./internal/transfer -count=1
```

## 5. Smoke-тест собранных бинарников

`scripts\smoke-windows.ps1` запускает `dist\server\remote-backup-server.exe` и
`dist\client-windows-386\remote-backup-client.exe` на loopback-портах: авторегистрация,
полный/diff/пустой запуски, скачивание, ротация, перезапуск клиента и сервера.
Перед запуском выполните `build.cmd` и убедитесь, что на машине не запущен другой
экземпляр клиента (глобальная блокировка `remote-backup-client`).

```powershell
powershell -ExecutionPolicy Bypass -File scripts\smoke-windows.ps1
```

## 6. Формат архивов

Архивы `.rbz` создаются и читаются только Go-кодом (`github.com/klauspost/compress/zstd`,
`compress/gzip`). Внешние архиваторы не требуются и не используются. Устройство
контейнера и алгоритм построения архива — в [docs/ARCHIVE.md](ARCHIVE.md).
