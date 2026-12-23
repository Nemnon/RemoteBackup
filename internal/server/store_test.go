package server

import (
	"database/sql"
	"path/filepath"
	"testing"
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
