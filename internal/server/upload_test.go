package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"

	"remotebackup/internal/archive"
	"remotebackup/internal/manifest"
	"remotebackup/internal/protocol"
)

func testServer(t *testing.T, dataDir string) *Server {
	t.Helper()
	s, err := New(Config{
		WebAddr: "127.0.0.1:0", AgentAddr: "127.0.0.1:0", DataDir: dataDir,
		AdminPassword: "pw", PollInterval: 50 * time.Millisecond,
		Log: log.New(io.Discard, "", 0),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return s
}

type uploadFixture struct {
	srv     *Server
	client  *Client
	job     *Job
	run     *Run
	up      *Upload
	archive []byte
	files   []manifest.Entry
	sha     string
}

// failingReader отдаёт failAfter байт, а затем возвращает ошибку, имитируя
// обрыв сетевого соединения посреди потоковой загрузки.
type failingReader struct {
	data      []byte
	off       int
	failAfter int
}

func (r *failingReader) Read(p []byte) (int, error) {
	if r.off >= r.failAfter {
		return 0, io.ErrUnexpectedEOF
	}
	remain := r.failAfter - r.off
	if remain > len(r.data)-r.off {
		remain = len(r.data) - r.off
	}
	if remain > len(p) {
		remain = len(p)
	}
	n := copy(p, r.data[r.off:r.off+remain])
	r.off += n
	return n, nil
}

func sha256Hex(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func newFixture(t *testing.T, s *Server, maxFull, maxDiff int) *uploadFixture {
	t.Helper()
	c, err := s.store.CreateClient("client")
	if err != nil {
		t.Fatal(err)
	}
	// Клиент в тестовой обвязке — машина Windows; ключи приводятся к нижнему регистру.
	if err := s.store.UpdateClientHello(c.ID, "windows", "386", "test", "host", "127.0.0.1", []protocol.Root{{Path: "C:/", Label: "C:/"}}); err != nil {
		t.Fatal(err)
	}
	c, _ = s.store.GetClient(c.ID)
	job := &Job{ClientID: c.ID, Name: "job", Folders: []string{"C:/data"}, Schedule: "0 0 1 1 *", Preset: "fast", MaxFull: maxFull, MaxDiff: maxDiff, Enabled: true}
	if err := s.store.CreateJob(job); err != nil {
		t.Fatal(err)
	}
	return &uploadFixture{srv: s, client: c, job: job}
}

func (f *uploadFixture) newRun(t *testing.T, typ string, baseID string) (*Run, *Upload) {
	t.Helper()
	aid := newID("a")
	run := &Run{ID: newID("r"), ClientID: f.client.ID, JobID: f.job.ID, Trigger: "manual", Status: "upload_pending",
		Type: typ, ArchiveID: aid, BaseArchiveID: baseID, ParamsJSON: "{}", ProgressJSON: "{}", WarningsJSON: "[]", CreatedAt: nowMs()}
	if err := f.srv.store.CreateRun(run); err != nil {
		t.Fatal(err)
	}
	uid := newID("u")
	rel := archiveRelPath(f.client.ID, f.job.ID, aid, typ, time.Now())
	up := &Upload{
		ID: uid, ClientID: f.client.ID, RunID: run.ID, ArchiveID: aid, JobID: f.job.ID, State: "receiving",
		PartPath: filepath.Join(f.srv.uploadsDir, uid+".part"), ManifestPath: filepath.Join(f.srv.uploadsDir, uid+".manifest.json.gz"),
		FinalPath: filepath.Join(f.srv.archivesDir, filepath.FromSlash(rel)), ExpectedSize: -1,
	}
	if err := f.srv.store.CreateUpload(up); err != nil {
		t.Fatal(err)
	}
	if err := f.srv.store.UpdateRunUploadID(run.ID, uid, "upload_pending"); err != nil {
		t.Fatal(err)
	}
	run.UploadID = uid
	f.run = run
	f.up = up
	return run, up
}

// stage сохраняет байты архива, манифест и хеши для текущей загрузки так, как
// если бы клиент уже загрузил всё содержимое и манифест.
func (f *uploadFixture) stage(t *testing.T, up *Upload, archive []byte, entries []manifest.Entry) string {
	t.Helper()
	if err := os.WriteFile(up.PartPath, archive, 0644); err != nil {
		t.Fatal(err)
	}
	if err := manifest.WriteGzip(up.ManifestPath, entries); err != nil {
		t.Fatal(err)
	}
	manBytes, _ := os.ReadFile(up.ManifestPath)
	sha := sha256Hex(archive)
	mSha := sha256Hex(manBytes)
	if _, err := f.srv.store.Exec(`UPDATE uploads SET expected_size=?, committed_offset=?, sha256=?, manifest_sha256=? WHERE id=?`,
		len(archive), len(archive), sha, mSha, up.ID); err != nil {
		t.Fatal(err)
	}
	up.ExpectedSize = int64(len(archive))
	up.CommittedOffset = int64(len(archive))
	up.SHA256 = sha
	up.ManifestSHA256 = mSha
	return sha
}

func (f *uploadFixture) entry(rel, dirEntry string, content []byte) manifest.Entry {
	canon := "C:/data/" + rel
	entry := "C_data/" + rel
	if dirEntry != "" {
		entry = dirEntry
	}
	return manifest.Entry{Path: canon, Entry: entry, Size: int64(len(content)), MtimeNs: nowMs() * 1e6, SHA256: sha256Hex(content)}
}

func (f *uploadFixture) req(method, path string, body io.Reader, hdr map[string]string) *http.Request {
	var r *http.Request
	if body == nil {
		r = httptest.NewRequest(method, path, nil)
	} else {
		r = httptest.NewRequest(method, path, body)
	}
	// Клиент подтверждает личность назначенным сервером идентификатором (без токена).
	r.Header.Set(clientIDHeader, f.client.ID)
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	return r
}

func (f *uploadFixture) do(t *testing.T, method, path string, body io.Reader, hdr map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	f.srv.agentHTTPHandler().ServeHTTP(rec, f.req(method, path, body, hdr))
	return rec
}

func (f *uploadFixture) complete(t *testing.T, up *Upload, sha string, size int64) *httptest.ResponseRecorder {
	t.Helper()
	b, _ := json.Marshal(protocol.CompleteRequest{SHA256: sha, Size: size})
	return f.do(t, "POST", "/agent/upload/"+up.ID+"/complete", bytes.NewReader(b), map[string]string{"Content-Type": "application/json"})
}

type testArchiveFile struct {
	rel     string
	content []byte
	mtimeNs int64
}

// buildArchive собирает настоящий архив v3 и возвращает его байты и записи
// манифеста с диапазонами.
func (f *uploadFixture) buildArchive(t *testing.T, files []testArchiveFile) ([]byte, []manifest.Entry) {
	t.Helper()
	tmp := t.TempDir()
	sorted := append([]testArchiveFile(nil), files...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].rel < sorted[j].rel })
	sources := make([]archive.Source, 0, len(sorted))
	for i, file := range sorted {
		fsPath := filepath.Join(tmp, fmt.Sprintf("f%d", i))
		if err := os.WriteFile(fsPath, file.content, 0644); err != nil {
			t.Fatal(err)
		}
		mtime := file.mtimeNs
		if mtime == 0 {
			mtime = nowMs() * 1e6
		}
		sources = append(sources, archive.Source{
			FSPath: fsPath,
			Entry: manifest.Entry{
				Path: "C:/data/" + file.rel, Entry: "C_data/" + file.rel,
				Size: int64(len(file.content)), MtimeNs: mtime,
				SHA256: sha256Hex(file.content), Mode: 0644,
			},
		})
	}
	archivePath := filepath.Join(tmp, "a.rbz")
	res, err := archive.WriteFile(context.Background(), archivePath, sources, archive.WriteOptions{
		Preset: archive.PresetFast, Workers: 1, BlockSize: 1 << 20,
	}, nil)
	if err != nil {
		t.Fatalf("сборка тестового архива: %v", err)
	}
	data, err := os.ReadFile(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	return data, res.Entries
}

func (f *uploadFixture) publishFull(t *testing.T, contents map[string]string) (*Archive, *Upload) {
	t.Helper()
	run, up := f.newRun(t, protocol.ArchiveFull, "")
	rels := make([]string, 0, len(contents))
	for rel := range contents {
		rels = append(rels, rel)
	}
	sort.Strings(rels)
	files := make([]testArchiveFile, 0, len(rels))
	for _, rel := range rels {
		files = append(files, testArchiveFile{rel: rel, content: []byte(contents[rel])})
	}
	data, entries := f.buildArchive(t, files)
	sha := f.stage(t, up, data, entries)
	rec := f.complete(t, up, sha, int64(len(data)))
	if rec.Code != http.StatusOK {
		t.Fatalf("завершение: %d %s", rec.Code, rec.Body.String())
	}
	a, err := f.srv.store.GetArchiveByRun(run.ID)
	if err != nil {
		t.Fatalf("архив по запуску: %v", err)
	}
	return a, up
}

func (f *uploadFixture) setVerified(t *testing.T, up *Upload, sha string) {
	t.Helper()
	if err := f.srv.store.SetUploadState(up.ID, "verified", sha, up.ManifestSHA256, ""); err != nil {
		t.Fatal(err)
	}
}

func TestUploadResumeConflictCompleteIdempotent(t *testing.T) {
	s := testServer(t, t.TempDir())
	defer s.Close()
	f := newFixture(t, s, 2, 2)
	run, up := f.newRun(t, protocol.ArchiveFull, "")
	f.stage(t, up, []byte("placeholder"), nil)
	// Сбрасываем сеанс в пустой receiving для потокового теста.
	if err := os.Remove(up.PartPath); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	data := bytes.Repeat([]byte("0123456789abcdef"), (20<<20)/16)
	data = append(data, []byte("tail-bytes")...)
	size := int64(len(data))
	if _, err := s.store.Exec(`UPDATE uploads SET expected_size=?, committed_offset=0, sha256=?, manifest_sha256='' WHERE id=?`, size, sha256Hex(data), up.ID); err != nil {
		t.Fatal(err)
	}
	up.ExpectedSize = size
	up.CommittedOffset = 0
	up.SHA256 = sha256Hex(data)

	// 1. Прерванный запрос: тело отдаёт ошибку после 9 МиБ (> DefaultChunk 8 МиБ).
	cut := 9<<20 + 123
	rec := f.do(t, "PUT", "/agent/upload/"+up.ID+"?offset=0", &failingReader{data: data, failAfter: cut}, nil)
	if rec.Code == http.StatusOK {
		t.Fatalf("прерванная загрузка неожиданно завершилась успешно: %s", rec.Body.String())
	}
	stored, _ := s.store.GetUpload(up.ID)
	if stored.CommittedOffset != 8<<20 {
		t.Fatalf("подтверждённое смещение после обрыва = %d, ожидалось 8 МиБ", stored.CommittedOffset)
	}
	fi, _ := os.Stat(up.PartPath)
	if fi.Size() != 8<<20 {
		t.Fatalf("размер .part = %d, ожидалось усечение до 8 МиБ", fi.Size())
	}

	// 2. Статус сообщает подтверждённое смещение.
	rec = f.do(t, "GET", "/agent/upload/"+up.ID+"/status", nil, nil)
	if rec.Code != 200 {
		t.Fatalf("status: %d %s", rec.Code, rec.Body.String())
	}
	var st protocol.UploadStatusResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &st)
	if st.Offset != 8<<20 || st.ExpectedSize != size || st.State != "receiving" {
		t.Fatalf("status = %+v", st)
	}

	// 3. Устаревшее смещение (0) отклоняется с 409 и подтверждённым смещением.
	rec = f.do(t, "PUT", "/agent/upload/"+up.ID+"?offset=0", bytes.NewReader(data), nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("устаревшее смещение: %d %s", rec.Code, rec.Body.String())
	}
	var ue protocol.UploadError
	_ = json.Unmarshal(rec.Body.Bytes(), &ue)
	if ue.Code != "offset_mismatch" || ue.Offset != 8<<20 {
		t.Fatalf("тело конфликта = %+v", ue)
	}

	// 4. Возобновление с подтверждённого смещения оставшимися байтами.
	rec = f.do(t, "PUT", fmt.Sprintf("/agent/upload/%s?offset=%d", up.ID, 8<<20), bytes.NewReader(data[8<<20:]), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("возобновление: %d %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Offset int64 `json:"offset"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if out.Offset != size {
		t.Fatalf("итоговое смещение = %d, ожидалось %d", out.Offset, size)
	}

	// 5. Идемпотентный повтор устаревшего диапазона возвращает подтверждённое смещение.
	rec = f.do(t, "PUT", fmt.Sprintf("/agent/upload/%s?offset=%d", up.ID, 8<<20), bytes.NewReader(data[8<<20:]), nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("повторный запрос: %d %s", rec.Code, rec.Body.String())
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &ue)
	if ue.Offset != size {
		t.Fatalf("смещение в повторном запросе = %d, ожидалось %d", ue.Offset, size)
	}

	// 6. Избыточные данные отклоняются и не сдвигают подтверждённое смещение.
	rec = f.do(t, "PUT", fmt.Sprintf("/agent/upload/%s?offset=%d", up.ID, size), bytes.NewReader([]byte("more")), nil)
	if rec.Code != http.StatusBadRequest && rec.Code != http.StatusConflict {
		t.Fatalf("избыточные данные: %d %s", rec.Code, rec.Body.String())
	}
	stored, _ = s.store.GetUpload(up.ID)
	if stored.CommittedOffset != size {
		t.Fatalf("смещение изменилось после избыточного запроса: %d", stored.CommittedOffset)
	}

	// 7. Манифест: неверный хеш отклоняется, верный принимается.
	entries := []manifest.Entry{
		f.entry("a.txt", "", []byte("content-a")),
		f.entry("sub/b.txt", "C_data/sub/b.txt", []byte("content-b")),
	}
	manPath := up.ManifestPath
	if err := manifest.WriteGzip(manPath, entries); err != nil {
		t.Fatal(err)
	}
	manBytes, _ := os.ReadFile(manPath)
	manSHA := sha256Hex(manBytes)
	rec = f.do(t, "PUT", "/agent/upload/"+up.ID+"/manifest", bytes.NewReader(manBytes), map[string]string{"X-Manifest-SHA256": strings.Repeat("0", 64)})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("неверный хеш манифеста: %d %s", rec.Code, rec.Body.String())
	}
	rec = f.do(t, "PUT", "/agent/upload/"+up.ID+"/manifest", bytes.NewReader(manBytes), map[string]string{"X-Manifest-SHA256": manSHA})
	if rec.Code != http.StatusOK {
		t.Fatalf("манифест: %d %s", rec.Code, rec.Body.String())
	}

	// 8. Complete: сначала с неверным хешем -> 422, запуск failed, ничего не видно.
	rec = f.complete(t, up, sha256Hex([]byte("something else")), size)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("complete с неверным хешем: %d %s", rec.Code, rec.Body.String())
	}
	if _, err := s.store.GetArchiveByRun(run.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("архив не должен существовать после ошибки целостности: %v", err)
	}
	if _, err := os.Stat(up.PartPath); !os.IsNotExist(err) {
		t.Fatalf("файл .part неудавшейся загрузки не удалён: %v", err)
	}
	if got, _ := s.TreeChildren(f.client.ID, ""); len(got) != 0 {
		t.Fatalf("неудавшаяся загрузка видна в индексе: %+v", got)
	}
}

