package server

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"remotebackup/internal/protocol"
)

func nowMs() int64 { return time.Now().UnixMilli() }

// ---------- модели ----------

type Client struct {
	ID         string          `json:"id"`
	Name       string          `json:"name"`
	OS         string          `json:"os"`
	Arch       string          `json:"arch"`
	Version    string          `json:"version"`
	Hostname   string          `json:"hostname"`
	IP         string          `json:"ip"`
	Roots      []protocol.Root `json:"roots"`
	TempDir    string          `json:"temp_dir"`
	Enabled    bool            `json:"enabled"`
	CreatedAt  int64           `json:"created_at"`
	LastSeenAt int64           `json:"last_seen_at"`
	LastPollAt int64           `json:"last_poll_at"`
	LastError  string          `json:"last_error"`
	Online     bool            `json:"online"`

	// Состояние автоматического обновления клиента (см. clientupdates.go).
	UpdateState    string `json:"update_state"`
	UpdateVersion  string `json:"update_version"`
	UpdatePhase    string `json:"update_phase"`
	UpdateError    string `json:"update_error"`
	UpdateProgress int64  `json:"update_progress"`
	UpdateTotal    int64  `json:"update_total"`
	UpdateAt       int64  `json:"update_at"`
}

type Job struct {
	ID              string   `json:"id"`
	ClientID        string   `json:"client_id"`
	Name            string   `json:"name"`
	Folders         []string `json:"folders"`
	ExcludeMasks    []string `json:"exclude_masks"`
	ExcludePaths    []string `json:"exclude_paths"`
	Preset          string   `json:"preset"`
	DeepVerifyEvery int      `json:"deep_verify_every"`
	Schedule        string   `json:"schedule"`
	MaxFull         int      `json:"max_full"`
	MaxDiff         int      `json:"max_diff"`
	FullOnWeekend   bool     `json:"full_on_weekend"`
	Enabled         bool     `json:"enabled"`
	NextRunAt       int64    `json:"next_run_at"`
	ForceFull       bool     `json:"force_full"`
	CreatedAt       int64    `json:"created_at"`
	UpdatedAt       int64    `json:"updated_at"`
}

type Run struct {
	ID            string               `json:"id"`
	ClientID      string               `json:"client_id"`
	JobID         string               `json:"job_id"`
	Trigger       string               `json:"trigger"`
	Status        string               `json:"status"`
	Type          string               `json:"type"`
	ArchiveID     string               `json:"archive_id"`
	BaseArchiveID string               `json:"base_archive_id"`
	ParamsJSON    string               `json:"-"`
	Phase         string               `json:"phase"`
	ProgressJSON  string               `json:"-"`
	Progress      protocol.RunProgress `json:"progress"`
	Error         string               `json:"error"`
	WarningsJSON  string               `json:"-"`
	Warnings      []string             `json:"warnings,omitempty"`
	UploadID      string               `json:"upload_id,omitempty"`
	ScheduledFor  int64                `json:"scheduled_for"`
	CreatedAt     int64                `json:"created_at"`
	StartedAt     int64                `json:"started_at"`
	FinishedAt    int64                `json:"finished_at"`
	DispatchedAt  int64                `json:"dispatched_at"`
	PollMisses    int                  `json:"-"`
}

type Archive struct {
	ID             string `json:"id"`
	ClientID       string `json:"client_id"`
	JobID          string `json:"job_id"`
	RunID          string `json:"run_id"`
	Type           string `json:"type"`
	BaseArchiveID  string `json:"base_archive_id"`
	FileName       string `json:"file_name"`
	RelPath        string `json:"-"`
	Size           int64  `json:"size"`
	SHA256         string `json:"sha256"`
	ManifestSHA256 string `json:"manifest_sha256"`
	FileCount      int64  `json:"file_count"`
	CreatedAt      int64  `json:"created_at"`
	PublishedAt    int64  `json:"published_at"`
	PublishedSeq   int64  `json:"published_seq"`
}

type Upload struct {
	ID              string `json:"id"`
	ClientID        string `json:"client_id"`
	RunID           string `json:"run_id"`
	ArchiveID       string `json:"archive_id"`
	JobID           string `json:"job_id"`
	State           string `json:"state"`
	PartPath        string `json:"-"`
	FinalPath       string `json:"-"`
	ManifestPath    string `json:"-"`
	SHA256          string `json:"sha256"`
	ManifestSHA256  string `json:"manifest_sha256"`
	Error           string `json:"error"`
	ExpectedSize    int64  `json:"expected_size"`
	CommittedOffset int64  `json:"committed_offset"`
	CreatedAt       int64  `json:"created_at"`
	UpdatedAt       int64  `json:"updated_at"`
}

