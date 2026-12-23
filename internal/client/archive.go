package client

import (
	"context"
	"os"
	"path/filepath"
	"sort"

	"remotebackup/internal/archive"
	"remotebackup/internal/manifest"
	"remotebackup/internal/pathutil"
	"remotebackup/internal/protocol"
)

// createArchive создаёт архив v3 (zstd) из кандидатов запуска. Порядок записей
// детерминирован — по каноническому пути исходного файла.
func (a *Agent) createArchive(ctx context.Context, runID string, p protocol.StartRunParams, archivePath string, candidates []*scannedFile, windows bool) (entries []manifest.Entry, warnings []string, archiveSize int64, err error) {
	_ = os.Remove(archivePath)
	sorted := append([]*scannedFile(nil), candidates...)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].Path != sorted[j].Path {
			return sorted[i].Path < sorted[j].Path
		}
		return sorted[i].Rel < sorted[j].Rel
	})
	sources := make([]archive.Source, 0, len(sorted))
	for _, c := range sorted {
		prefix := pathutil.EntryPrefix(c.Root)
		entryName := pathutil.Clean(prefix + "/" + c.Rel)
		sources = append(sources, archive.Source{
			FSPath: filepath.FromSlash(c.Path),
			Entry: manifest.Entry{
				Path: c.Path, Entry: entryName, Size: c.Size, MtimeNs: c.MtimeNs,
				SHA256: c.Hash, Mode: c.Mode,
			},
		})
	}
	res, werr := archive.WriteFile(ctx, archivePath, sources, archive.WriteOptions{
		Preset:  p.Preset,
		Workers: archive.DefaultWorkers,
	}, func(pr archive.Progress) {
		pct := 0
		if pr.Total > 0 {
			pct = int(pr.Done * 100 / pr.Total)
			if pct > 100 {
				pct = 100
			}
		}
		a.mutate(runID, false, func(r *runState) {
			r.Progress.ArchivePercent = pct
			r.Progress.BytesArchived = pr.Written
		})
	})
	if werr != nil {
		return nil, res.Warnings, 0, werr
	}
	return res.Entries, res.Warnings, res.Size, nil
}