func TestUploadCompletePublishIdempotentAndIndex(t *testing.T) {
	s := testServer(t, t.TempDir())
	defer s.Close()
	f := newFixture(t, s, 2, 2)
	run, up := f.newRun(t, protocol.ArchiveFull, "")
	contents, entries := f.buildArchive(t, []testArchiveFile{
		{rel: "a.txt", content: []byte("hello")},
		{rel: "sub/b.txt", content: []byte("world")},
	})
	sha := f.stage(t, up, contents, entries)

	rec := f.complete(t, up, sha, int64(len(contents)))
	if rec.Code != http.StatusOK {
		t.Fatalf("завершение: %d %s", rec.Code, rec.Body.String())
	}
	var cr protocol.CompleteResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &cr)
	if cr.Status != "published" {
		t.Fatalf("ответ complete: %+v", cr)
	}
	// Итоговый файл перемещён в archives/, временный файл манифеста удалён.
	if fi, err := os.Stat(up.FinalPath); err != nil || fi.Size() != int64(len(contents)) {
		t.Fatalf("итоговый архив: %v size=%v", err, fi)
	}
	if _, err := os.Stat(up.PartPath); !os.IsNotExist(err) {
		t.Fatalf("файл .part всё ещё существует: %v", err)
	}
	if _, err := os.Stat(up.ManifestPath); !os.IsNotExist(err) {
		t.Fatalf("временный файл манифеста всё ещё существует: %v", err)
	}
	gotRun, _ := s.store.GetRun(run.ID)
	if gotRun.Status != "published" {
		t.Fatalf("статус запуска = %s", gotRun.Status)
	}
	arch, err := s.store.GetArchiveByRun(run.ID)
	if err != nil || arch.FileCount != 2 || arch.Size != int64(len(contents)) {
		t.Fatalf("строка архива: %+v err=%v", arch, err)
	}

	// Повторный complete (ответ потерян): идемпотентный успех, второй архив не создаётся.
	rec = f.complete(t, up, sha, int64(len(contents)))
	if rec.Code != http.StatusOK {
		t.Fatalf("повторный complete: %d %s", rec.Code, rec.Body.String())
	}
	var count int
	_ = s.store.QueryRow(`SELECT COUNT(*) FROM archives WHERE job_id=?`, f.job.ID).Scan(&count)
	if count != 1 {
		t.Fatalf("дублирующиеся строки архивов: %d", count)
	}
	// Повторный complete не должен дублировать и строки индекса.
	_ = s.store.QueryRow(`SELECT COUNT(*) FROM files WHERE archive_id=?`, up.ArchiveID).Scan(&count)
	if count != 2 {
		t.Fatalf("строки файлов: %d", count)
	}
	// Дерево: верхний уровень — каталог C:, затем data, затем a.txt и sub.
	roots, err := s.TreeChildren(f.client.ID, "")
	if err != nil || len(roots) != 1 || roots[0].Key != "c:/" {
		t.Fatalf("корни дерева: %+v err=%v", roots, err)
	}
	children, _ := s.TreeChildren(f.client.ID, "c:/data")
	if len(children) != 2 {
		t.Fatalf("дочерние элементы C:/data: %+v", children)
	}
	sub, _ := s.TreeChildren(f.client.ID, "c:/data/sub")
	if len(sub) != 1 || sub[0].Name != "b.txt" || sub[0].Versions != 1 {
		t.Fatalf("дочерние элементы sub: %+v", sub)
	}
	// Поиск без учёта регистра использует ключ Windows.
	vers, path, err := s.FileVersions(f.client.ID, "C:/Data/A.TXT")
	if err != nil || len(vers) != 1 || path != "C:/data/a.txt" {
		t.Fatalf("версии: %+v path=%q err=%v", vers, path, err)
	}
	if vers[0].JobID != f.job.ID || vers[0].ArchiveID != up.ArchiveID || vers[0].ArchiveType != "full" {
		t.Fatalf("данные версии: %+v", vers[0])
	}
	// Поиск по имени и по пути без учёта регистра для Windows-клиента.
	res, _ := s.SearchFiles(f.client.ID, "B.TXT", 10)
	if len(res) != 1 || res[0].Name != "b.txt" || len(res[0].Jobs) != 1 {
		t.Fatalf("поиск: %+v", res)
	}
	res, _ = s.SearchFiles(f.client.ID, "data/sub", 10)
	if len(res) != 1 {
		t.Fatalf("поиск по пути: %+v", res)
	}
	// Другой клиент не может скачать эту версию.
	vers2, _, _ := s.FileVersions(f.client.ID, "c:/data/a.txt")
	if len(vers2) != 1 {
		t.Fatalf("версии a: %+v", vers2)
	}
	other, _ := s.store.CreateClient("other")
	if _, err := s.lookupVersionForDownload(other.ID, vers2[0].VersionID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("поиск версии другого клиента должен завершиться ошибкой, получено %v", err)
	}
}

