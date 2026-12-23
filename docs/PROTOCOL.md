# Протокол Remote Backup 3

## 1. Управляющий канал

Одно TCP-соединение, инициируемое клиентом (по умолчанию порт `9443`). Сообщения —
JSON-объекты, разделённые переводом строки.

1. Клиент сразу после подключения отправляет ровно одно сообщение `hello`.
2. Сервер отвечает `hello_ack` с назначенным `client_id` (и, при необходимости,
   `poll_interval_ms`, `server_time`, `temp_dir`).
3. Далее только сервер отправляет `request` (`type`, `id`, `method`, `params`), клиент
   отвечает `response` (`type`, `id`, `result` или `error`).

Клиент не отправляет запросов и событий по своей инициативе. Состояние возвращается
только в ответ на запрос `status`.

### `hello` (клиент → сервер)

```json
{
  "type": "hello",
  "client_id": "c-...",          // необязательная подсказка (сохранённый ID)
  "version": "3.0.1",
  "os": "windows",
  "arch": "386",
  "hostname": "PC-01",
  "roots": [{"path": "C:/", "label": "C:/"}]
}
```

Если `client_id` пуст или неизвестен, сервер регистрирует нового клиента и назначает ID.

### `hello_ack` (сервер → клиент)

```json
{
  "type": "hello_ack",
  "ok": true,
  "client_id": "c-...",
  "poll_interval_ms": 1000,
  "server_time": 1700000000000,
  "temp_dir": ""
}
```

### Методы (все — сервер → клиент)

| Метод | Параметры | Результат |
|---|---|---|
| `status` | нет | `StatusResult`: текущий `run` (если есть), `update`, `now` |
| `start_run` | `StartRunParams` | `StartRunResult`: `accepted`, `known`, `phase` |
| `upload` | `UploadParams`: `run_id`, `upload_id`, `offset`, `chunk_bytes` | `UploadAck`: `accepted`, `phase` |
| `ack_run` | `AckRunParams`: `run_id`, `reason` (`published`, `empty`, `failed`, `already_published`) | `{}` |
| `cancel_run` | `CancelRunParams`: `run_id` | `CancelRunResult`: `accepted`, `phase` |
| `update_client` | `UpdateClientParams`: `version`, `url`, `sha256`, `size` | `UpdateClientResult` |
| `fs_list` | `FSListParams`: `path` (в пределах разрешённых корней) | `FSListResult`: `path`, `entries[]` |
| `set_config` | `SetConfigParams`: `temp_dir` | `SetConfigResult` |
| `restore_file` | `RestoreFileParams` | `RestoreFileResult` |
| `restore_folder` | `RestoreFolderParams` | `RestoreFolderResult` |

`StartRunParams`: `run_id`, `job_id`, `job_name`, `type` (`full`/`diff`), `archive_id`,
`base_archive_id`, `folders[]`, `exclude_masks[]`, `exclude_paths[]`, `preset`
(`fast`/`balanced`/`max`), `deep_verify`, `keep_base_ids[]`, `windows`.

Фазы запуска (`RunStatus.phase`): `scanning`, `archiving`, `archive_ready`, `uploading`,
`uploaded`, `empty`, `error`. `RunProgress` содержит счётчики файлов/байт и проценты
сканирования, архивации, хеширования архива и загрузки.

`RestoreFileParams`: `version_id`, `path`, `mtime_ns`, `size`, `sha256`, `url`
(`/agent/restore/{vid}`). Результат: `restored`, `path`, `name`, `warning`.

`RestoreFolderParams`: `path`, `mtime_ns`, `files[]` (`version_id`, `path`, `rel_path`,
`mtime_ns`, `size`, `sha256`, `url`). Результат: `restored`, `path`, `name`, `warning`,
`files`, `bytes`.

`restore_file` и `restore_folder` обрабатываются в отдельной горутине, чтобы клиент
продолжал отвечать на `status` во время скачивания.

### Переподключение

При обрыве соединения клиент переподключается с экспоненциальной задержкой и повторяет
`hello` с сохранённым `client_id`. Сервер после подключения опрашивает `status` и
продолжает незавершённый запуск/загрузку с подтверждённого смещения.

## 2. HTTP-API агента (порт `-agent-listen`)