const schema = `
CREATE TABLE IF NOT EXISTS settings (
  key TEXT PRIMARY KEY,
  value TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS sessions (
  token_hash TEXT PRIMARY KEY,
  expires_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS clients (
  id TEXT PRIMARY KEY,
  name TEXT NOT NULL,
  os TEXT NOT NULL DEFAULT '',
  arch TEXT NOT NULL DEFAULT '',
  version TEXT NOT NULL DEFAULT '',
  hostname TEXT NOT NULL DEFAULT '',
  ip TEXT NOT NULL DEFAULT '',
  roots_json TEXT NOT NULL DEFAULT '[]',
  temp_dir TEXT NOT NULL DEFAULT '',
  enabled INTEGER NOT NULL DEFAULT 1,
  created_at INTEGER NOT NULL,
  last_seen_at INTEGER NOT NULL DEFAULT 0,
  last_poll_at INTEGER NOT NULL DEFAULT 0,
  last_error TEXT NOT NULL DEFAULT '',
  online INTEGER NOT NULL DEFAULT 0,
  update_state TEXT NOT NULL DEFAULT '',
  update_version TEXT NOT NULL DEFAULT '',
  update_phase TEXT NOT NULL DEFAULT '',
  update_error TEXT NOT NULL DEFAULT '',
  update_progress INTEGER NOT NULL DEFAULT 0,
  update_total INTEGER NOT NULL DEFAULT 0,
  update_at INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS jobs (
  id TEXT PRIMARY KEY,
  client_id TEXT NOT NULL REFERENCES clients(id) ON DELETE CASCADE,
  name TEXT NOT NULL,
  folders_json TEXT NOT NULL,
  exclude_masks_json TEXT NOT NULL DEFAULT '[]',
  exclude_paths_json TEXT NOT NULL DEFAULT '[]',
  preset TEXT NOT NULL DEFAULT 'balanced',
  deep_verify_every INTEGER NOT NULL DEFAULT 0,
  schedule TEXT NOT NULL,
  max_full INTEGER NOT NULL DEFAULT 2,
  max_diff INTEGER NOT NULL DEFAULT 3,
  full_on_weekend INTEGER NOT NULL DEFAULT 0,
  enabled INTEGER NOT NULL DEFAULT 1,
  next_run_at INTEGER NOT NULL DEFAULT 0,
  force_full INTEGER NOT NULL DEFAULT 0,
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS jobs_client ON jobs(client_id);
CREATE TABLE IF NOT EXISTS runs (
  id TEXT PRIMARY KEY,
  client_id TEXT NOT NULL,
  job_id TEXT NOT NULL REFERENCES jobs(id) ON DELETE CASCADE,
  trigger TEXT NOT NULL,
  status TEXT NOT NULL,
  type TEXT NOT NULL DEFAULT '',
  archive_id TEXT NOT NULL DEFAULT '',
  base_archive_id TEXT NOT NULL DEFAULT '',
  planned_params_json TEXT NOT NULL DEFAULT '',
  phase TEXT NOT NULL DEFAULT '',
  progress_json TEXT NOT NULL DEFAULT '{}',
  error TEXT NOT NULL DEFAULT '',
  warnings_json TEXT NOT NULL DEFAULT '[]',
  scheduled_for INTEGER NOT NULL DEFAULT 0,
  created_at INTEGER NOT NULL,
  started_at INTEGER NOT NULL DEFAULT 0,
  finished_at INTEGER NOT NULL DEFAULT 0,
  dispatched_at INTEGER NOT NULL DEFAULT 0,
  upload_id TEXT NOT NULL DEFAULT '',
  poll_misses INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS runs_client_status ON runs(client_id, status);
CREATE INDEX IF NOT EXISTS runs_job_created ON runs(job_id, created_at);
CREATE TABLE IF NOT EXISTS archives (
  id TEXT PRIMARY KEY,
  client_id TEXT NOT NULL,
  job_id TEXT NOT NULL,
  run_id TEXT NOT NULL,
  type TEXT NOT NULL,
  base_archive_id TEXT NOT NULL DEFAULT '',
  file_name TEXT NOT NULL,
  rel_path TEXT NOT NULL,
  size INTEGER NOT NULL,
  sha256 TEXT NOT NULL DEFAULT '',
  manifest_sha256 TEXT NOT NULL DEFAULT '',
  file_count INTEGER NOT NULL DEFAULT 0,
  created_at INTEGER NOT NULL,
  published_at INTEGER NOT NULL DEFAULT 0,
  published_seq INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS archives_job_seq ON archives(job_id, published_seq);
CREATE TABLE IF NOT EXISTS uploads (
  id TEXT PRIMARY KEY,
  client_id TEXT NOT NULL,
  run_id TEXT NOT NULL,
  archive_id TEXT NOT NULL,
  job_id TEXT NOT NULL,
  state TEXT NOT NULL,
  part_path TEXT NOT NULL,
  final_path TEXT NOT NULL,
  manifest_path TEXT NOT NULL,
  sha256 TEXT NOT NULL DEFAULT '',
  manifest_sha256 TEXT NOT NULL DEFAULT '',
  error TEXT NOT NULL DEFAULT '',
  expected_size INTEGER NOT NULL DEFAULT -1,
  committed_offset INTEGER NOT NULL DEFAULT 0,
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS files (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  client_id TEXT NOT NULL,
  archive_id TEXT NOT NULL,
  job_id TEXT NOT NULL,
  path TEXT NOT NULL,
  path_key TEXT NOT NULL,
  parent_key TEXT NOT NULL,
  name TEXT NOT NULL,
  name_key TEXT NOT NULL,
  entry_name TEXT NOT NULL,
  data_offset INTEGER NOT NULL DEFAULT 0,
  compressed_size INTEGER NOT NULL DEFAULT 0,
  size INTEGER NOT NULL,
  mtime_ns INTEGER NOT NULL,
  sha256 TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS files_arc ON files(archive_id);
CREATE INDEX IF NOT EXISTS files_parent ON files(client_id, parent_key, path_key);
CREATE INDEX IF NOT EXISTS files_path ON files(client_id, path_key);
CREATE TABLE IF NOT EXISTS dirs (
  client_id TEXT NOT NULL,
  path_key TEXT NOT NULL,
  path TEXT NOT NULL,
  parent_key TEXT NOT NULL,
  name TEXT NOT NULL,
  name_key TEXT NOT NULL,
  PRIMARY KEY (client_id, path_key)
);
CREATE INDEX IF NOT EXISTS dirs_parent ON dirs(client_id, parent_key);
`

// defaultRunHistoryLimit — сколько последних завершённых запусков хранить для
// каждого задания по умолчанию.
const defaultRunHistoryLimit = 100