func TestUploadManifestTampering(t *testing.T) {
	s := testServer(t, t.TempDir())
	defer s.Close()
	f := newFixture(t, s, 2, 2)
	_, up := f.newRun(t, protocol.ArchiveFull, "")
	data, entries := f.buildArchive(t, []testArchiveFile{{rel: "a.txt", content: []byte("a")}})
	sha := f.stage(t, up, data, entries)
	// Подменяем манифест после записи его хеша.
	if err := os.WriteFile(up.ManifestPath, []byte("garbage"), 0644); err != nil {
		t.Fatal(err)
	}
	rec := f.complete(t, up, sha, int64(len(data)))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("подменённый манифест: %d %s", rec.Code, rec.Body.String())
	}
	if _, err := s.store.GetArchiveByRun(f.run.ID); !errors.Is(err, ErrNotFound) {
		t.Fatal("архив опубликован, несмотря на подмену манифеста")
	}
}

func TestUploadManifestAcceptsNegativeMtime(t *testing.T) {
	s := testServer(t, t.TempDir())
	defer s.Close()
	f := newFixture(t, s, 2, 2)
	run, up := f.newRun(t, protocol.ArchiveFull, "")
	const oldMtime = -315619200000000000 // 1960-01-01
	data, entries := f.buildArchive(t, []testArchiveFile{{rel: "old.txt", content: []byte("archive-bytes"), mtimeNs: oldMtime}})
	e := entries[0]
	sha := f.stage(t, up, data, entries)
	rec := f.complete(t, up, sha, int64(len(data)))
	if rec.Code != http.StatusOK {
		t.Fatalf("манифест с датой до 1970 года отклонён: %d %s", rec.Code, rec.Body.String())
	}
	vers, _, err := s.FileVersions(f.client.ID, "c:/data/old.txt")
	if err != nil || len(vers) != 1 {
		t.Fatalf("версии файла: %v, ошибка: %v", vers, err)
	}
	if vers[0].MtimeNs != e.MtimeNs {
		t.Fatalf("mtime версии = %d, ожидалось %d", vers[0].MtimeNs, e.MtimeNs)
	}
	if _, err := s.store.GetArchiveByRun(run.ID); err != nil {
		t.Fatalf("архив не опубликован: %v", err)
	}
}

