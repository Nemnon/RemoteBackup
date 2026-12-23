package client

import (
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"remotebackup/internal/archive"
	"remotebackup/internal/manifest"
	"remotebackup/internal/pathutil"
	"remotebackup/internal/protocol"
)

// runState сохраняется в <workdir>/state/run-<runID>.json.
type runState struct {
	RunID         string   `json:"run_id"`
	JobID         string   `json:"job_id"`
	JobName       string   `json:"job_name"`
	Type          string   `json:"type"`
	ArchiveID     string   `json:"archive_id"`
	ArchivePath   string   `json:"archive_path,omitempty"`
	BaseArchiveID string   `json:"base_archive_id,omitempty"`
	Folders       []string `json:"folders"`
	ExcludeMasks  []string `json:"exclude_masks,omitempty"`
	ExcludePaths  []string `json:"exclude_paths,omitempty"`
	Preset        string   `json:"preset"`
	DeepVerify    bool     `json:"deep_verify,omitempty"`
	KeepBaseIDs   []string `json:"keep_base_ids,omitempty"`

	Phase          string               `json:"phase"`
	Detail         string               `json:"detail,omitempty"`
	Progress       protocol.RunProgress `json:"progress"`
	Error          string               `json:"error,omitempty"`
	Warnings       []string             `json:"warnings,omitempty"`
	ArchiveSize    int64                `json:"archive_size,omitempty"`
	ArchiveSHA256  string               `json:"archive_sha256,omitempty"`
	ManifestSHA256 string               `json:"manifest_sha256,omitempty"`
	UploadID       string               `json:"upload_id,omitempty"`
	UpdatedAt      int64                `json:"updated_at"`
}

type fileState struct {
	Path    string `json:"path"`
	Size    int64  `json:"size"`
	MtimeNs int64  `json:"mtime_ns"`
	CtimeNs int64  `json:"ctime_ns"`
	FileID  string `json:"file_id,omitempty"`
	Mode    uint32 `json:"mode,omitempty"`
	Hash    string `json:"hash"`
}

type snapshotFile struct {
	Version       int                  `json:"version"`
	JobID         string               `json:"job_id"`
	BaseArchiveID string               `json:"base_archive_id"`
	Windows       bool                 `json:"windows"`
	CreatedAt     int64                `json:"created_at"`
	Files         map[string]fileState `json:"files"`
}

type scannedFile struct {
	RootIndex int
	Root      string // канонический корень
	Rel       string // относительный путь со слэшами
	Path      string // канонический путь
	Size      int64
	MtimeNs   int64
	CtimeNs   int64
	FileID    string
	Mode      uint32
	Hash      string
}

func (a *Agent) runDir(runID string) string { return filepath.Join(a.cfg.WorkDir, "runs", runID) }

// removeArchiveStaging удаляет временный каталог архива, если он находится вне
// рабочего каталога запуска, и пустой базовый каталог под ним.
func (a *Agent) removeArchiveStaging(runID, archivePath string) {
	if archivePath == "" {
		return
	}
	dir := filepath.Dir(archivePath)
	if dir == "" || dir == a.runDir(runID) {
		return
	}
	_ = os.RemoveAll(dir)
	// Удаляем пустой базовый каталог только для автоматически выбранной
	// папки RemoteBackupTemp, не трогая заданную администратором папку.
	if filepath.Base(filepath.Dir(dir)) == archiveTempDirName {
		_ = os.Remove(filepath.Dir(dir))
	}
}
func (a *Agent) archivePath(r *runState) string {
	if r != nil && r.ArchivePath != "" {
		return r.ArchivePath
	}
	return filepath.Join(a.runDir(r.RunID), r.ArchiveID+".rbz")
}
func (a *Agent) manifestPath(runID string) string {
	return filepath.Join(a.runDir(runID), "manifest.json.gz")
}
func (a *Agent) pendingSnapshotPath(runID string) string {
	return filepath.Join(a.runDir(runID), "pending-snapshot.json.gz")
}
func (a *Agent) stateFile(runID string) string {
	return filepath.Join(a.cfg.WorkDir, "state", "run-"+runID+".json")
}
func (a *Agent) snapshotFile(jobID, baseID string) string {
	return filepath.Join(a.cfg.WorkDir, "state", fmt.Sprintf("snap-%s-%s.json.gz", jobID, baseID))
}