type Store struct {
	db   *sql.DB
	path string
	// runHistoryLimit — предел числа завершённых запусков на задание.
	runHistoryLimit int
}

func OpenStore(dataDir string) (*Store, error) {
	if err := os.MkdirAll(dataDir, 0755); err != nil {
		return nil, err
	}
	dbPath := filepath.Join(dataDir, "remote-backup.db")
	dsn := "file:" + filepath.ToSlash(dbPath) + "?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_pragma=synchronous(FULL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("миграция: %w", err)
	}
	// Колонки появились позже; для уже существующих баз добавляем их отдельно.
	migrations := []struct{ table, column, ddl string }{
		{"clients", "ip", "TEXT NOT NULL DEFAULT ''"},
		{"clients", "temp_dir", "TEXT NOT NULL DEFAULT ''"},
		{"clients", "update_state", "TEXT NOT NULL DEFAULT ''"},
		{"clients", "update_version", "TEXT NOT NULL DEFAULT ''"},
		{"clients", "update_phase", "TEXT NOT NULL DEFAULT ''"},
		{"clients", "update_error", "TEXT NOT NULL DEFAULT ''"},
		{"clients", "update_progress", "INTEGER NOT NULL DEFAULT 0"},
		{"clients", "update_total", "INTEGER NOT NULL DEFAULT 0"},
		{"clients", "update_at", "INTEGER NOT NULL DEFAULT 0"},
		{"jobs", "full_on_weekend", "INTEGER NOT NULL DEFAULT 0"},
		{"jobs", "preset", "TEXT NOT NULL DEFAULT 'balanced'"},
		{"files", "data_offset", "INTEGER NOT NULL DEFAULT 0"},
		{"files", "compressed_size", "INTEGER NOT NULL DEFAULT 0"},
	}
	for _, m := range migrations {
		if err := ensureColumn(db, m.table, m.column, m.ddl); err != nil {
			db.Close()
			return nil, fmt.Errorf("миграция %s.%s: %w", m.table, m.column, err)
		}
	}
	if err := migrateDropArchivedDeletedAt(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("миграция archives.deleted_at: %w", err)
	}
	return &Store{db: db, path: dbPath, runHistoryLimit: defaultRunHistoryLimit}, nil
}

// migrateDropArchivedDeletedAt удаляет из старых баз строки архивов,
// помеченные ротацией, и саму колонку archives.deleted_at.
func migrateDropArchivedDeletedAt(db *sql.DB) error {
	has, err := hasColumn(db, "archives", "deleted_at")
	if err != nil || !has {
		return err
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DROP INDEX IF EXISTS archives_job_active`); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM archives WHERE deleted_at<>0`); err != nil {
		return err
	}
	if _, err := tx.Exec(`ALTER TABLE archives DROP COLUMN deleted_at`); err != nil {
		return err
	}
	return tx.Commit()
}

func hasColumn(db *sql.DB, table, column string) (bool, error) {
	rows, err := db.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var (
			cid     int
			name    string
			ctype   string
			notnull int
			dflt    sql.NullString
			pk      int
		)
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return false, err
		}
		if name == column {
			return true, nil
		}
	}
	return false, rows.Err()
}

// ensureColumn добавляет колонку в существующую таблицу, если её ещё нет.
func ensureColumn(db *sql.DB, table, column, ddl string) error {
	rows, err := db.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		return err
	}
	found := false
	for rows.Next() {
		var (
			cid     int
			name    string
			ctype   string
			notnull int
			dflt    sql.NullString
			pk      int
		)
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			rows.Close()
			return err
		}
		if name == column {
			found = true
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	if found {
		return nil
	}
	_, err = db.Exec(`ALTER TABLE ` + table + ` ADD COLUMN ` + column + ` ` + ddl)
	return err
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) Exec(query string, args ...any) (sql.Result, error) {
	return s.db.Exec(query, args...)
}

func (s *Store) QueryRow(query string, args ...any) *sql.Row {
	return s.db.QueryRow(query, args...)
}

func (s *Store) Query(query string, args ...any) (*sql.Rows, error) {
	return s.db.Query(query, args...)
}

func (s *Store) Begin() (*sql.Tx, error) { return s.db.Begin() }

func jsonStr(v any) string {
	b, _ := json.Marshal(v)
	if b == nil {
		return "null"
	}
	return string(b)
}

func jsonStrSlice(v []string) string {
	if v == nil {
		v = []string{}
	}
	return jsonStr(v)
}

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// hashToken используется только для хеширования токена сессии
// администратора в таблице sessions.
func hashToken(t string) string {
	h := sha256.Sum256([]byte(t))
	return hex.EncodeToString(h[:])
}

func newID(prefix string) string {
	return prefix + "-" + randomHex(8)
}

// ---------- настройки ----------