func TestUploadManifestNegativeSizeRejected(t *testing.T) {
	s := testServer(t, t.TempDir())
	defer s.Close()
	f := newFixture(t, s, 2, 2)
	_, up := f.newRun(t, protocol.ArchiveFull, "")
	data, entries := f.buildArchive(t, []testArchiveFile{{rel: "a.txt", content: []byte("archive-bytes")}})
	entries[0].Size = -1
	sha := f.stage(t, up, data, entries)
	rec := f.complete(t, up, sha, int64(len(data)))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("манифест с отрицательным размером: %d %s", rec.Code, rec.Body.String())
	}
	if _, err := s.store.GetArchiveByRun(f.run.ID); !errors.Is(err, ErrNotFound) {
		t.Fatal("архив опубликован с отрицательным размером файла")
	}
}

func TestUploadManifestPathTraversalRejected(t *testing.T) {
	s := testServer(t, t.TempDir())
	defer s.Close()
	f := newFixture(t, s, 2, 2)
	_, up := f.newRun(t, protocol.ArchiveFull, "")
	data, entries := f.buildArchive(t, []testArchiveFile{{rel: "a.txt", content: []byte("a")}})
	entries[0].Path = "C:/data/../../etc/passwd"
	sha := f.stage(t, up, data, entries)
	rec := f.complete(t, up, sha, int64(len(data)))
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("манифест с обходом каталогов: %d %s", rec.Code, rec.Body.String())
	}
	if _, err := s.store.GetArchiveByRun(f.run.ID); !errors.Is(err, ErrNotFound) {
		t.Fatal("архив опубликован с некорректным путём в манифесте")
	}
}

// failingPartFile возвращает ENOSPC при записи после allow/limit байт.
type failingPartFile struct {
	f      *os.File
	allow  int64
	limit  int64 // если >0, записи, выходящие за limit, завершаются ENOSPC
	opened bool
}

func (p *failingPartFile) WriteAt(b []byte, off int64) (int, error) {
	if p.limit > 0 && off+int64(len(b)) > p.limit {
		return 0, &os.PathError{Op: "write", Path: p.f.Name(), Err: syscall.ENOSPC}
	}
	return p.f.WriteAt(b, off)
}
func (p *failingPartFile) Truncate(n int64) error { return p.f.Truncate(n) }
func (p *failingPartFile) Sync() error            { return p.f.Sync() }
func (p *failingPartFile) Close() error           { return p.f.Close() }