func nowMs() int64 { return time.Now().UnixMilli() }

// mutate применяет fn к текущему запуску под блокировкой агента. Файл состояния
// перезаписывается, если persist равно true.
func (a *Agent) mutate(runID string, persist bool, fn func(r *runState)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.run == nil || a.run.RunID != runID {
		return
	}
	fn(a.run)
	a.run.UpdatedAt = nowMs()
	if persist {
		if err := a.persistRunLocked(a.run); err != nil {
			a.cfg.Log.Printf("сохранение запуска %s: %v", runID, err)
		}
	}
}

func (a *Agent) persistRunLocked(r *runState) error {
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	p := a.stateFile(r.RunID)
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, data, 0644); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

func (a *Agent) failRun(runID, msg string) {
	a.mutate(runID, true, func(r *runState) {
		r.Phase = protocol.PhaseError
		if a.runCancelled {
			r.Error = "отменено администратором"
		} else {
			r.Error = msg
		}
		r.Detail = ""
	})
}

// loadPersistedRun восстанавливает незавершённый запуск после перезапуска
// клиента. Прерванная загрузка переводится обратно в archive_ready, чтобы
// клиент ждал команды загрузки от сервера и никогда не возобновлял её сам.
func (a *Agent) loadPersistedRun() {
	dir := filepath.Join(a.cfg.WorkDir, "state")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	type cand struct {
		path string
		mod  time.Time
		r    *runState
	}
	var cands []cand
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, "run-") || !strings.HasSuffix(name, ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			continue
		}
		var r runState
		if err := json.Unmarshal(data, &r); err != nil || r.RunID == "" {
			continue
		}
		info, _ := e.Info()
		mod := time.Time{}
		if info != nil {
			mod = info.ModTime()
		}
		cands = append(cands, cand{path: filepath.Join(dir, name), mod: mod, r: &r})
	}
	if len(cands) == 0 {
		return
	}
	sort.Slice(cands, func(i, j int) bool { return cands[i].mod.After(cands[j].mod) })
	cur := cands[0].r
	for _, c := range cands[1:] {
		// У клиента может быть активен только один запуск; устаревшие файлы —
		// остатки подтверждённого запуска, очистка которого была прервана.
		_ = os.Remove(c.path)
	}
	switch cur.Phase {
	case protocol.PhaseScanning, protocol.PhaseArchiving:
		cur.Phase = protocol.PhaseError
		cur.Error = fmt.Sprintf("клиент перезапущен во время %s; локальный неполный архив отброшен", cur.Phase)
		cur.Detail = ""
		a.removeArchiveStaging(cur.RunID, cur.ArchivePath)
	case protocol.PhaseUploading:
		cur.Phase = protocol.PhaseArchiveReady
		cur.Detail = "ожидание команды загрузки после перезапуска клиента"
	}
	cur.UpdatedAt = nowMs()
	a.run = cur
	if err := a.persistRunLocked(cur); err != nil {
		a.cfg.Log.Printf("сохранение восстановленного запуска: %v", err)
	}
	a.cfg.Log.Printf("восстановлен запуск %s (задание %s) в фазе %s", cur.RunID, cur.JobID, cur.Phase)
}

