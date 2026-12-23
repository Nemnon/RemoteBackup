package server

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"remotebackup/internal/protocol"
)

func TestClientTempDirMigrationAndUpdate(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "remote-backup.db")
	// Имитируем базу прежней версии: таблица clients без колонки temp_dir.
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE clients (
		id TEXT PRIMARY KEY,
		name TEXT NOT NULL,
		os TEXT NOT NULL DEFAULT '',
		arch TEXT NOT NULL DEFAULT '',
		version TEXT NOT NULL DEFAULT '',
		hostname TEXT NOT NULL DEFAULT '',
		roots_json TEXT NOT NULL DEFAULT '[]',
		enabled INTEGER NOT NULL DEFAULT 1,
		created_at INTEGER NOT NULL,
		last_seen_at INTEGER NOT NULL DEFAULT 0,
		last_poll_at INTEGER NOT NULL DEFAULT 0,
		last_error TEXT NOT NULL DEFAULT '',
		online INTEGER NOT NULL DEFAULT 0
	)`); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO clients(id,name,created_at) VALUES('c-old','old',1)`); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	st, err := OpenStore(dir)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer st.Close()
	c, err := st.GetClient("c-old")
	if err != nil {
		t.Fatalf("GetClient: %v", err)
	}
	if c.TempDir != "" {
		t.Fatalf("temp_dir старой записи = %q, ожидалась пустая строка", c.TempDir)
	}
	if err := st.UpdateClient(c.ID, c.Name, true, `D:\BackupTemp`); err != nil {
		t.Fatalf("UpdateClient: %v", err)
	}
	c, err = st.GetClient(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if c.TempDir != `D:\BackupTemp` {
		t.Fatalf("temp_dir = %q, ожидался D:\\BackupTemp", c.TempDir)
	}
	if err := st.UpdateClient(c.ID, c.Name, true, ""); err != nil {
		t.Fatal(err)
	}
	c, _ = st.GetClient(c.ID)
	if c.TempDir != "" {
		t.Fatalf("temp_dir не очищен: %q", c.TempDir)
	}
}