func TestUploadDiskFullThenResume(t *testing.T) {
	s := testServer(t, t.TempDir())
	defer s.Close()
	f := newFixture(t, s, 2, 2)
	_, up := f.newRun(t, protocol.ArchiveFull, "")
	data := bytes.Repeat([]byte("x"), 600*1024)
	if _, err := s.store.Exec(`UPDATE uploads SET expected_size=?, sha256=? WHERE id=?`, len(data), sha256Hex(data), up.ID); err != nil {
		t.Fatal(err)
	}
	up.ExpectedSize = int64(len(data))
	orig := s.partOpener
	s.partOpener = func(path string) (partFile, error) {
		fh, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0644)
		if err != nil {
			return nil, err
		}
		return &failingPartFile{f: fh, limit: 100 * 1024}, nil
	}
	rec := f.do(t, "PUT", "/agent/upload/"+up.ID+"?offset=0", bytes.NewReader(data), nil)
	if rec.Code != http.StatusInsufficientStorage {
		t.Fatalf("статус при заполненном диске = %d, тело=%s", rec.Code, rec.Body.String())
	}
	var ue protocol.UploadError
	_ = json.Unmarshal(rec.Body.Bytes(), &ue)
	if ue.Code != "no_space" || ue.Offset != 0 || !strings.Contains(strings.ToLower(ue.Error), "места на диске") {
		t.Fatalf("тело ошибки заполненного диска = %+v", ue)
	}
	// Подтверждённое смещение остаётся 0, частичные байты отброшены; сеанс
	// по-прежнему пригоден для продолжения, а не переведён в failed.
	stored, _ := s.store.GetUpload(up.ID)
	if stored.CommittedOffset != 0 || stored.State != "receiving" {
		t.Fatalf("после заполнения диска: %+v", stored)
	}
	if fi, err := os.Stat(up.PartPath); err != nil || fi.Size() != 0 {
		t.Fatalf("файл .part после заполнения диска: %v size=%v", err, fi)
	}
	// Ошибка фатальна для клиента, только если сервер продолжает падать; как
	// только место освободилось, тот же сеанс продолжается с нуля.
	s.partOpener = orig
	rec = f.do(t, "PUT", "/agent/upload/"+up.ID+"?offset=0", bytes.NewReader(data), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("возобновление после освобождения места: %d %s", rec.Code, rec.Body.String())
	}
	stored, _ = s.store.GetUpload(up.ID)
	if stored.CommittedOffset != int64(len(data)) {
		t.Fatalf("подтверждено после повтора = %d", stored.CommittedOffset)
	}
	// Complete всё ещё не проходит проверку целостности (манифест не загружен)
	// и возвращает понятную ошибку вместо публикации.
	rec = f.complete(t, up, sha256Hex(data), int64(len(data)))
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "манифест") {
		t.Fatalf("complete без манифеста: %d %s", rec.Code, rec.Body.String())
	}
}

func TestUploadOpenDiskFull(t *testing.T) {
	s := testServer(t, t.TempDir())
	defer s.Close()
	f := newFixture(t, s, 2, 2)
	_, up := f.newRun(t, protocol.ArchiveFull, "")
	s.partOpener = func(path string) (partFile, error) {
		return nil, &os.PathError{Op: "open", Path: path, Err: syscall.ENOSPC}
	}
	rec := f.do(t, "PUT", "/agent/upload/"+up.ID+"?offset=0", bytes.NewReader([]byte("abc")), nil)
	if rec.Code != http.StatusInsufficientStorage {
		t.Fatalf("заполненный диск при открытии: %d %s", rec.Code, rec.Body.String())
	}
}

func TestPublishCrashRecoveryPartExists(t *testing.T) {
	dir := t.TempDir()
	s := testServer(t, dir)
	f := newFixture(t, s, 2, 2)
	_, up := f.newRun(t, protocol.ArchiveFull, "")
	data, entries := f.buildArchive(t, []testArchiveFile{{rel: "a.txt", content: []byte("a")}})
	sha := f.stage(t, up, data, entries)
	// Состояние как после того, как complete проверил хеши, но до publishArchive.
	f.setVerified(t, up, sha)
	_ = s.store.Close()

	s2 := testServer(t, dir)
	defer s2.Close()
	a, err := s2.store.GetArchiveByRun(f.run.ID)
	if err != nil {
		t.Fatalf("архив не опубликован восстановлением: %v", err)
	}
	if a.FileCount != 1 || a.ID != up.ArchiveID {
		t.Fatalf("восстановленный архив: %+v", a)
	}
	if fi, err := os.Stat(up.FinalPath); err != nil || fi.Size() != int64(len(data)) {
		t.Fatalf("итоговый архив после восстановления: %v", err)
	}
	if _, err := os.Stat(up.PartPath); !os.IsNotExist(err) {
		t.Fatalf("файл .part всё ещё присутствует после восстановления")
	}
	if got, _ := s2.store.GetRun(f.run.ID); got.Status != "published" {
		t.Fatalf("статус запуска после восстановления: %s", got.Status)
	}
	// Повторный запуск восстановления безвреден.
	if err := s2.recoverOnStartup(); err != nil {
		t.Fatal(err)
	}
	var n int
	_ = s2.store.QueryRow(`SELECT COUNT(*) FROM archives WHERE run_id=?`, f.run.ID).Scan(&n)
	if n != 1 {
		t.Fatalf("строки архивов после второго восстановления: %d", n)
	}
	_ = s2.store.QueryRow(`SELECT COUNT(*) FROM files WHERE archive_id=?`, up.ArchiveID).Scan(&n)
	if n != 1 {
		t.Fatalf("строки файлов после второго восстановления: %d", n)
	}
	// Новый экземпляр сервера на том же каталоге данных тоже стабилен.
	s2.Close()
	s3 := testServer(t, dir)
	defer s3.Close()
	_ = s3.store.QueryRow(`SELECT COUNT(*) FROM archives WHERE run_id=?`, f.run.ID).Scan(&n)
	if n != 1 {
		t.Fatalf("строки архивов после третьего открытия: %d", n)
	}
}