func (a *Agent) startRun(p protocol.StartRunParams) (protocol.StartRunResult, error) {
	if p.RunID == "" || p.ArchiveID == "" || p.JobID == "" {
		return protocol.StartRunResult{}, errors.New("start_run: требуются run_id, job_id и archive_id")
	}
	if p.Type != protocol.ArchiveFull && p.Type != protocol.ArchiveDiff {
		return protocol.StartRunResult{}, fmt.Errorf("start_run: неизвестный тип архива %q", p.Type)
	}
	if p.Type == protocol.ArchiveDiff && p.BaseArchiveID == "" {
		return protocol.StartRunResult{}, errors.New("start_run: для diff-запуска требуется base_archive_id")
	}
	if len(p.Folders) == 0 {
		return protocol.StartRunResult{}, errors.New("start_run: не указаны исходные каталоги")
	}
	for _, f := range p.Folders {
		c := pathutil.Clean(f)
		if !a.withinRoots(c) {
			return protocol.StartRunResult{}, fmt.Errorf("start_run: каталог %q вне разрешённых корней", f)
		}
	}
	if !archive.ValidPreset(p.Preset) {
		return protocol.StartRunResult{}, fmt.Errorf("start_run: некорректный пресет сжатия %q", p.Preset)
	}

	a.mu.Lock()
	if a.run != nil {
		if a.run.RunID == p.RunID {
			res := protocol.StartRunResult{Accepted: true, Known: true, Phase: a.run.Phase}
			a.mu.Unlock()
			return res, nil
		}
		other := a.run.RunID
		a.mu.Unlock()
		return protocol.StartRunResult{}, fmt.Errorf("start_run: клиент занят запуском %s", other)
	}
	runID := p.RunID
	rs := &runState{
		RunID: runID, JobID: p.JobID, JobName: p.JobName, Type: p.Type,
		ArchiveID: p.ArchiveID, BaseArchiveID: p.BaseArchiveID,
		Folders:      append([]string(nil), p.Folders...),
		ExcludeMasks: append([]string(nil), p.ExcludeMasks...),
		ExcludePaths: append([]string(nil), p.ExcludePaths...),
		Preset:       p.Preset, DeepVerify: p.DeepVerify,
		KeepBaseIDs: append([]string(nil), p.KeepBaseIDs...),
		Phase:       protocol.PhaseScanning, Detail: "запуск", UpdatedAt: nowMs(),
	}
	a.run = rs
	a.runCtx, a.runCancel = context.WithCancel(a.ctx)
	a.runCancelled = false
	_ = os.RemoveAll(a.runDir(runID))
	if err := os.MkdirAll(a.runDir(runID), 0755); err != nil {
		a.run = nil
		a.cancelRunContextLocked()
		a.mu.Unlock()
		return protocol.StartRunResult{}, fmt.Errorf("создание каталога запуска: %w", err)
	}
	// Архив создаётся во временном каталоге на диске с наибольшим свободным
	// местом (если каталог не задан явно). Маленькие служебные файлы запуска
	// остаются в рабочем каталоге.
	rs.ArchivePath = filepath.Join(a.runDir(runID), p.ArchiveID+".rbz")
	if base := a.archiveTempBase(); base != "" {
		dir := filepath.Join(base, "run-"+runID)
		_ = os.RemoveAll(dir)
		if mkerr := os.MkdirAll(dir, 0755); mkerr == nil {
			rs.ArchivePath = filepath.Join(dir, p.ArchiveID+".rbz")
			a.cfg.Log.Printf("временный каталог для архива: %s", dir)
		} else {
			a.cfg.Log.Printf("не удалось подготовить временный каталог %s: %v; архив будет создан в рабочем каталоге", dir, mkerr)
		}
	}
	if err := a.persistRunLocked(rs); err != nil {
		a.run = nil
		a.cancelRunContextLocked()
		a.removeArchiveStaging(runID, rs.ArchivePath)
		a.mu.Unlock()
		return protocol.StartRunResult{}, fmt.Errorf("сохранение запуска: %w", err)
	}
	runCtx := a.runCtx
	a.mu.Unlock()
	go a.executeRun(runCtx, p)
	return protocol.StartRunResult{Accepted: true}, nil
}