func TestRunHistoryRotationKeepsLastFinishedPerJob(t *testing.T) {
	st, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer st.Close()
	st.runHistoryLimit = 3
	c, err := st.CreateClient("client")
	if err != nil {
		t.Fatal(err)
	}
	newJob := func(name string) *Job {
		j := &Job{ClientID: c.ID, Name: name, Folders: []string{"C:/data"}, Schedule: "0 0 1 1 *", MaxFull: 2, MaxDiff: 3, Enabled: true}
		if err := st.CreateJob(j); err != nil {
			t.Fatal(err)
		}
		return j
	}
	job1, job2 := newJob("j1"), newJob("j2")
	newRun := func(jobID, status string, created int64) *Run {
		r := &Run{ClientID: c.ID, JobID: jobID, Trigger: "manual", Status: status, Type: "full", CreatedAt: created}
		if err := st.CreateRun(r); err != nil {
			t.Fatal(err)
		}
		return r
	}
	for i := int64(1); i <= 5; i++ {
		newRun(job1.ID, "published", i)
	}
	// Незавершённый запуск не считается в лимите и не удаляется.
	active := newRun(job1.ID, "running", 10)
	// Другое задание не затрагивается ротацией истории первого.
	keep2a, keep2b := newRun(job2.ID, "published", 1), newRun(job2.ID, "failed", 2)

	last := newRun(job1.ID, "running", 20)
	if err := st.FinishRun(last.ID, "failed", protocol.PhaseError, "ошибка", nil, protocol.RunProgress{}); err != nil {
		t.Fatalf("FinishRun: %v", err)
	}

	runs, err := st.ListRunSummariesByJob(job1.ID, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 4 {
		t.Fatalf("запусков job1 после ротации: %d (%+v)", len(runs), runs)
	}
	got := map[string]bool{}
	for _, r := range runs {
		got[r.ID] = true
	}
	if !got[last.ID] || !got[active.ID] {
		t.Fatalf("потеряны новый или активный запуск: %+v", runs)
	}
	runs2, err := st.ListRunSummariesByJob(job2.ID, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs2) != 2 || (runs2[0].ID != keep2b.ID && runs2[1].ID != keep2b.ID) || (runs2[0].ID != keep2a.ID && runs2[1].ID != keep2a.ID) {
		t.Fatalf("запуски job2 изменились: %+v", runs2)
	}
	// В job1 остались 3 последних завершённых (created_at 20, 5, 4) и активный.
	var n int
	_ = st.QueryRow(`SELECT COUNT(*) FROM runs WHERE job_id=? AND status IN ('published','failed','empty') AND created_at IN (1,2,3)`, job1.ID).Scan(&n)
	if n != 0 {
		t.Fatalf("старые завершённые запуски не удалены: %d", n)
	}
}

func TestMigrationDropsArchivesDeletedAt(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "remote-backup.db")
	// Старая база: archives с колонкой deleted_at и индексом по ней.
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE archives (
		id TEXT PRIMARY KEY, client_id TEXT NOT NULL, job_id TEXT NOT NULL, run_id TEXT NOT NULL,
		type TEXT NOT NULL, base_archive_id TEXT NOT NULL DEFAULT '', file_name TEXT NOT NULL,
		rel_path TEXT NOT NULL, size INTEGER NOT NULL, sha256 TEXT NOT NULL DEFAULT '',
		manifest_sha256 TEXT NOT NULL DEFAULT '', file_count INTEGER NOT NULL DEFAULT 0,
		created_at INTEGER NOT NULL, published_at INTEGER NOT NULL DEFAULT 0,
		deleted_at INTEGER NOT NULL DEFAULT 0, published_seq INTEGER NOT NULL DEFAULT 0
	)`); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE INDEX archives_job_active ON archives(job_id, deleted_at)`); err != nil {
		db.Close()
		t.Fatal(err)
	}
	ins := `INSERT INTO archives(id,client_id,job_id,run_id,type,file_name,rel_path,size,created_at,deleted_at,published_seq) VALUES(?,?,?,?,?,?,?,?,?,?,?)`
	if _, err := db.Exec(ins, "a-old", "c1", "j1", "r1", "full", "old.rbz", "old.rbz", 10, 1, 2, 1); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if _, err := db.Exec(ins, "a-live", "c1", "j1", "r2", "full", "live.rbz", "live.rbz", 10, 2, 0, 2); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	st, err := OpenStore(dir)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	has, err := hasColumn(st.db, "archives", "deleted_at")
	if err != nil {
		t.Fatal(err)
	}
	if has {
		t.Fatal("колонка archives.deleted_at не удалена")
	}
	var n int
	if err := st.QueryRow(`SELECT COUNT(*) FROM archives WHERE id='a-old'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("помеченная строка осталась: n=%d err=%v", n, err)
	}
	if err := st.QueryRow(`SELECT COUNT(*) FROM archives WHERE id='a-live'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("активная строка потеряна: n=%d err=%v", n, err)
	}
	if err := st.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name='archives_job_active'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("индекс archives_job_active остался: n=%d err=%v", n, err)
	}
	if _, err := st.ListActiveArchivesByJob("j1"); err != nil {
		t.Fatalf("запрос архивов после миграции: %v", err)
	}
	st.Close()

	// Повторное открытие мигрированной базы безопасно.
	st2, err := OpenStore(dir)
	if err != nil {
		t.Fatalf("повторный OpenStore: %v", err)
	}
	defer st2.Close()
	if err := st2.QueryRow(`SELECT COUNT(*) FROM archives WHERE id='a-live'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("после повторного открытия: n=%d err=%v", n, err)
	}
}

func TestCompactStoreShrinksDatabase(t *testing.T) {
	dir := t.TempDir()
	if err := CompactStore(dir); err == nil {
		t.Fatal("ожидалась ошибка: базы данных ещё нет")
	}
	st, err := OpenStore(dir)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	c, err := st.CreateClient("client")
	if err != nil {
		t.Fatal(err)
	}
	j := &Job{ClientID: c.ID, Name: "j", Folders: []string{"C:/data"}, Schedule: "0 0 1 1 *", MaxFull: 2, MaxDiff: 3, Enabled: true}
	if err := st.CreateJob(j); err != nil {
		t.Fatal(err)
	}
	msg := strings.Repeat("ошибка ", 200)
	for i := 0; i < 300; i++ {
		r := &Run{ClientID: c.ID, JobID: j.ID, Trigger: "manual", Status: "failed", Error: msg, CreatedAt: int64(i + 1)}
		if err := st.CreateRun(r); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.PruneRuns(1); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(dir, "remote-backup.db")
	before, err := os.Stat(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := CompactStore(dir); err != nil {
		t.Fatalf("CompactStore: %v", err)
	}
	after, err := os.Stat(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if after.Size() >= before.Size() {
		t.Fatalf("размер базы не уменьшился: %d -> %d", before.Size(), after.Size())
	}
	st2, err := OpenStore(dir)
	if err != nil {
		t.Fatalf("OpenStore после сжатия: %v", err)
	}
	defer st2.Close()
	runs, err := st2.ListRunSummariesByJob(j.ID, 10)
	if err != nil || len(runs) != 1 {
		t.Fatalf("данные после сжатия: runs=%d err=%v", len(runs), err)
	}
}