func TestPublishCrashRecoveryAlreadyRenamed(t *testing.T) {
	dir := t.TempDir()
	s := testServer(t, dir)
	f := newFixture(t, s, 2, 2)
	_, up := f.newRun(t, protocol.ArchiveFull, "")
	data, entries := f.buildArchive(t, []testArchiveFile{{rel: "a.txt", content: []byte("a")}})
	sha := f.stage(t, up, data, entries)
	f.setVerified(t, up, sha)
	// Имитируем сбой после переименования .part -> итоговый файл, но до транзакции БД.
	if err := os.MkdirAll(filepath.Dir(up.FinalPath), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(up.PartPath, up.FinalPath); err != nil {
		t.Fatal(err)
	}
	_ = s.store.Close()

	s2 := testServer(t, dir)
	defer s2.Close()
	a, err := s2.store.GetArchiveByRun(f.run.ID)
	if err != nil || a.FileCount != 1 {
		t.Fatalf("архив после восстановления: %+v err=%v", a, err)
	}
	if b, _ := os.ReadFile(up.FinalPath); string(b) != string(data) {
		t.Fatalf("содержимое итогового файла изменилось: %q", b)
	}
	if up, _ := s2.store.GetUpload(up.ID); up.State != "published" {
		t.Fatalf("состояние загрузки после восстановления: %s", up.State)
	}
}

func TestPublishCrashRecoveryTruncatesUncommittedBytes(t *testing.T) {
	dir := t.TempDir()
	s := testServer(t, dir)
	f := newFixture(t, s, 2, 2)
	_, up := f.newRun(t, protocol.ArchiveFull, "")
	data := make([]byte, 1000)
	sha := sha256Hex(data)
	if err := os.WriteFile(up.PartPath, data[:700], 0644); err != nil {
		t.Fatal(err)
	}
	// В БД подтверждено 400 байт; в файле 700 (сбой до фиксации в БД).
	if _, err := s.store.Exec(`UPDATE uploads SET expected_size=1000, committed_offset=400, sha256=? WHERE id=?`, sha, up.ID); err != nil {
		t.Fatal(err)
	}
	// Осиротевшие файлы, на которые не ссылается ни одна запись БД.
	orphanArchive := filepath.Join(s.archivesDir, f.client.ID, f.job.ID, "orphan.rbz")
	_ = os.MkdirAll(filepath.Dir(orphanArchive), 0755)
	_ = os.WriteFile(orphanArchive, []byte("orphan"), 0644)
	orphanUpload := filepath.Join(s.uploadsDir, "u-orphan.part")
	_ = os.WriteFile(orphanUpload, []byte("orphan"), 0644)
	_ = s.store.Close()

	s2 := testServer(t, dir)
	defer s2.Close()
	f.srv = s2
	u2, err := s2.store.GetUpload(up.ID)
	if err != nil {
		t.Fatal(err)
	}
	if u2.CommittedOffset != 400 {
		t.Fatalf("подтверждённое смещение изменилось: %d", u2.CommittedOffset)
	}
	fi, _ := os.Stat(up.PartPath)
	if fi == nil || fi.Size() != 400 {
		t.Fatalf("файл .part не усечён до подтверждённого смещения: %+v", fi)
	}
	if _, err := os.Stat(orphanArchive); !os.IsNotExist(err) {
		t.Fatal("осиротевший файл архива не удалён")
	}
	if _, err := os.Stat(orphanUpload); !os.IsNotExist(err) {
		t.Fatal("осиротевший файл загрузки не удалён")
	}
	// Возобновление с 400 завершает загрузку.
	rec := f.do(t, "PUT", fmt.Sprintf("/agent/upload/%s?offset=%d", up.ID, 400), bytes.NewReader(data[400:]), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("возобновление после сбоя: %d %s", rec.Code, rec.Body.String())
	}
}

func TestPublishCrashRecoverySkipsFailedRun(t *testing.T) {
	dir := t.TempDir()
	s := testServer(t, dir)
	f := newFixture(t, s, 2, 2)
	run, up := f.newRun(t, protocol.ArchiveFull, "")
	data, entries := f.buildArchive(t, []testArchiveFile{{rel: "a.txt", content: []byte("a")}})
	sha := f.stage(t, up, data, entries)
	f.setVerified(t, up, sha)
	_ = s.store.FinishRun(run.ID, "failed", protocol.PhaseError, "клиент сообщил об ошибке", nil, protocol.RunProgress{})
	_ = s.store.Close()

	s2 := testServer(t, dir)
	defer s2.Close()
	if _, err := s2.store.GetArchiveByRun(run.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("неудавшийся запуск был опубликован восстановлением")
	}
	u2, _ := s2.store.GetUpload(up.ID)
	if u2.State != "failed" {
		t.Fatalf("состояние загрузки = %s", u2.State)
	}
	if _, err := os.Stat(up.PartPath); !os.IsNotExist(err) {
		t.Fatal("файл .part неудавшегося запуска не удалён")
	}
}

func TestRotationRemovesWholeGroupOnlyAndKeepsIndexConsistent(t *testing.T) {
	dir := t.TempDir()
	s := testServer(t, dir)
	f := newFixture(t, s, 2, 2)

	// F1 с файлами a, b
	f1, _ := f.publishFull(t, map[string]string{"a.txt": "a1", "b.txt": "b1"})
	// D1 (добавлен c) на основе F1: нужен явный тип запуска diff.
	stageDiff := func(base *Archive, files map[string]string) *Archive {
		run, up := f.newRun(t, protocol.ArchiveDiff, base.ID)
		rels := make([]string, 0, len(files))
		for rel := range files {
			rels = append(rels, rel)
		}
		sort.Strings(rels)
		filesList := make([]testArchiveFile, 0, len(rels))
		for _, rel := range rels {
			filesList = append(filesList, testArchiveFile{rel: rel, content: []byte(files[rel])})
		}
		arc, entries := f.buildArchive(t, filesList)
		sha := f.stage(t, up, arc, entries)
		if rec := f.complete(t, up, sha, int64(len(arc))); rec.Code != 200 {
			t.Fatalf("завершение diff: %d %s", rec.Code, rec.Body.String())
		}
		a, _ := s.store.GetArchiveByRun(run.ID)
		return a
	}
	d1 := stageDiff(f1, map[string]string{"a.txt": "a2", "c.txt": "c1"})
	d2 := stageDiff(f1, map[string]string{"c.txt": "c2"})
	// F2: число групп 2 == MaxFull, пока ничего не удаляется.
	f2, _ := f.publishFull(t, map[string]string{"a.txt": "a3", "c.txt": "c2"})
	if acts, _ := s.store.ListActiveArchivesByJob(f.job.ID); len(acts) != 4 {
		t.Fatalf("ожидалось 4 активных архива, получено %d", len(acts))
	}
	// D3 на основе F2
	d3 := stageDiff(f2, map[string]string{"d.txt": "d1"})
	// Неудавшаяся загрузка (ошибка целостности) не должна ничего ротировать и менять.
	{
		_, upBad := f.newRun(t, protocol.ArchiveFull, "")
		badData, badEntries := f.buildArchive(t, []testArchiveFile{{rel: "z.txt", content: []byte("z")}})
		_ = f.stage(t, upBad, badData, badEntries)
		if rec := f.complete(t, upBad, strings.Repeat("1", 64), int64(len(badData))); rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("плохой полный архив: %d %s", rec.Code, rec.Body.String())
		}
	}
	// F3: запускает ротацию группы F1 (F1 + D1 + D2).
	f3, _ := f.publishFull(t, map[string]string{"a.txt": "a4", "c.txt": "c2"})
	acts, _ := s.store.ListActiveArchivesByJob(f.job.ID)
	ids := map[string]bool{}
	for _, a := range acts {
		ids[a.ID] = true
	}
	// Остаются: F2, D3 (единственный diff группы F2) и F3.
	if len(acts) != 3 || !ids[f2.ID] || !ids[d3.ID] || !ids[f3.ID] {
		t.Fatalf("активные архивы после ротации: %+v", acts)
	}
	if ids[f1.ID] || ids[d1.ID] || ids[d2.ID] {
		t.Fatalf("старая группа всё ещё активна: %+v", acts)
	}
	// Строки удалённых архивов и их строки индекса удалены из базы, файлы — с диска.
	for _, a := range []*Archive{f1, d1, d2} {
		if _, err := s.store.GetArchive(a.ID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("строка архива %s осталась в базе: %v", a.ID, err)
		}
		var n int
		_ = s.store.QueryRow(`SELECT COUNT(*) FROM files WHERE archive_id=?`, a.ID).Scan(&n)
		if n != 0 {
			t.Fatalf("файлы удалённого архива %s остались: %d", a.ID, n)
		}
		p := filepath.Join(s.archivesDir, filepath.FromSlash(a.RelPath))
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("файл удалённого архива %s остался на диске", a.ID)
		}
	}
	// Оставшиеся файлы: a.txt (F2,F3), c.txt (F2,F3), d.txt (только D3).
	// b.txt (только в удалённой группе) и старая версия a.txt из удалённого D1 исчезли.
	res, _ := s.SearchFiles(f.client.ID, "b.txt", 10)
	if len(res) != 0 {
		t.Fatalf("b.txt должен исчезнуть: %+v", res)
	}
	vers, _, _ := s.FileVersions(f.client.ID, "c:/data/a.txt")
	if len(vers) != 2 {
		t.Fatalf("версии a.txt после ротации: %+v", vers)
	}
	// Висячие каталоги удалены: C:/data всё ещё существует (в нём есть файлы).
	if kids, _ := s.TreeChildren(f.client.ID, "c:/data"); len(kids) != 3 {
		t.Fatalf("дочерние элементы C:/data после ротации: %+v", kids)
	}
	// Перезапуск после ротации: ничего не воскресает и не удаляется лишнего.
	_ = s.store.Close()
	s2 := testServer(t, dir)
	defer s2.Close()
	acts2, _ := s2.store.ListActiveArchivesByJob(f.job.ID)
	if len(acts2) != 3 {
		t.Fatalf("активные архивы после перезапуска: %d", len(acts2))
	}
	for _, a := range acts2 {
		p := filepath.Join(s2.archivesDir, filepath.FromSlash(a.RelPath))
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("активный архив %s отсутствует после перезапуска: %v", a.ID, err)
		}
	}
}