// cancelRunContextLocked освобождает контекст текущего запуска. Вызывается под a.mu.
func (a *Agent) cancelRunContextLocked() {
	if a.runCancel != nil {
		a.runCancel()
	}
	a.runCancel = nil
	a.runCtx = nil
	a.runCancelled = false
}

func (a *Agent) executeRun(ctx context.Context, p protocol.StartRunParams) {
	runID := p.RunID
	defer func() {
		if rec := recover(); rec != nil {
			a.failRun(runID, fmt.Sprintf("внутренняя ошибка: %v", rec))
		}
	}()
	a.mu.Lock()
	archivePath := ""
	if a.run != nil && a.run.RunID == runID {
		archivePath = a.archivePath(a.run)
	}
	a.mu.Unlock()
	if archivePath == "" {
		archivePath = filepath.Join(a.runDir(runID), p.ArchiveID+".rbz")
	}
	windows := isWindows()
	ex := newExclusions(p.ExcludeMasks, p.ExcludePaths, windows)

	var baseSnap *snapshotFile
	if p.Type == protocol.ArchiveDiff {
		snapPath := a.snapshotFile(p.JobID, p.BaseArchiveID)
		s, err := loadSnapshot(snapPath)
		if err != nil {
			a.failRun(runID, fmt.Sprintf("baseline_missing: не удалось загрузить базовый снимок для полного архива %s: %v", p.BaseArchiveID, err))
			return
		}
		baseSnap = s
	}

	a.mutate(runID, true, func(r *runState) {
		r.Phase = protocol.PhaseScanning
		r.Detail = "сканирование исходных каталогов"
		r.Progress = protocol.RunProgress{}
	})

	candidates, deleted, warnings, err := a.scanRun(ctx, runID, p, ex, baseSnap, windows)
	if err != nil {
		a.failRun(runID, "сканирование: "+err.Error())
		return
	}
	a.mutate(runID, true, func(r *runState) {
		r.Warnings = warnings
		r.Phase = protocol.PhaseArchiving
		r.Detail = "создание архива"
		r.Progress.FilesTotal = int64(len(candidates))
		r.Progress.ArchivePercent = 0
		r.Progress.ArchiveHashPercent = 0
	})

	if len(candidates) == 0 {
		if err := ctxErr(ctx); err != nil {
			a.failRun(runID, "отменено: "+err.Error())
			return
		}
		// Дифференциальный запуск, увидевший только удаления, нечего
		// архивировать, но его снимок цепочки всё равно должен забыть удалённые
		// пути после подтверждения запуска сервером. Ожидающий снимок
		// фиксируется при ack_run (причина "empty"); полный запуск никогда не
		// фиксируется при пустом результате.
		if p.Type == protocol.ArchiveDiff && baseSnap != nil && len(deleted) > 0 {
			snap := &snapshotFile{
				Version: 1, JobID: p.JobID, Windows: windows, CreatedAt: nowMs(),
				BaseArchiveID: p.BaseArchiveID,
				Files:         make(map[string]fileState, len(baseSnap.Files)),
			}
			for k, v := range baseSnap.Files {
				snap.Files[k] = v
			}
			for _, k := range deleted {
				delete(snap.Files, k)
			}
			if err := saveSnapshot(a.pendingSnapshotPath(runID), snap); err != nil {
				a.failRun(runID, "запись ожидающего снимка: "+err.Error())
				return
			}
		}
		a.mutate(runID, true, func(r *runState) {
			r.Phase = protocol.PhaseEmpty
			r.Detail = "нет новых или изменённых файлов"
			r.Progress.FilesTotal = 0
		})
		return
	}

	entries, archWarnings, size, err := a.createArchive(ctx, runID, p, archivePath, candidates, windows)
	if err != nil {
		if ctxErr(ctx) != nil {
			a.failRun(runID, "отменено: "+err.Error())
		} else {
			a.failRun(runID, "архив: "+err.Error())
		}
		return
	}
	if len(entries) == 0 {
		a.failRun(runID, "архив: архив не содержит файлов")
		return
	}
	a.mutate(runID, false, func(r *runState) {
		r.Progress.BytesArchived = size
		r.Progress.ArchivePercent = 100
		r.Progress.ArchiveHashPercent = 0
		r.Detail = "вычисление SHA-256 архива"
	})
	var hashedBytes int64
	var hashUpdated time.Time
	archiveHash, err := sha256File(ctx, archivePath, func(n int64) {
		hashedBytes += n
		now := time.Now()
		if !hashUpdated.IsZero() && now.Sub(hashUpdated) < time.Second && hashedBytes < size {
			return
		}
		hashUpdated = now
		pct := 100
		if size > 0 {
			pct = int(hashedBytes * 100 / size)
			if pct > 100 {
				pct = 100
			}
		}
		a.mutate(runID, false, func(r *runState) {
			r.Progress.ArchiveHashPercent = pct
		})
	})
	if err != nil {
		a.failRun(runID, "хеширование архива: "+err.Error())
		return
	}
	manifestPath := a.manifestPath(runID)
	if err := manifest.WriteGzip(manifestPath, entries); err != nil {
		a.failRun(runID, "запись манифеста: "+err.Error())
		return
	}
	manifestHash, err := sha256File(ctx, manifestPath, nil)
	if err != nil {
		a.failRun(runID, "хеширование манифеста: "+err.Error())
		return
	}

	// Строим ожидающий снимок состояния цепочки архивов после этого запуска.
	// Он становится официальным только когда сервер подтвердит публикацию
	// архива (ack_run с причиной published / already_published).
	//
	//  * full: состояние всех файлов в новом полном архиве, привязанное к ID
	//    нового полного архива (это становится базой для следующей группы);
	//  * diff: предыдущее состояние цепочки (базовый полный архив + опубликованные
	//    diff этой группы) с удалёнными путями и обновлёнными изменёнными и
	//    добавленными файлами, по-прежнему привязанное к ID базового полного
	//    архива.
	snap := &snapshotFile{
		Version: 1, JobID: p.JobID, Windows: windows, CreatedAt: nowMs(),
		Files: make(map[string]fileState, len(candidates)),
	}
	if p.Type == protocol.ArchiveFull {
		snap.BaseArchiveID = p.ArchiveID
	} else {
		snap.BaseArchiveID = p.BaseArchiveID
		for k, v := range baseSnap.Files {
			snap.Files[k] = v
		}
		for _, k := range deleted {
			delete(snap.Files, k)
		}
	}
	byPath := make(map[string]*scannedFile, len(candidates))
	for _, c := range candidates {
		byPath[pathutil.Key(c.Path, windows)] = c
	}
	for _, e := range entries {
		k := pathutil.Key(pathutil.Clean(e.Path), windows)
		if c := byPath[k]; c != nil {
			snap.Files[k] = fileState{Path: pathutil.Clean(e.Path), Size: e.Size, MtimeNs: e.MtimeNs, CtimeNs: c.CtimeNs, FileID: c.FileID, Mode: c.Mode, Hash: e.SHA256}
		}
	}
	if err := saveSnapshot(a.pendingSnapshotPath(runID), snap); err != nil {
		a.failRun(runID, "запись ожидающего снимка: "+err.Error())
		return
	}

	a.mutate(runID, true, func(r *runState) {
		r.Warnings = append(r.Warnings, archWarnings...)
		r.ArchiveSize = size
		r.ArchiveSHA256 = archiveHash
		r.ManifestSHA256 = manifestHash
		r.Progress.BytesArchived = size
		r.Progress.ArchivePercent = 100
		r.Progress.ArchiveHashPercent = 100
		r.Phase = protocol.PhaseArchiveReady
		r.Detail = "архив готов, ожидается команда загрузки"
		r.Error = ""
	})
}

