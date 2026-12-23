# База данных и файлы на диске

## 1. SQLite

Сервер хранит базу в `<data>/remote-backup.db` (modernc.org/sqlite). Режим: `WAL`,
`busy_timeout=10000`, `foreign_keys=1`, `synchronous=FULL`. Недостающие колонки
добавляются при запуске через `ensureColumn` (в частности `jobs.preset`,
`files.data_offset`, `files.compressed_size`).

## 2. Таблицы

### `settings`
`key` (PK), `value` — пароль администратора (хеш), служебные настройки.

### `sessions`
`token_hash` (PK), `expires_at` — сессии веб-интерфейса.

### `clients`
`id` (PK), `name`, `os`, `arch`, `version`, `hostname`, `ip`, `roots_json`, `temp_dir`,
`enabled`, `created_at`, `last_seen_at`, `last_poll_at`, `last_error`, `online`,
поля состояния автообновления: `update_state`, `update_version`, `update_phase`,
`update_error`, `update_progress`, `update_total`, `update_at`.

### `jobs`
`id` (PK), `client_id`, `name`, `folders_json`, `exclude_masks_json`, `exclude_paths_json`,
`preset` (`fast`/`balanced`/`max`, по умолчанию `balanced`), `deep_verify_every`,
`schedule`, `max_full`, `max_diff`, `full_on_weekend`, `enabled`, `next_run_at`,
`force_full`, `created_at`, `updated_at`.

### `runs`
`id` (PK), `client_id`, `job_id`, `trigger` (`schedule`, `missed`, `manual`), `status`
(`queued`, `running`, `published`, `failed`, `empty`), `type` (`full`/`diff`),
`archive_id`, `base_archive_id`, `planned_params_json`, `phase`, `progress_json`, `error`,
`warnings_json`, `scheduled_for`, `created_at`, `started_at`, `finished_at`,
`dispatched_at`, `upload_id`, `poll_misses`. Для каждого задания хранятся последние
`-run-history-limit` (по умолчанию 100) завершённых запусков (`published`, `failed`,
`empty`); более старые удаляются при завершении запуска, публикации архива и при
запуске сервера. Незавершённые запуски не удаляются.

### `archives`
`id` (PK), `client_id`, `job_id`, `run_id`, `type`, `base_archive_id`, `file_name`,
`rel_path` (относительно `<data>/archives/`, например
`<client_id>/<job_id>/<YYYYMMDD-HHMMSS>_<archive_id>_<type>.rbz`), `size`, `sha256`,
`manifest_sha256`, `file_count`, `created_at`, `published_at`, `published_seq`.
Ротация удаляет старые группы из `archives` и `files`. При открытии старой базы
миграция удаляет строки с `deleted_at<>0`, индекс `archives_job_active` и саму
колонку `archives.deleted_at`.

### `uploads`
`id` (PK), `client_id`, `run_id`, `archive_id`, `job_id`, `state`
(`receiving`, `verified`, `published`, `failed`), `part_path`, `final_path`,
`manifest_path`, `sha256`, `manifest_sha256`, `error`, `expected_size`,
`committed_offset`, `created_at`, `updated_at`.

### `files`
`id` (PK AUTOINCREMENT), `client_id`, `archive_id`, `job_id`, `path` (канонический),
`path_key` (ключ с учётом регистра ОС клиента), `parent_key`, `name`, `name_key`,
`entry_name`, `data_offset`, `compressed_size`, `size`, `mtime_ns`, `sha256`.
Индексы: `archive_id`, `(client_id, parent_key, path_key)`, `(client_id, path_key)`.

`data_offset` и `compressed_size` дублируют диапазон записи из индекса архива, чтобы
сервер отдавал файл потоково без чтения индекса.

### `dirs`
`client_id`, `path_key` (PK в паре с `client_id`), `path`, `parent_key`, `name`,
`name_key` — папки, встречающиеся в манифестах; используются для дерева и очищаются,
когда в них не остаётся файлов после ротации.

## 3. Раскладка каталога данных сервера

```
<data>/
  remote-backup.db            база SQLite (+ -wal, -shm)
  ADMIN_PASSWORD.txt          сгенерированный начальный пароль (если не задан флагом)
  archives/<client>/<job>/    опубликованные архивы .rbz
  uploads/                    временные .part и манифесты незавершённых загрузок
  clients/                    сборки клиентов для автообновления
                              (<версия>/<os>-<arch>/remote-backup-client[.exe])
  logs/server.log             журнал (если запуск через run-server.cmd)
```

При запуске сервер восстанавливает прерванные загрузки (`uploads` в состоянии
`receiving`/`verified`): проверяет наличие `.part`/итогового файла, откатывает
неподтверждённые байты и доводит публикацию. При запуске и закрытии сервера
выполняется `PRAGMA optimize`. Освободить место в файле базы после ротации можно
вручную при остановленном сервере: `remote-backup-server.exe -data <data> -compact`
(`VACUUM` + усечение WAL).

## 4. Рабочий каталог клиента

```
<workdir>/
  config.json                 сохранённый client_id
  state/                      сохранённое состояние выполняющегося запуска
  runs/<run_id>/              временный архив, манифест, снимки для diff
```

Временные архивы создаются в `<tempdir>` или в выбранном клиентом каталоге
`RemoteBackupTemp` на несъёмном диске с наибольшим свободным местом; после публикации
временные файлы удаляются.