func TestDirCleanupRemovesEmptyParents(t *testing.T) {
	s := testServer(t, t.TempDir())
	defer s.Close()
	f := newFixture(t, s, 1, 0)
	a1, _ := f.publishFull(t, map[string]string{"sub/deep/x.txt": "x"})
	if kids, _ := s.TreeChildren(f.client.ID, "c:/data/sub/deep"); len(kids) != 1 {
		t.Fatalf("ожидался x.txt: %+v", kids)
	}
	// Заменяем содержимое одним файлом в корне; старое поддерево sub должно исчезнуть.
	// Diff отключены (MaxDiff=0), поэтому это следующий полный F2, вытесняющий F1.
	f.publishFull(t, map[string]string{"root.txt": "r"})
	kids, _ := s.TreeChildren(f.client.ID, "c:/data")
	if len(kids) != 1 || kids[0].Name != "root.txt" {
		t.Fatalf("дочерние элементы после ротации: %+v", kids)
	}
	empty, _ := s.TreeChildren(f.client.ID, "c:/data/sub")
	if len(empty) != 0 {
		t.Fatalf("пустые строки каталогов не очищены: %+v", empty)
	}
	_ = a1
}

func TestUploadOffsetsAbove4GiB(t *testing.T) {
	s := testServer(t, t.TempDir())
	defer s.Close()
	f := newFixture(t, s, 2, 2)
	_, up := f.newRun(t, protocol.ArchiveFull, "")
	const fourGiB = int64(4) << 30
	committed := fourGiB + 12345
	total := committed + 300
	// Заранее создаём разреженный файл .part на подтверждённом смещении и записываем его.
	fh, err := os.OpenFile(up.PartPath, os.O_RDWR|os.O_CREATE, 0644)
	if err != nil {
		t.Fatal(err)
	}
	if err := fh.Truncate(committed); err != nil {
		fh.Close()
		t.Skipf("не удалось создать разреженный файл размером %d байт: %v", committed, err)
	}
	fh.Close()
	if _, err := s.store.Exec(`UPDATE uploads SET expected_size=?, committed_offset=? WHERE id=?`, total, committed, up.ID); err != nil {
		t.Fatal(err)
	}
	// Статус сообщает 64-битное смещение.
	rec := f.do(t, "GET", "/agent/upload/"+up.ID+"/status", nil, nil)
	var st protocol.UploadStatusResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &st)
	if st.Offset != committed || st.ExpectedSize != total {
		t.Fatalf("status = %+v", st)
	}
	// Несовпадающее смещение около 4 ГиБ возвращает 409 с подтверждённым 64-битным смещением.
	rec = f.do(t, "PUT", fmt.Sprintf("/agent/upload/%s?offset=%d", up.ID, fourGiB), bytes.NewReader([]byte("abc")), nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("конфликт: %d %s", rec.Code, rec.Body.String())
	}
	var ue protocol.UploadError
	_ = json.Unmarshal(rec.Body.Bytes(), &ue)
	if ue.Offset != committed {
		t.Fatalf("смещение в конфликте = %d, ожидалось %d", ue.Offset, committed)
	}
	// Дописываем 100 байт со смещением выше 4 ГиБ.
	rec = f.do(t, "PUT", fmt.Sprintf("/agent/upload/%s?offset=%d", up.ID, committed), bytes.NewReader(bytes.Repeat([]byte("Z"), 100)), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("дозапись выше 4 ГиБ: %d %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Offset int64 `json:"offset"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if out.Offset != committed+100 {
		t.Fatalf("смещение после дозаписи = %d, ожидалось %d", out.Offset, committed+100)
	}
	fi, _ := os.Stat(up.PartPath)
	if fi.Size() != committed+100 {
		t.Fatalf("размер .part = %d", fi.Size())
	}
	// Проверяем, что хвостовые байты легли точно по нужному смещению.
	rf, _ := os.Open(up.PartPath)
	got := make([]byte, 100)
	_, _ = rf.ReadAt(got, committed)
	rf.Close()
	if !bytes.Equal(got, bytes.Repeat([]byte("Z"), 100)) {
		t.Fatalf("хвостовые байты по смещению >4 ГиБ неверны")
	}
	// Запись за заявленный размер завершается ошибкой без сдвига смещения:
	// от committed+100 осталось 200 допустимых байт, отправляем 201.
	rec = f.do(t, "PUT", fmt.Sprintf("/agent/upload/%s?offset=%d", up.ID, committed+100), bytes.NewReader(bytes.Repeat([]byte("Q"), 201)), nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("избыточные данные выше 4 ГиБ: %d %s", rec.Code, rec.Body.String())
	}
	stored, _ := s.store.GetUpload(up.ID)
	if stored.CommittedOffset != committed+100 {
		t.Fatalf("смещение сдвинулось при избыточных данных: %d", stored.CommittedOffset)
	}
}