Все запросы требуют заголовок `X-Client-ID` с ID, назначенным сервером; для отключённого
или чужого клиента возвращается `401`/`403`/`404`. Ошибки — JSON
`{"error": "...", "code": "...", "offset": N}`.

| Запрос | Назначение |
|---|---|
| `GET /agent/upload/{id}/status` | `{"upload_id","offset","expected_size","state"}` |
| `PUT /agent/upload/{id}?offset=N` | приём очередной порции архива; тело — байты архива; ответ `{"offset": N}` |
| `PUT /agent/upload/{id}/manifest` | загрузка gzip-манифеста; заголовок `X-Manifest-SHA256`; ответ `{"ok": true}` |
| `POST /agent/upload/{id}/complete` | тело `{"sha256","size"}`; проверка и публикация; `{"status":"published"}` |
| `GET /agent/client-update/{platform}/{version}` | выдача сборки клиента для автообновления |
| `GET /agent/restore/{vid}` | потоковая выдача содержимого версии файла из архива (с проверкой принадлежности версии клиенту) |

Состояния загрузки: `receiving` → `verified` → `published` либо `failed`. При несовпадении
`offset` возвращается `409 offset_mismatch` с подтверждённым смещением; клиент продолжает
с него. Докачка идемпотентна для уже опубликованной загрузки.

### Формат манифеста

Gzip-сжатые JSON Lines, по одной записи `manifest.Entry` на строку:

```json
{"path":"C:/Data/a.txt","entry":"C_/Data/a.txt","size":123,"mtime_ns":1700000000000000000,"sha256":"...","mode":420,"offset":40,"compressed":77}
```

`offset` и `compressed` задают диапазон zstd-кадров файла в архиве. Индекс архива
содержит те же записи; сервер сверяет манифест с индексом при публикации.

## 3. HTTP-API веб-интерфейса (порт `-listen`)

Аутентификация — сессионная cookie после `POST /api/login` (`{"password":"..."}`).
Изменяющие запросы требуют заголовок `X-Requested-With: remotebackup`. Ответы — JSON.

| Метод и путь | Назначение |
|---|---|
| `POST /api/login`, `POST /api/logout`, `GET /api/me` | вход/выход/проверка сессии |
| `GET /api/overview` | сводка: клиенты, запуски, размер архивов |
| `GET/POST /api/clients`, `GET/PUT/DELETE /api/clients/{id}` | список/создание/изменение/удаление клиентов |
| `GET/POST /api/clients/{id}/jobs` | задания клиента |
| `GET /api/clients/{id}/runs` | история запусков клиента |
| `GET /api/clients/{id}/fs` | просмотр файловой системы клиента (`?path=`) |
| `GET /api/clients/{id}/tree` | дерево индекса (`?parent=path_key`) |
| `GET /api/clients/{id}/search` | поиск файлов (`?q=&limit=`) |
| `GET /api/clients/{id}/versions` | версии файла (`?path_key=`) |
| `GET /api/clients/{id}/versions/{vid}/download` | потоковое скачивание файла из архива |
| `GET /api/clients/{id}/versions/{vid}/download/status` | состояние активного скачивания (`?dl=`) |
| `POST /api/clients/{id}/versions/{vid}/restore` | восстановить версию файла на клиент |
| `POST /api/clients/{id}/folders/restore` | восстановить папку на клиент (`{"path_key":"..."}`) |
| `GET/PUT/DELETE /api/jobs/{id}` | изменение/удаление задания |
| `POST /api/jobs/{id}/run` | ручной запуск |
| `POST /api/jobs/{id}/force-full` | следующий запуск сделать полным |
| `GET /api/runs/{id}`, `POST /api/runs/{id}/cancel` | состояние и отмена запуска |
| `GET /api/schedule/validate` | проверка cron-выражения |
| `GET /api/events` | SSE-поток обновлений |

Задание в JSON: `name`, `folders[]`, `exclude_masks[]`, `exclude_paths[]`,
`preset` (`fast`/`balanced`/`max`, по умолчанию `balanced`), `deep_verify_every`,
`schedule`, `max_full`, `max_diff`, `full_on_weekend`, `enabled`. `full_on_weekend`
допускается только при `max_diff >= 5`. Недопустимый пресет возвращает `400`.
