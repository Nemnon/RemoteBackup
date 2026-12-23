package server

import (
	"bytes"
	"strconv"
	"testing"

	"remotebackup/internal/manifest"
	"remotebackup/internal/protocol"
)

func TestDownloadAndRestoreServeEntry(t *testing.T) {
	s := testServer(t, t.TempDir())
	defer s.Close()
	f := newFixture(t, s, 2, 2)
	big := bytes.Repeat([]byte("0123456789"), 5000)
	contents, entries := f.buildArchive(t, []testArchiveFile{
		{rel: "a.txt", content: []byte("hello v3")},
		{rel: "sub/b.txt", content: big},
		{rel: "empty.txt", content: nil},
	})
	_, up := f.newRun(t, protocol.ArchiveFull, "")
	sha := f.stage(t, up, contents, entries)
	if rec := f.complete(t, up, sha, int64(len(contents))); rec.Code != 200 {
		t.Fatalf("завершение: %d %s", rec.Code, rec.Body.String())
	}
	for _, tc := range []struct {
		path string
		want []byte
	}{
		{"c:/data/sub/b.txt", big},
		{"c:/data/a.txt", []byte("hello v3")},
		{"c:/data/empty.txt", nil},
	} {
		vers, _, err := s.FileVersions(f.client.ID, tc.path)
		if err != nil || len(vers) != 1 {
			t.Fatalf("версии %s: %+v err=%v", tc.path, vers, err)
		}
		v := vers[0]
		rec := f.do(t, "GET", "/agent/restore/"+strconv.FormatInt(v.VersionID, 10), nil, nil)
		if rec.Code != 200 {
			t.Fatalf("restore download %s: %d %s", tc.path, rec.Code, rec.Body.String())
		}
		if !bytes.Equal(rec.Body.Bytes(), tc.want) {
			t.Fatalf("restore download %s вернул неверные данные (%d байт)", tc.path, rec.Body.Len())
		}
		if got := rec.Header().Get("Content-Length"); got != strconv.Itoa(len(tc.want)) {
			t.Fatalf("Content-Length=%q, ожидалось %d", got, len(tc.want))
		}
	}
}

func TestIndexManifestMismatchRejected(t *testing.T) {
	s := testServer(t, t.TempDir())
	defer s.Close()
	f := newFixture(t, s, 2, 2)
	data, entries := f.buildArchive(t, []testArchiveFile{{rel: "a.txt", content: []byte("data")}})
	_, up := f.newRun(t, protocol.ArchiveFull, "")
	bad := entries[0]
	bad.Entry = "C_data/other.txt"
	sha := f.stage(t, up, data, []manifest.Entry{bad})
	rec := f.complete(t, up, sha, int64(len(data)))
	if rec.Code != 422 {
		t.Fatalf("несовпадение манифеста и индекса: %d %s", rec.Code, rec.Body.String())
	}
}