func TestUploadAuthAndCrossClientIsolation(t *testing.T) {
	s := testServer(t, t.TempDir())
	defer s.Close()
	f := newFixture(t, s, 2, 2)
	_, up := f.newRun(t, protocol.ArchiveFull, "")
	// Без заголовка X-Client-ID — 401.
	rec := httptest.NewRecorder()
	s.agentHTTPHandler().ServeHTTP(rec, httptest.NewRequest("GET", "/agent/upload/"+up.ID+"/status", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("без идентификатора клиента: %d", rec.Code)
	}
	// Владелец сеанса получает доступ по своему назначенному идентификатору.
	rec = f.do(t, "GET", "/agent/upload/"+up.ID+"/status", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("владелец сеанса: %d %s", rec.Code, rec.Body.String())
	}
	// Идентификатор другого существующего клиента не даёт доступа к чужому
	// сеансу (404, чтобы не раскрывать существование сеанса).
	other, _ := s.store.CreateClient("other")
	rec = httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/agent/upload/"+up.ID+"/status", nil)
	req.Header.Set(clientIDHeader, other.ID)
	s.agentHTTPHandler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("другой клиент: %d %s", rec.Code, rec.Body.String())
	}
	// Неизвестный идентификатор — 401.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/agent/upload/"+up.ID+"/status", nil)
	req.Header.Set(clientIDHeader, "c-unknown")
	s.agentHTTPHandler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("неизвестный идентификатор: %d", rec.Code)
	}
	// Отключённый клиент не может пользоваться API загрузки — 403.
	c3, _ := s.store.CreateClient("disabled")
	if err := s.store.UpdateClient(c3.ID, "disabled", false, ""); err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/agent/upload/"+up.ID+"/status", nil)
	req.Header.Set(clientIDHeader, c3.ID)
	s.agentHTTPHandler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("отключённый клиент: %d", rec.Code)
	}
	// После отключения владельца его собственный идентификатор тоже отклоняется.
	if err := s.store.UpdateClient(f.client.ID, f.client.Name, false, ""); err != nil {
		t.Fatal(err)
	}
	rec = f.do(t, "GET", "/agent/upload/"+up.ID+"/status", nil, nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("отключённый владелец сеанса: %d", rec.Code)
	}
}

func TestPlanRunSelection(t *testing.T) {
	s := testServer(t, t.TempDir())
	defer s.Close()
	f := newFixture(t, s, 2, 2)
	plan := func() protocol.StartRunParams {
		job, _ := s.store.GetJob(f.job.ID)
		client, _ := s.store.GetClient(f.client.ID)
		p, err := s.planRunLocked(client, job)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	// Полного архива ещё нет -> full.
	if p := plan(); p.Type != protocol.ArchiveFull || p.BaseArchiveID != "" {
		t.Fatalf("первый запуск: %+v", p)
	}
	f1, _ := f.publishFull(t, map[string]string{"a.txt": "a"})
	// MaxDiff=2: diff относительно полного архива.
	if p := plan(); p.Type != protocol.ArchiveDiff || p.BaseArchiveID != f1.ID {
		t.Fatalf("после F1: %+v", p)
	}
	// Публикуем два diff на основе F1 -> следующий запуск полный.
	stageDiff := func(base *Archive, rel, c string) *Archive {
		run, up := f.newRun(t, protocol.ArchiveDiff, base.ID)
		arc, entries := f.buildArchive(t, []testArchiveFile{{rel: rel, content: []byte(c)}})
		sha := f.stage(t, up, arc, entries)
		if rec := f.complete(t, up, sha, int64(len(arc))); rec.Code != 200 {
			t.Fatalf("завершение diff: %d %s", rec.Code, rec.Body.String())
		}
		a, _ := s.store.GetArchiveByRun(run.ID)
		return a
	}
	_ = stageDiff(f1, "a.txt", "a2")
	if p := plan(); p.Type != protocol.ArchiveDiff || p.BaseArchiveID != f1.ID {
		t.Fatalf("после D1: %+v", p)
	}
	_ = stageDiff(f1, "a.txt", "a3")
	if p := plan(); p.Type != protocol.ArchiveFull {
		t.Fatalf("MaxDiff исчерпан, ожидался full: %+v", p)
	}
	// ForceFull принудительно выбирает полный архив, даже если лимит ещё не исчерпан.
	f2, _ := f.publishFull(t, map[string]string{"a.txt": "a4"})
	if p := plan(); p.Type != protocol.ArchiveDiff || p.BaseArchiveID != f2.ID {
		t.Fatalf("после F2: %+v", p)
	}
	_ = s.store.SetJobForceFull(f.job.ID, true)
	if p := plan(); p.Type != protocol.ArchiveFull {
		t.Fatalf("force_full проигнорирован: %+v", p)
	}
	// MaxDiff=0: только полные запуски.
	_ = s.store.SetJobForceFull(f.job.ID, false)
	if _, err := s.store.Exec(`UPDATE jobs SET max_diff=0 WHERE id=?`, f.job.ID); err != nil {
		t.Fatal(err)
	}
	if p := plan(); p.Type != protocol.ArchiveFull {
		t.Fatalf("при MaxDiff=0 всегда должен быть full: %+v", p)
	}
	// KeepBaseIDs для нового полного при MaxFull=2 должен содержать новейший
	// существующий полный архив и новый ID.
	p := plan()
	if len(p.KeepBaseIDs) != 2 || p.KeepBaseIDs[0] != f2.ID || p.KeepBaseIDs[1] != p.ArchiveID {
		t.Fatalf("KeepBaseIDs = %v (f2=%s, new=%s)", p.KeepBaseIDs, f2.ID, p.ArchiveID)
	}
}