func ctxErr(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	return ctx.Err()
}

func (a *Agent) scanRun(ctx context.Context, runID string, p protocol.StartRunParams, ex *exclusionSet, base *snapshotFile, windows bool) (candidates []*scannedFile, deleted []string, warnings []string, err error) {
	seenInBase := map[string]bool{}
	maxWarnings := 200
	addWarning := func(msg string) {
		if len(warnings) < maxWarnings {
			warnings = append(warnings, msg)
		}
	}
	for rootIdx, folder := range p.Folders {
		if err := ctxErr(ctx); err != nil {
			return nil, nil, warnings, err
		}
		rootCanon := pathutil.Clean(folder)
		rootNative := filepath.FromSlash(rootCanon)
		fi, err := os.Stat(rootNative)
		if err != nil {
			return nil, nil, warnings, fmt.Errorf("исходный каталог %s: %w", rootCanon, err)
		}
		if !fi.IsDir() {
			return nil, nil, warnings, fmt.Errorf("исходный каталог %s не является каталогом", rootCanon)
		}
		a.mutate(runID, false, func(r *runState) { r.Detail = "сканирование " + rootCanon })
		walkErr := filepath.WalkDir(rootNative, func(nativePath string, d fs.DirEntry, err error) error {
			if ctxErr(ctx) != nil {
				return ctx.Err()
			}
			if err != nil {
				addWarning(fmt.Sprintf("нет доступа к %s: %v", filepath.ToSlash(nativePath), err))
				if d != nil && d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			relNative, rerr := filepath.Rel(rootNative, nativePath)
			if rerr != nil {
				return nil
			}
			if relNative == "." {
				return nil
			}
			rel := filepath.ToSlash(relNative)
			canon := pathutil.Join(rootCanon, rel)
			key := pathutil.Key(canon, windows)
			if seenInBase[key] {
				// Пересекающиеся исходные каталоги иначе заархивировали бы один
				// и тот же канонический путь дважды под разными префиксами.
				return nil
			}
			baseName := d.Name()
			if ex.match(canon, baseName) {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if d.IsDir() {
				return nil
			}
			if d.Type()&os.ModeSymlink != 0 {
				addWarning("пропуск символической ссылки: " + canon)
				return nil
			}
			if !d.Type().IsRegular() {
				addWarning("пропуск нерегулярного файла: " + canon)
				return nil
			}
			info, ierr := d.Info()
			if ierr != nil {
				addWarning(fmt.Sprintf("не удалось получить сведения о %s: %v", canon, ierr))
				return nil
			}
			if !info.Mode().IsRegular() {
				addWarning("пропуск нерегулярного файла: " + canon)
				return nil
			}
			a.mutate(runID, false, func(r *runState) {
				r.Progress.FilesScanned++
				r.Progress.BytesScanned += info.Size()
			})
			// С этого момента путь существует как обычный файл и не исключён:
			// помечаем его увиденным, чтобы ошибка чтения сохранила его старое
			// состояние снимка, а не выглядела как удаление.
			seenInBase[key] = true
			ctime, fileID, mode := fileSig(info)
			mtime := info.ModTime().UnixNano()
			size := info.Size()
			var baseState fileState
			inBase := false
			if base != nil {
				baseState, inBase = base.Files[key]
			}
			needInclude := false
			if p.Type == protocol.ArchiveFull {
				needInclude = true
			} else if !inBase {
				needInclude = true
			} else {
				metaChanged := size != baseState.Size || mtime != baseState.MtimeNs || ctime != baseState.CtimeNs || fileID != baseState.FileID || mode != baseState.Mode
				if metaChanged || p.DeepVerify {
					needInclude = true
				}
			}
			if !needInclude {
				return nil
			}
			hash, changed, herr := hashStableFile(ctx, nativePath, runID, a)
			if herr != nil {
				if ctxErr(ctx) != nil {
					return ctx.Err()
				}
				addWarning(fmt.Sprintf("не удалось прочитать %s: %v", canon, herr))
				return nil
			}
			if changed {
				addWarning("файл изменён во время сканирования, пропущен: " + canon)
				return nil
			}
			if base != nil && inBase && hash == baseState.Hash {
				// Содержимое идентично (изменение только метаданных или глубокий
				// контроль).
				return nil
			}
			candidates = append(candidates, &scannedFile{
				RootIndex: rootIdx, Root: rootCanon, Rel: rel, Path: canon,
				Size: size, MtimeNs: mtime, CtimeNs: ctime, FileID: fileID, Mode: mode, Hash: hash,
			})
			return nil
		})
		if walkErr != nil {
			return nil, nil, warnings, walkErr
		}
	}
	if base != nil {
		for k := range base.Files {
			if !seenInBase[k] {
				deleted = append(deleted, k)
			}
		}
		sort.Strings(deleted)
	}
	return candidates, deleted, warnings, nil
}

// hashStableFile хеширует файл и проверяет, что его метаданные не изменились во
// время чтения. Для файлов, которые одновременно изменяются, выполняется одна
// повторная попытка.
func hashStableFile(ctx context.Context, path, runID string, a *Agent) (hash string, changed bool, err error) {
	for attempt := 0; attempt < 2; attempt++ {
		before, err := os.Stat(path)
		if err != nil {
			return "", false, err
		}
		h, err := sha256File(ctx, path, nil)
		if err != nil {
			return "", false, err
		}
		after, err := os.Stat(path)
		if err != nil {
			return "", true, nil
		}
		if before.Size() != after.Size() || before.ModTime() != after.ModTime() {
			continue
		}
		a.mutate(runID, false, func(r *runState) { r.Progress.FilesHashed++ })
		return h, false, nil
	}
	return "", true, nil
}

func sha256File(ctx context.Context, path string, onRead func(int64)) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	buf := make([]byte, 256*1024)
	for {
		if ctx != nil && ctx.Err() != nil {
			return "", ctx.Err()
		}
		n, rerr := f.Read(buf)
		if n > 0 {
			h.Write(buf[:n])
			if onRead != nil {
				onRead(int64(n))
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return "", rerr
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func saveSnapshot(path string, s *snapshotFile) error {
	tmp := path + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	zw := gzip.NewWriter(f)
	if err := json.NewEncoder(zw).Encode(s); err != nil {
		zw.Close()
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := zw.Close(); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

func loadSnapshot(path string) (*snapshotFile, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	var s snapshotFile
	if err := json.NewDecoder(zr).Decode(&s); err != nil {
		return nil, err
	}
	if s.Files == nil {
		return nil, errors.New("в снимке нет карты файлов")
	}
	return &s, nil
}

// ---------- исключения ----------

type maskRule struct {
	pattern  string
	hasSlash bool
}

type exclusionSet struct {
	masks   []maskRule
	paths   []string // канонические ключи
	windows bool
}

func newExclusions(masks, paths []string, windows bool) *exclusionSet {
	ex := &exclusionSet{windows: windows}
	for _, m := range masks {
		m = strings.TrimSpace(m)
		if m == "" {
			continue
		}
		m = strings.ReplaceAll(m, "\\", "/")
		ex.masks = append(ex.masks, maskRule{pattern: m, hasSlash: strings.Contains(m, "/")})
	}
	for _, p := range paths {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		c := pathutil.Clean(p)
		ex.paths = append(ex.paths, pathutil.Key(c, windows))
	}
	return ex
}

func (ex *exclusionSet) match(canonical, baseName string) bool {
	for _, m := range ex.masks {
		var target string
		if m.hasSlash {
			target = canonical
		} else {
			target = baseName
		}
		if pathutil.MatchGlob(m.pattern, target, ex.windows) {
			return true
		}
	}
	key := pathutil.Key(canonical, ex.windows)
	for _, p := range ex.paths {
		if key == p {
			return true
		}
		prefix := strings.TrimSuffix(p, "/") + "/"
		if p == "/" {
			prefix = "/"
		}
		if strings.HasPrefix(key, prefix) {
			return true
		}
	}
	return false
}