func (s *Store) GetSetting(key string) (string, error) {
	var v string
	err := s.db.QueryRow(`SELECT value FROM settings WHERE key=?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

func (s *Store) SetSetting(key, value string) error {
	_, err := s.db.Exec(`INSERT INTO settings(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, value)
	return err
}

// ---------- клиенты ----------

func scanClient(sc interface{ Scan(...any) error }) (*Client, error) {
	var c Client
	var rootsJSON string
	var enabled, online int
	err := sc.Scan(&c.ID, &c.Name, &c.OS, &c.Arch, &c.Version, &c.Hostname, &c.IP, &rootsJSON, &c.TempDir, &enabled, &c.CreatedAt, &c.LastSeenAt, &c.LastPollAt, &c.LastError, &online,
		&c.UpdateState, &c.UpdateVersion, &c.UpdatePhase, &c.UpdateError, &c.UpdateProgress, &c.UpdateTotal, &c.UpdateAt)
	if err != nil {
		return nil, err
	}
	c.Enabled = enabled == 1
	c.Online = online == 1
	_ = json.Unmarshal([]byte(rootsJSON), &c.Roots)
	if c.Roots == nil {
		c.Roots = []protocol.Root{}
	}
	return &c, nil
}

const clientCols = `id,name,os,arch,version,hostname,ip,roots_json,temp_dir,enabled,created_at,last_seen_at,last_poll_at,last_error,online,update_state,update_version,update_phase,update_error,update_progress,update_total,update_at`

// CreateAutoClient создаёт запись клиента при первом контакте с машиной, у
// которой ещё нет известного серверу идентификатора (или чей идентификатор
// серверу неизвестен). Токенов нет: клиент считается доверенным в пределах
// локальной сети, а лишних клиентов администратор отключает.
func (s *Store) CreateAutoClient(hostname string) (*Client, error) {
	base := strings.TrimSpace(hostname)
	if base == "" {
		base = "client"
	}
	// Выбор имени и вставка выполняются в одной транзакции, чтобы две машины,
	// регистрирующиеся одновременно, не получили одинаковое отображаемое имя.
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	name := base
	for i := 2; ; i++ {
		var n int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM clients WHERE name=? COLLATE NOCASE`, name).Scan(&n); err != nil {
			return nil, err
		}
		if n == 0 {
			break
		}
		name = fmt.Sprintf("%s-%d", base, i)
	}
	id := newID("c")
	now := nowMs()
	if _, err := tx.Exec(`INSERT INTO clients(id,name,created_at) VALUES(?,?,?)`, id, name, now); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.GetClient(id)
}

// CreateClient создаёт клиента вручную из веб-интерфейса. Подключиться к
// такой записи сможет только клиент, которому администратор выдаст её
// идентификатор (обычно клиенты регистрируются автоматически при первом
// подключении).
func (s *Store) CreateClient(name string) (*Client, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, errors.New("требуется имя клиента")
	}
	id := newID("c")
	now := nowMs()
	if _, err := s.db.Exec(`INSERT INTO clients(id,name,created_at) VALUES(?,?,?)`, id, name, now); err != nil {
		return nil, err
	}
	return s.GetClient(id)
}

func (s *Store) GetClient(id string) (*Client, error) {
	c, err := scanClient(s.db.QueryRow(`SELECT `+clientCols+` FROM clients WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return c, err
}

func (s *Store) ListClients() ([]*Client, error) {
	rows, err := s.db.Query(`SELECT ` + clientCols + ` FROM clients ORDER BY name COLLATE NOCASE, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Client
	for rows.Next() {
		c, err := scanClient(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *Store) UpdateClient(id, name string, enabled bool, tempDir string) error {
	res, err := s.db.Exec(`UPDATE clients SET name=?, enabled=?, temp_dir=? WHERE id=?`, name, boolInt(enabled), tempDir, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) UpdateClientHello(id, osName, arch, version, hostname, ip string, roots []protocol.Root) error {
	_, err := s.db.Exec(`UPDATE clients SET os=?, arch=?, version=?, hostname=?, ip=?, roots_json=? WHERE id=?`,
		osName, arch, version, hostname, ip, jsonStr(roots), id)
	return err
}

func (s *Store) SetClientOnline(id string, online bool, lastError string) error {
	now := nowMs()
	if online {
		_, err := s.db.Exec(`UPDATE clients SET online=1, last_seen_at=?, last_error=? WHERE id=?`, now, lastError, id)
		return err
	}
	_, err := s.db.Exec(`UPDATE clients SET online=0 WHERE id=?`, id)
	return err
}

func (s *Store) UpdateClientPoll(id string, lastError string) error {
	now := nowMs()
	_, err := s.db.Exec(`UPDATE clients SET online=1, last_seen_at=?, last_poll_at=?, last_error=? WHERE id=?`, now, now, lastError, id)
	return err
}

// UpdateClientUpdate сохраняет состояние автоматического обновления клиента.
func (s *Store) UpdateClientUpdate(id, state, version, phase, errText string, progress, total, at int64) error {
	_, err := s.db.Exec(`UPDATE clients SET update_state=?, update_version=?, update_phase=?, update_error=?, update_progress=?, update_total=?, update_at=? WHERE id=?`,
		state, version, phase, errText, progress, total, at, id)
	return err
}

// ClearClientUpdate сбрасывает состояние автоматического обновления клиента
// (например, после успешного перехода на новую версию).
func (s *Store) ClearClientUpdate(id string) error {
	_, err := s.db.Exec(`UPDATE clients SET update_state='', update_version='', update_phase='', update_error='', update_progress=0, update_total=0, update_at=0 WHERE id=?`, id)
	return err
}

// ---------- задания ----------

const jobCols = `id,client_id,name,folders_json,exclude_masks_json,exclude_paths_json,preset,deep_verify_every,schedule,max_full,max_diff,full_on_weekend,enabled,next_run_at,force_full,created_at,updated_at`

func scanJob(sc interface{ Scan(...any) error }) (*Job, error) {
	var j Job
	var folders, masks, paths string
	var weekend, enabled, force int
	err := sc.Scan(&j.ID, &j.ClientID, &j.Name, &folders, &masks, &paths, &j.Preset, &j.DeepVerifyEvery,
		&j.Schedule, &j.MaxFull, &j.MaxDiff, &weekend, &enabled, &j.NextRunAt, &force, &j.CreatedAt, &j.UpdatedAt)
	if err != nil {
		return nil, err
	}
	j.FullOnWeekend = weekend == 1
	j.Enabled = enabled == 1
	j.ForceFull = force == 1
	_ = json.Unmarshal([]byte(folders), &j.Folders)
	_ = json.Unmarshal([]byte(masks), &j.ExcludeMasks)
	_ = json.Unmarshal([]byte(paths), &j.ExcludePaths)
	if j.Folders == nil {
		j.Folders = []string{}
	}
	if j.ExcludeMasks == nil {
		j.ExcludeMasks = []string{}
	}
	if j.ExcludePaths == nil {
		j.ExcludePaths = []string{}
	}
	return &j, nil
}

func (s *Store) CreateJob(j *Job) error {
	if j.ID == "" {
		j.ID = newID("j")
	}
	now := nowMs()
	j.CreatedAt, j.UpdatedAt = now, now
	_, err := s.db.Exec(`INSERT INTO jobs(id,client_id,name,folders_json,exclude_masks_json,exclude_paths_json,preset,deep_verify_every,schedule,max_full,max_diff,full_on_weekend,enabled,next_run_at,force_full,created_at,updated_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		j.ID, j.ClientID, j.Name, jsonStrSlice(j.Folders), jsonStrSlice(j.ExcludeMasks), jsonStrSlice(j.ExcludePaths),
		j.Preset, j.DeepVerifyEvery, j.Schedule, j.MaxFull, j.MaxDiff,
		boolInt(j.FullOnWeekend), boolInt(j.Enabled), j.NextRunAt, boolInt(j.ForceFull), now, now)
	return err
}

func (s *Store) UpdateJob(j *Job) error {
	j.UpdatedAt = nowMs()
	res, err := s.db.Exec(`UPDATE jobs SET name=?,folders_json=?,exclude_masks_json=?,exclude_paths_json=?,preset=?,deep_verify_every=?,schedule=?,max_full=?,max_diff=?,full_on_weekend=?,enabled=?,next_run_at=?,updated_at=? WHERE id=?`,
		j.Name, jsonStrSlice(j.Folders), jsonStrSlice(j.ExcludeMasks), jsonStrSlice(j.ExcludePaths), j.Preset,
		j.DeepVerifyEvery, j.Schedule, j.MaxFull, j.MaxDiff, boolInt(j.FullOnWeekend), boolInt(j.Enabled), j.NextRunAt, j.UpdatedAt, j.ID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) GetJob(id string) (*Job, error) {
	j, err := scanJob(s.db.QueryRow(`SELECT `+jobCols+` FROM jobs WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return j, err
}

func (s *Store) ListJobs(clientID string) ([]*Job, error) {
	rows, err := s.db.Query(`SELECT `+jobCols+` FROM jobs WHERE client_id=? ORDER BY name COLLATE NOCASE, id`, clientID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanJobs(rows)
}

func (s *Store) ListAllJobs() ([]*Job, error) {
	rows, err := s.db.Query(`SELECT ` + jobCols + ` FROM jobs ORDER BY client_id, name COLLATE NOCASE`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanJobs(rows)
}

func scanJobs(rows *sql.Rows) ([]*Job, error) {
	var out []*Job
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

func (s *Store) SetJobNextRun(id string, next int64) error {
	_, err := s.db.Exec(`UPDATE jobs SET next_run_at=? WHERE id=?`, next, id)
	return err
}

func (s *Store) SetJobForceFull(id string, force bool) error {
	_, err := s.db.Exec(`UPDATE jobs SET force_full=? WHERE id=?`, boolInt(force), id)
	return err
}

func (s *Store) DeleteJob(id string) error {
	res, err := s.db.Exec(`DELETE FROM jobs WHERE id=?`, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// ---------- запуски ----------

const runCols = `id,client_id,job_id,trigger,status,type,archive_id,base_archive_id,planned_params_json,phase,progress_json,error,warnings_json,scheduled_for,created_at,started_at,finished_at,dispatched_at,upload_id,poll_misses`

func scanRun(sc interface{ Scan(...any) error }) (*Run, error) {
	var r Run
	err := sc.Scan(&r.ID, &r.ClientID, &r.JobID, &r.Trigger, &r.Status, &r.Type, &r.ArchiveID, &r.BaseArchiveID, &r.ParamsJSON,
		&r.Phase, &r.ProgressJSON, &r.Error, &r.WarningsJSON, &r.ScheduledFor, &r.CreatedAt, &r.StartedAt, &r.FinishedAt, &r.DispatchedAt, &r.UploadID, &r.PollMisses)
	if err != nil {
		return nil, err
	}
	_ = json.Unmarshal([]byte(r.ProgressJSON), &r.Progress)
	_ = json.Unmarshal([]byte(r.WarningsJSON), &r.Warnings)
	return &r, nil
}

func (s *Store) CreateRun(r *Run) error {
	if r.ID == "" {
		r.ID = newID("r")
	}
	if r.CreatedAt == 0 {
		r.CreatedAt = nowMs()
	}
	_, err := s.db.Exec(`INSERT INTO runs(id,client_id,job_id,trigger,status,type,archive_id,base_archive_id,planned_params_json,phase,progress_json,error,warnings_json,scheduled_for,created_at,started_at,finished_at,dispatched_at,upload_id,poll_misses)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		r.ID, r.ClientID, r.JobID, r.Trigger, r.Status, r.Type, r.ArchiveID, r.BaseArchiveID, r.ParamsJSON, r.Phase, r.ProgressJSON, r.Error, r.WarningsJSON,
		r.ScheduledFor, r.CreatedAt, r.StartedAt, r.FinishedAt, r.DispatchedAt, r.UploadID, r.PollMisses)
	return err
}

func (s *Store) GetRun(id string) (*Run, error) {
	r, err := scanRun(s.db.QueryRow(`SELECT `+runCols+` FROM runs WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return r, err
}

func (s *Store) ListActiveRunsForClient(clientID string) ([]*Run, error) {
	rows, err := s.db.Query(`SELECT `+runCols+` FROM runs WHERE client_id=? AND status IN ('queued','dispatched','running','upload_pending','verifying') ORDER BY created_at`, clientID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanRuns(rows)
}

func (s *Store) GetActiveRunForJob(jobID string) (*Run, error) {
	r, err := scanRun(s.db.QueryRow(`SELECT `+runCols+` FROM runs WHERE job_id=? AND status IN ('queued','dispatched','running','upload_pending','verifying') ORDER BY created_at DESC LIMIT 1`, jobID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return r, err
}

func (s *Store) GetActiveRunForClient(clientID string) (*Run, error) {
	r, err := scanRun(s.db.QueryRow(`SELECT `+runCols+` FROM runs WHERE client_id=? AND status IN ('dispatched','running','upload_pending','verifying') ORDER BY created_at LIMIT 1`, clientID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return r, err
}

func (s *Store) ListQueuedRunsForClient(clientID string) ([]*Run, error) {
	rows, err := s.db.Query(`SELECT `+runCols+` FROM runs WHERE client_id=? AND status='queued' ORDER BY created_at, id`, clientID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanRuns(rows)
}

// CountActiveUploads возвращает число запусков, которые сейчас загружают
// архив или ожидают его публикации, у клиентов, которые не отсутствуют дольше
// staleMs. Запуски без сеанса загрузки не учитываются.
func (s *Store) CountActiveUploads(now, staleMs int64) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM runs r JOIN clients c ON c.id=r.client_id
		WHERE r.upload_id != '' AND r.status IN ('upload_pending','running','verifying')
		AND (c.online=1 OR ?-c.last_seen_at <= ?)`, now, staleMs).Scan(&n)
	return n, err
}

// ListQueuedRuns возвращает все запуски в очереди в порядке создания.
func (s *Store) ListQueuedRuns() ([]*Run, error) {
	rows, err := s.db.Query(`SELECT ` + runCols + ` FROM runs WHERE status='queued' ORDER BY created_at, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanRuns(rows)
}

func scanRuns(rows *sql.Rows) ([]*Run, error) {
	var out []*Run
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// runSummary — запуск без тяжёлых текстов предупреждений: они нужны только
// в полной карточке задания, а списки и обзор должны оставаться компактными.
type runSummary struct {
	ID            string               `json:"id"`
	ClientID      string               `json:"client_id"`
	JobID         string               `json:"job_id"`
	Trigger       string               `json:"trigger"`
	Status        string               `json:"status"`
	Type          string               `json:"type"`
	ArchiveID     string               `json:"archive_id"`
	BaseArchiveID string               `json:"base_archive_id"`
	Phase         string               `json:"phase"`
	Progress      protocol.RunProgress `json:"progress"`
	Error         string               `json:"error"`
	WarningsCount int                  `json:"warnings_count"`
	UploadID      string               `json:"upload_id,omitempty"`
	ScheduledFor  int64                `json:"scheduled_for"`
	CreatedAt     int64                `json:"created_at"`
	StartedAt     int64                `json:"started_at"`
	FinishedAt    int64                `json:"finished_at"`
	DispatchedAt  int64                `json:"dispatched_at"`

	progressJSON string
}

// Колонки краткого запуска: warnings_json не читается целиком, считается
// только количество предупреждений.
const runSummaryNames = `id,client_id,job_id,trigger,status,type,archive_id,base_archive_id,phase,progress_json,error,warnings_count,scheduled_for,created_at,started_at,finished_at,dispatched_at,upload_id`

const runSummaryCols = `id,client_id,job_id,trigger,status,type,archive_id,base_archive_id,phase,progress_json,error,` +
	`CASE WHEN json_valid(warnings_json) THEN COALESCE(json_array_length(warnings_json),0) ELSE 0 END AS warnings_count,` +
	`scheduled_for,created_at,started_at,finished_at,dispatched_at,upload_id`

func scanRunSummary(sc interface{ Scan(...any) error }) (*runSummary, error) {
	var r runSummary
	err := sc.Scan(&r.ID, &r.ClientID, &r.JobID, &r.Trigger, &r.Status, &r.Type, &r.ArchiveID, &r.BaseArchiveID,
		&r.Phase, &r.progressJSON, &r.Error, &r.WarningsCount, &r.ScheduledFor, &r.CreatedAt, &r.StartedAt,
		&r.FinishedAt, &r.DispatchedAt, &r.UploadID)
	if err != nil {
		return nil, err
	}
	_ = json.Unmarshal([]byte(r.progressJSON), &r.Progress)
	return &r, nil
}

func scanRunSummaries(rows *sql.Rows) ([]*runSummary, error) {
	var out []*runSummary
	for rows.Next() {
		r, err := scanRunSummary(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ListActiveRunSummaries возвращает все незавершённые запуски, включая
// поставленные в очередь, в порядке создания.
func (s *Store) ListActiveRunSummaries() ([]*runSummary, error) {
	rows, err := s.db.Query(`SELECT ` + runSummaryCols + ` FROM runs WHERE status IN ('queued','dispatched','running','upload_pending','verifying') ORDER BY created_at, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanRunSummaries(rows)
}

// LatestRunSummaries возвращает последний запуск для каждого задания.
func (s *Store) LatestRunSummaries() (map[string]*runSummary, error) {
	rows, err := s.db.Query(`SELECT ` + runSummaryNames + ` FROM (` +
		`SELECT ` + runSummaryCols + `, ROW_NUMBER() OVER (PARTITION BY job_id ORDER BY created_at DESC, id DESC) AS rn FROM runs` +
		`) WHERE rn = 1`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list, err := scanRunSummaries(rows)
	if err != nil {
		return nil, err
	}
	out := make(map[string]*runSummary, len(list))
	for _, r := range list {
		out[r.JobID] = r
	}
	return out, nil
}

func (s *Store) ListRunSummariesByJob(jobID string, limit int) ([]*runSummary, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.db.Query(`SELECT `+runSummaryCols+` FROM runs WHERE job_id=? ORDER BY created_at DESC, id DESC LIMIT ?`, jobID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanRunSummaries(rows)
}

func (s *Store) ListRunSummariesByClient(clientID string, limit int) ([]*runSummary, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.db.Query(`SELECT `+runSummaryCols+` FROM runs WHERE client_id=? ORDER BY created_at DESC, id DESC LIMIT ?`, clientID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanRunSummaries(rows)
}

func (s *Store) GetActiveRunSummaryForClient(clientID string) (*runSummary, error) {
	r, err := scanRunSummary(s.db.QueryRow(`SELECT `+runSummaryCols+` FROM runs WHERE client_id=? AND status IN ('dispatched','running','upload_pending','verifying') ORDER BY created_at LIMIT 1`, clientID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return r, err
}

func (s *Store) GetActiveRunSummaryForJob(jobID string) (*runSummary, error) {
	r, err := scanRunSummary(s.db.QueryRow(`SELECT `+runSummaryCols+` FROM runs WHERE job_id=? AND status IN ('queued','dispatched','running','upload_pending','verifying') ORDER BY created_at DESC LIMIT 1`, jobID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return r, err
}

func (s *Store) UpdateRunDispatch(r *Run) error {
	_, err := s.db.Exec(`UPDATE runs SET status='dispatched',type=?,archive_id=?,base_archive_id=?,planned_params_json=?,error='',phase='dispatched',dispatched_at=?,poll_misses=0 WHERE id=?`,
		r.Type, r.ArchiveID, r.BaseArchiveID, r.ParamsJSON, r.DispatchedAt, r.ID)
	return err
}

func (s *Store) UpdateRunState(id, status, phase string, progress protocol.RunProgress, errMsg string, warnings []string, started bool) error {
	sets := []string{"status=?", "phase=?", "progress_json=?", "error=?", "warnings_json=?"}
	args := []any{status, phase, jsonStr(progress), errMsg, jsonStrSlice(warnings)}
	if started {
		sets = append(sets, "started_at=CASE WHEN started_at=0 THEN ? ELSE started_at END")
		args = append(args, nowMs())
	}
	args = append(args, id)
	_, err := s.db.Exec(`UPDATE runs SET `+strings.Join(sets, ",")+` WHERE id=?`, args...)
	return err
}

func (s *Store) UpdateRunUploadID(id, uploadID, status string) error {
	_, err := s.db.Exec(`UPDATE runs SET upload_id=?, status=? WHERE id=?`, uploadID, status, id)
	return err
}

func (s *Store) SetRunPollMisses(id string, n int) error {
	_, err := s.db.Exec(`UPDATE runs SET poll_misses=? WHERE id=?`, n, id)
	return err
}

// FinishRun переводит запуск в терминальный статус и записывает терминальную
// фазу (uploaded для опубликованных запусков, empty или error).
func (s *Store) FinishRun(id, status, phase, errMsg string, warnings []string, progress protocol.RunProgress) error {
	_, err := s.db.Exec(`UPDATE runs SET status=?, phase=?, error=?, warnings_json=?, progress_json=?, finished_at=?,
		started_at=CASE WHEN started_at=0 AND ?!='queued' THEN ? ELSE started_at END WHERE id=?`,
		status, phase, errMsg, jsonStrSlice(warnings), jsonStr(progress), nowMs(), status, nowMs(), id)
	if err != nil {
		return err
	}
	return pruneRunsExec(s.db, s.runHistoryLimit)
}

type sqlExecer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

// pruneRunsExec удаляет завершённые запуски сверх limit последних для каждого
// задания. Незавершённые запуски не удаляются.
func pruneRunsExec(e sqlExecer, limit int) error {
	if limit <= 0 {
		limit = defaultRunHistoryLimit
	}
	_, err := e.Exec(`DELETE FROM runs WHERE status IN ('published','failed','empty') AND id IN (
		SELECT id FROM (
			SELECT id, ROW_NUMBER() OVER (PARTITION BY job_id ORDER BY created_at DESC, id DESC) AS rn
			FROM runs WHERE status IN ('published','failed','empty')
		) WHERE rn > ?
	)`, limit)
	return err
}

// PruneRuns оставляет для каждого задания не более limit последних
// завершённых запусков.
func (s *Store) PruneRuns(limit int) error {
	return pruneRunsExec(s.db, limit)
}

// Optimize обновляет статистику планировщика SQLite (PRAGMA optimize).
func (s *Store) Optimize() error {
	_, err := s.db.Exec(`PRAGMA optimize`)
	return err
}

// CompactStore сжимает файл базы данных (VACUUM) и усекает WAL. Сервер
// при этом должен быть остановлен: VACUUM блокирует базу на всё время работы.
func CompactStore(dataDir string) error {
	if dataDir == "" {
		return errors.New("не указан каталог данных")
	}
	abs, err := filepath.Abs(dataDir)
	if err != nil {
		return err
	}
	dbPath := filepath.Join(abs, "remote-backup.db")
	if _, err := os.Stat(dbPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("база данных не найдена: %s", dbPath)
		}
		return err
	}
	st, err := OpenStore(abs)
	if err != nil {
		return err
	}
	defer st.Close()
	if _, err := st.db.Exec(`VACUUM`); err != nil {
		return err
	}
	if _, err := st.db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		return err
	}
	return st.Optimize()
}

// ---------- архивы ----------

const archiveCols = `id,client_id,job_id,run_id,type,base_archive_id,file_name,rel_path,size,sha256,manifest_sha256,file_count,created_at,published_at,published_seq`

func scanArchive(sc interface{ Scan(...any) error }) (*Archive, error) {
	var a Archive
	err := sc.Scan(&a.ID, &a.ClientID, &a.JobID, &a.RunID, &a.Type, &a.BaseArchiveID, &a.FileName, &a.RelPath, &a.Size, &a.SHA256, &a.ManifestSHA256, &a.FileCount, &a.CreatedAt, &a.PublishedAt, &a.PublishedSeq)
	if err != nil {
		return nil, err
	}
	return &a, nil
}

func (s *Store) GetArchive(id string) (*Archive, error) {
	a, err := scanArchive(s.db.QueryRow(`SELECT `+archiveCols+` FROM archives WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return a, err
}

func (s *Store) GetArchiveByRun(runID string) (*Archive, error) {
	a, err := scanArchive(s.db.QueryRow(`SELECT `+archiveCols+` FROM archives WHERE run_id=? ORDER BY published_at DESC LIMIT 1`, runID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return a, err
}

func (s *Store) UpdateUploadManifest(id, sha string) error {
	_, err := s.db.Exec(`UPDATE uploads SET manifest_sha256=?, updated_at=? WHERE id=?`, sha, nowMs(), id)
	return err
}

func (s *Store) ListActiveArchivesByJob(jobID string) ([]*Archive, error) {
	rows, err := s.db.Query(`SELECT `+archiveCols+` FROM archives WHERE job_id=? ORDER BY published_seq`, jobID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanArchives(rows)
}

type archiveCount struct {
	Full int
	Diff int
}

// ArchiveCountsByJob возвращает количество хранимых архивов каждого типа по
// заданиям.
func (s *Store) ArchiveCountsByJob() (map[string]archiveCount, error) {
	rows, err := s.db.Query(`SELECT job_id, type, COUNT(*) FROM archives GROUP BY job_id, type`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]archiveCount{}
	for rows.Next() {
		var jobID, typ string
		var n int
		if err := rows.Scan(&jobID, &typ, &n); err != nil {
			return nil, err
		}
		c := out[jobID]
		switch typ {
		case protocol.ArchiveFull:
			c.Full += n
		case protocol.ArchiveDiff:
			c.Diff += n
		}
		out[jobID] = c
	}
	return out, rows.Err()
}

func (s *Store) ListActiveArchivesByClient(clientID string) ([]*Archive, error) {
	rows, err := s.db.Query(`SELECT `+archiveCols+` FROM archives WHERE client_id=? ORDER BY published_at`, clientID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanArchives(rows)
}

// TotalActiveArchivesSize возвращает суммарный размер хранимых архивов всех
// клиентов в байтах.
func (s *Store) TotalActiveArchivesSize() (int64, error) {
	var total int64
	err := s.db.QueryRow(`SELECT COALESCE(SUM(size),0) FROM archives`).Scan(&total)
	return total, err
}

func scanArchives(rows *sql.Rows) ([]*Archive, error) {
	var out []*Archive
	for rows.Next() {
		a, err := scanArchive(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// ---------- загрузки ----------

const uploadCols = `id,client_id,run_id,archive_id,job_id,state,part_path,final_path,manifest_path,sha256,manifest_sha256,error,expected_size,committed_offset,created_at,updated_at`

func scanUpload(sc interface{ Scan(...any) error }) (*Upload, error) {
	var u Upload
	err := sc.Scan(&u.ID, &u.ClientID, &u.RunID, &u.ArchiveID, &u.JobID, &u.State, &u.PartPath, &u.FinalPath, &u.ManifestPath, &u.SHA256, &u.ManifestSHA256, &u.Error, &u.ExpectedSize, &u.CommittedOffset, &u.CreatedAt, &u.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return &u, nil
}

func (s *Store) CreateUpload(u *Upload) error {
	now := nowMs()
	u.CreatedAt, u.UpdatedAt = now, now
	_, err := s.db.Exec(`INSERT INTO uploads(id,client_id,run_id,archive_id,job_id,state,part_path,final_path,manifest_path,sha256,manifest_sha256,error,expected_size,committed_offset,created_at,updated_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		u.ID, u.ClientID, u.RunID, u.ArchiveID, u.JobID, u.State, u.PartPath, u.FinalPath, u.ManifestPath, u.SHA256, u.ManifestSHA256, u.Error, u.ExpectedSize, u.CommittedOffset, u.CreatedAt, u.UpdatedAt)
	return err
}

func (s *Store) GetUpload(id string) (*Upload, error) {
	u, err := scanUpload(s.db.QueryRow(`SELECT `+uploadCols+` FROM uploads WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return u, err
}

func (s *Store) UpdateUploadOffset(id string, offset int64) error {
	_, err := s.db.Exec(`UPDATE uploads SET committed_offset=?, updated_at=? WHERE id=?`, offset, nowMs(), id)
	return err
}

func (s *Store) SetUploadState(id, state, sha, manifestSHA, errMsg string) error {
	_, err := s.db.Exec(`UPDATE uploads SET state=?, sha256=CASE WHEN ?<>'' THEN ? ELSE sha256 END, manifest_sha256=CASE WHEN ?<>'' THEN ? ELSE manifest_sha256 END, error=?, updated_at=? WHERE id=?`,
		state, sha, sha, manifestSHA, manifestSHA, errMsg, nowMs(), id)
	return err
}

func (s *Store) ListUnfinishedUploads() ([]*Upload, error) {
	rows, err := s.db.Query(`SELECT ` + uploadCols + ` FROM uploads WHERE state IN ('receiving','uploaded','verified') ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Upload
	for rows.Next() {
		u, err := scanUpload(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// ErrNotFound возвращается, когда запрошенная запись не существует.
var ErrNotFound = errors.New("не найдено")

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
