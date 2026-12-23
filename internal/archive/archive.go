// Пакет archive реализует контейнер архива Remote Backup v3.
//
// Файл архива состоит из заголовка фиксированного размера, независимых
// zstd-кадров (по одному кадру на блок файла) и gzip-индекса в конце.
// Каждая запись индекса хранит диапазон [Offset, Offset+Compressed) в файле
// архива, что позволяет извлекать отдельный файл без чтения остальных данных.
package archive

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"

	"github.com/klauspost/compress/zstd"

	"remotebackup/internal/manifest"
)

const (
	// Magic — сигнатура файла архива v3.
	Magic = "RBACKUP3"
	// FormatVersion — версия формата контейнера.
	FormatVersion = 3
	// HeaderSize — размер заголовка в байтах.
	HeaderSize = 40
	// DefaultBlockSize — размер блока, сжимаемого одним zstd-кадром.
	DefaultBlockSize int64 = 32 << 20
	// DefaultWorkers — число параллельных кодировщиков по умолчанию.
	// Ограничено из-за 32-битного клиента и адресного пространства ~2 ГБ.
	DefaultWorkers = 4
	// encoderWindowSize — окно zstd, выбранное по результатам замеров.
	encoderWindowSize = 32 << 20
)

// Пресеты сжатия. Значения сохраняются в БД и передаются в start_run.
const (
	PresetFast     = "fast"
	PresetBalanced = "balanced"
	PresetMax      = "max"
	DefaultPreset  = PresetBalanced
)

// ValidPreset проверяет допустимость имени пресета.
func ValidPreset(p string) bool {
	switch p {
	case PresetFast, PresetBalanced, PresetMax:
		return true
	}
	return false
}

func presetLevel(p string) (int, error) {
	switch p {
	case PresetFast:
		return 3, nil
	case PresetBalanced:
		return 7, nil
	case PresetMax:
		return 11, nil
	default:
		return 0, fmt.Errorf("неизвестный пресет сжатия %q", p)
	}
}

// Header — заголовок файла архива.
type Header struct {
	Version     uint32
	Flags       uint32
	IndexOffset uint64
	IndexLength uint64
	EntryCount  uint64
}

func marshalHeader(h Header) [HeaderSize]byte {
	var b [HeaderSize]byte
	copy(b[0:8], Magic)
	binary.LittleEndian.PutUint32(b[8:12], h.Version)
	binary.LittleEndian.PutUint32(b[12:16], h.Flags)
	binary.LittleEndian.PutUint64(b[16:24], h.IndexOffset)
	binary.LittleEndian.PutUint64(b[24:32], h.IndexLength)
	binary.LittleEndian.PutUint64(b[32:40], h.EntryCount)
	return b
}

func readHeader(r io.ReaderAt, fileSize int64) (Header, error) {
	var b [HeaderSize]byte
	if _, err := r.ReadAt(b[:], 0); err != nil {
		if errors.Is(err, io.EOF) {
			return Header{}, errors.New("файл слишком мал для архива v3")
		}
		return Header{}, err
	}
	if string(b[0:8]) != Magic {
		return Header{}, errors.New("неверная сигнатура архива (ожидается формат v3)")
	}
	h := Header{
		Version:     binary.LittleEndian.Uint32(b[8:12]),
		Flags:       binary.LittleEndian.Uint32(b[12:16]),
		IndexOffset: binary.LittleEndian.Uint64(b[16:24]),
		IndexLength: binary.LittleEndian.Uint64(b[24:32]),
		EntryCount:  binary.LittleEndian.Uint64(b[32:40]),
	}
	if h.Version != FormatVersion {
		return Header{}, fmt.Errorf("неподдерживаемая версия формата архива %d (ожидается %d)", h.Version, FormatVersion)
	}
	if h.Flags != 0 {
		return Header{}, fmt.Errorf("неподдерживаемые флаги архива: %#x", h.Flags)
	}
	if fileSize < HeaderSize {
		return Header{}, errors.New("файл слишком мал для архива v3")
	}
	if h.IndexOffset < HeaderSize || h.IndexOffset > uint64(fileSize) {
		return Header{}, errors.New("некорректное смещение индекса архива")
	}
	if h.IndexLength == 0 || h.IndexLength != uint64(fileSize)-h.IndexOffset {
		return Header{}, errors.New("некорректная длина индекса архива")
	}
	if h.EntryCount == 0 {
		return Header{}, errors.New("индекс архива пуст")
	}
	if h.EntryCount > manifest.MaxEntries {
		return Header{}, errors.New("индекс архива содержит слишком много записей")
	}
	return h, nil
}

// Source — файл, добавляемый в архив.
type Source struct {
	// FSPath — путь к файлу в файловой системе клиента (нативные разделители).
	FSPath string
	// Entry — метаданные записи; Offset и Compressed заполняет WriteFile.
	Entry manifest.Entry
}

// WriteOptions управляет созданием архива.
type WriteOptions struct {
	Preset    string
	Workers   int
	BlockSize int64
}

// Progress — текущее состояние создания архива.
type Progress struct {
	Done    int64 // обработанный вес исходных данных
	Total   int64 // общий вес исходных данных
	Written int64 // записано байт в файл архива (включая заголовок)
}

// WriteResult — итог создания архива.
type WriteResult struct {
	Entries  []manifest.Entry
	Warnings []string
	Size     int64
}

// WriteFile создаёт архив v3 в path. Файлы сжимаются параллельно, но кадры
// записываются строго в порядке sources. Файлы, которые не удалось прочитать,
// пропускаются с предупреждением.
func WriteFile(ctx context.Context, path string, sources []Source, opts WriteOptions, onProgress func(Progress)) (WriteResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if opts.Preset == "" {
		opts.Preset = DefaultPreset
	}
	level, err := presetLevel(opts.Preset)
	if err != nil {
		return WriteResult{}, err
	}
	if opts.Workers <= 0 {
		opts.Workers = DefaultWorkers
	}
	if opts.Workers > 16 {
		opts.Workers = 16
	}
	if opts.BlockSize <= 0 {
		opts.BlockSize = DefaultBlockSize
	}
	if len(sources) == 0 {
		return WriteResult{}, errors.New("нет файлов для архива")
	}
	if len(sources) > manifest.MaxEntries {
		return WriteResult{}, errors.New("слишком много файлов для одного архива")
	}
	var totalWeight int64
	for i := range sources {
		e := &sources[i].Entry
		if e.Path == "" || e.Entry == "" {
			return WriteResult{}, errors.New("запись архива без пути")
		}
		if e.Size < 0 {
			return WriteResult{}, fmt.Errorf("отрицательный размер файла: %s", e.Path)
		}
		if e.Size == 0 {
			totalWeight++
		} else {
			totalWeight += e.Size
		}
	}

	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0644)
	if err != nil {
		return WriteResult{}, err
	}
	closed := false
	defer func() {
		if !closed {
			f.Close()
		}
	}()
	// Заголовок пишется в конце, когда известны смещение и длина индекса.
	if _, err := f.Write(make([]byte, HeaderSize)); err != nil {
		return WriteResult{}, err
	}

	type blockJob struct {
		seq    int
		src    int
		offset int64
		length int64
		last   bool
	}
	type blockResult struct {
		blockJob
		data []byte
		err  error
	}

	encoders := make([]*zstd.Encoder, 0, opts.Workers)
	for i := 0; i < opts.Workers; i++ {
		enc, err := zstd.NewWriter(nil,
			zstd.WithEncoderLevel(zstd.EncoderLevelFromZstd(level)),
			zstd.WithWindowSize(encoderWindowSize),
			zstd.WithEncoderConcurrency(1),
			zstd.WithEncoderCRC(true),
			// Вдвое меньше буфер истории: важно для адресного пространства 32-битного клиента.
			zstd.WithLowerEncoderMem(true),
		)
		if err != nil {
			for _, e := range encoders {
				e.Close()
			}
			return WriteResult{}, err
		}
		encoders = append(encoders, enc)
	}
	defer func() {
		for _, e := range encoders {
			e.Close()
		}
	}()

	writeCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Не более одного результата в очереди на каждый воркер: ограничивает
	// одновременно занятые блоки и память 32-битного процесса.
	inFlight := opts.Workers + 1
	tasks := make(chan blockJob)
	results := make(chan blockResult, inFlight)
	gate := make(chan struct{}, inFlight)

	var workers sync.WaitGroup
	for _, enc := range encoders {
		workers.Add(1)
		go func(enc *zstd.Encoder) {
			defer workers.Done()
			buf := make([]byte, opts.BlockSize)
			for job := range tasks {
				res := blockResult{blockJob: job}
				if writeCtx.Err() != nil {
					res.err = writeCtx.Err()
				} else {
					src := &sources[job.src]
					if job.length > 0 {
						sf, oerr := os.Open(src.FSPath)
						if oerr != nil {
							res.err = oerr
						} else {
							n, rerr := sf.ReadAt(buf[:job.length], job.offset)
							sf.Close()
							if rerr != nil && !(errors.Is(rerr, io.EOF) && int64(n) == job.length) {
								res.err = rerr
							} else if int64(n) != job.length {
								res.err = fmt.Errorf("файл изменился: прочитано %d из %d байт", n, job.length)
							}
						}
					}
					if res.err == nil {
						res.data = enc.EncodeAll(buf[:job.length], nil)
					}
				}
				select {
				case results <- res:
				case <-writeCtx.Done():
					return
				}
			}
		}(enc)
	}

	// Постановщик задач читает sources последовательно и не даёт обогнать
	// писателя больше чем на inFlight блоков — это ограничивает память.
	go func() {
		defer close(tasks)
		seq := 0
		for si := range sources {
			size := sources[si].Entry.Size
			if size == 0 {
				select {
				case gate <- struct{}{}:
				case <-writeCtx.Done():
					return
				}
				select {
				case tasks <- blockJob{seq: seq, src: si, length: 0, last: true}:
					seq++
				case <-writeCtx.Done():
					return
				}
				continue
			}
			for off := int64(0); off < size; off += opts.BlockSize {
				length := opts.BlockSize
				if remain := size - off; remain < length {
					length = remain
				}
				select {
				case gate <- struct{}{}:
				case <-writeCtx.Done():
					return
				}
				job := blockJob{seq: seq, src: si, offset: off, length: length, last: off+length >= size}
				select {
				case tasks <- job:
					seq++
				case <-writeCtx.Done():
					return
				}
			}
		}
	}()

	go func() {
		workers.Wait()
		close(results)
	}()

	var (
		entries       []manifest.Entry
		warnings      []string
		written       = int64(HeaderSize)
		doneWeight    int64
		curSrc        = -1
		curFailed     bool
		curStart      int64
		curCompressed int64
		writeErr      error
	)
	report := func() {
		if onProgress != nil {
			onProgress(Progress{Done: doneWeight, Total: totalWeight, Written: written})
		}
	}
	process := func(res blockResult) {
		if res.src != curSrc {
			curSrc = res.src
			curFailed = false
			curStart = written
			curCompressed = 0
		}
		if res.length > 0 {
			doneWeight += res.length
		} else {
			doneWeight++
		}
		if res.err != nil {
			if ctx.Err() != nil {
				writeErr = ctx.Err()
				cancel()
			} else if !curFailed {
				warnings = append(warnings, fmt.Sprintf("файл не добавлен в архив (%s): %v", sources[res.src].Entry.Path, res.err))
				curFailed = true
			}
		} else if !curFailed {
			n, werr := f.Write(res.data)
			if werr != nil {
				writeErr = fmt.Errorf("запись архива: %w", werr)
				cancel()
			} else if n != len(res.data) {
				writeErr = io.ErrShortWrite
				cancel()
			} else {
				curCompressed += int64(n)
				written += int64(n)
			}
		}
		if res.last && writeErr == nil && !curFailed {
			e := sources[res.src].Entry
			e.Offset = curStart
			e.Compressed = curCompressed
			entries = append(entries, e)
		}
		report()
		<-gate
	}
	// Воркеры завершают блоки в произвольном порядке, поэтому перед записью
	// результаты переставляются по номеру задачи.
	pending := make(map[int]blockResult, inFlight)
	nextSeq := 0
	for res := range results {
		if writeErr != nil {
			continue
		}
		if writeCtx.Err() != nil {
			writeErr = writeCtx.Err()
			cancel()
			continue
		}
		pending[res.seq] = res
		for writeErr == nil {
			ready, ok := pending[nextSeq]
			if !ok {
				break
			}
			delete(pending, nextSeq)
			nextSeq++
			process(ready)
		}
	}
	if writeErr != nil {
		return WriteResult{}, writeErr
	}
	if err := ctx.Err(); err != nil {
		return WriteResult{}, err
	}
	if len(entries) == 0 {
		return WriteResult{}, errors.New("архив не содержит файлов")
	}

	indexOffset := written
	gz := gzip.NewWriter(f)
	bw := bufio.NewWriterSize(gz, 256*1024)
	enc := json.NewEncoder(bw)
	for i := range entries {
		if err := enc.Encode(&entries[i]); err != nil {
			gz.Close()
			return WriteResult{}, fmt.Errorf("запись индекса архива: %w", err)
		}
	}
	if err := bw.Flush(); err != nil {
		gz.Close()
		return WriteResult{}, fmt.Errorf("запись индекса архива: %w", err)
	}
	if err := gz.Close(); err != nil {
		return WriteResult{}, fmt.Errorf("запись индекса архива: %w", err)
	}
	endPos, err := f.Seek(0, io.SeekCurrent)
	if err != nil {
		return WriteResult{}, err
	}
	indexLength := endPos - indexOffset
	if indexLength <= 0 {
		return WriteResult{}, errors.New("пустой индекс архива")
	}
	hdr := Header{
		Version:     FormatVersion,
		IndexOffset: uint64(indexOffset),
		IndexLength: uint64(indexLength),
		EntryCount:  uint64(len(entries)),
	}
	hb := marshalHeader(hdr)
	if _, err := f.WriteAt(hb[:], 0); err != nil {
		return WriteResult{}, fmt.Errorf("запись заголовка архива: %w", err)
	}
	if err := f.Sync(); err != nil {
		return WriteResult{}, err
	}
	if err := f.Close(); err != nil {
		closed = true
		return WriteResult{}, err
	}
	closed = true
	written = endPos
	report()
	return WriteResult{Entries: entries, Warnings: warnings, Size: endPos}, nil
}

// Reader читает архив v3.
type Reader struct {
	f    *os.File
	size int64
	hdr  Header
}

// Open открывает архив и проверяет заголовок. Индекс при этом не читается.
func Open(path string) (*Reader, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		f.Close()
		return nil, errors.New("архив не является обычным файлом")
	}
	hdr, err := readHeader(f, fi.Size())
	if err != nil {
		f.Close()
		return nil, err
	}
	return &Reader{f: f, size: fi.Size(), hdr: hdr}, nil
}

func (r *Reader) Header() Header { return r.hdr }

func (r *Reader) Close() error { return r.f.Close() }

// IndexReader потоково читает gzip-индекс архива и проверяет диапазоны.
type IndexReader struct {
	r       *Reader
	zr      *gzip.Reader
	dec     *json.Decoder
	n       uint64
	prevEnd int64
	closed  bool
}

// OpenIndex открывает потоковое чтение индекса.
func (r *Reader) OpenIndex() (*IndexReader, error) {
	sr := io.NewSectionReader(r.f, int64(r.hdr.IndexOffset), int64(r.hdr.IndexLength))
	zr, err := gzip.NewReader(bufio.NewReaderSize(sr, 256*1024))
	if err != nil {
		return nil, fmt.Errorf("индекс архива не читается: %w", err)
	}
	zr.Multistream(false)
	return &IndexReader{r: r, zr: zr, dec: json.NewDecoder(zr)}, nil
}

func (ir *IndexReader) checkRange(e *manifest.Entry) error {
	if e.Size < 0 {
		return errors.New("отрицательный размер записи индекса")
	}
	if e.Offset < HeaderSize {
		return errors.New("смещение записи индекса указывает в заголовок архива")
	}
	if e.Compressed <= 0 {
		return errors.New("некорректная длина сжатого диапазона записи индекса")
	}
	indexOffset := int64(ir.r.hdr.IndexOffset)
	if e.Offset > indexOffset || e.Compressed > indexOffset-e.Offset {
		return errors.New("диапазон записи индекса выходит за пределы данных архива")
	}
	if e.Offset < ir.prevEnd {
		return errors.New("диапазоны записей индекса перекрываются или не упорядочены")
	}
	return nil
}

// Next возвращает следующую запись индекса. По завершении возвращает io.EOF.
func (ir *IndexReader) Next() (*manifest.Entry, error) {
	if ir.n >= ir.r.hdr.EntryCount {
		// Проверяем, что в индексе действительно нет лишних записей.
		var extra manifest.Entry
		if err := ir.dec.Decode(&extra); err != io.EOF {
			if err == nil {
				return nil, errors.New("индекс архива содержит больше записей, чем указано в заголовке")
			}
			return nil, fmt.Errorf("индекс архива повреждён: %w", err)
		}
		return nil, io.EOF
	}
	var e manifest.Entry
	if err := ir.dec.Decode(&e); err != nil {
		if err == io.EOF {
			return nil, fmt.Errorf("индекс архива оборван: прочитано %d из %d записей", ir.n, ir.r.hdr.EntryCount)
		}
		return nil, fmt.Errorf("индекс архива повреждён: %w", err)
	}
	if err := ir.checkRange(&e); err != nil {
		return nil, err
	}
	ir.prevEnd = e.Offset + e.Compressed
	ir.n++
	return &e, nil
}

func (ir *IndexReader) Close() error {
	if ir.closed {
		return nil
	}
	ir.closed = true
	return ir.zr.Close()
}

// ReadIndex читает весь индекс. Используется в тестах и утилитах; сервер
// обрабатывает индекс потоково через OpenIndex.
func (r *Reader) ReadIndex() ([]manifest.Entry, error) {
	ir, err := r.OpenIndex()
	if err != nil {
		return nil, err
	}
	defer ir.Close()
	entries := make([]manifest.Entry, 0, r.hdr.EntryCount)
	for {
		e, err := ir.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		entries = append(entries, *e)
	}
	return entries, nil
}

type entryStream struct {
	dec *zstd.Decoder
}

func (s *entryStream) Read(p []byte) (int, error) { return s.dec.Read(p) }
func (s *entryStream) Close() error {
	s.dec.Close()
	return nil
}

// OpenEntry открывает поток распакованных данных диапазона архива.
func (r *Reader) OpenEntry(offset, compressed int64) (io.ReadCloser, error) {
	if offset < HeaderSize || compressed <= 0 {
		return nil, errors.New("некорректный диапазон записи архива")
	}
	indexOffset := int64(r.hdr.IndexOffset)
	if offset > indexOffset || compressed > indexOffset-offset {
		return nil, errors.New("диапазон записи выходит за пределы данных архива")
	}
	sr := io.NewSectionReader(r.f, offset, compressed)
	dec, err := zstd.NewReader(sr, zstd.WithDecoderConcurrency(1))
	if err != nil {
		return nil, fmt.Errorf("поток zstd не открывается: %w", err)
	}
	return &entryStream{dec: dec}, nil
}

// ExtractEntry распаковывает запись в w и проверяет итоговый размер.
func (r *Reader) ExtractEntry(e manifest.Entry, w io.Writer) (int64, error) {
	rc, err := r.OpenEntry(e.Offset, e.Compressed)
	if err != nil {
		return 0, err
	}
	n, cerr := io.Copy(w, rc)
	rc.Close()
	if cerr != nil {
		return n, fmt.Errorf("распаковка записи: %w", cerr)
	}
	if e.Size >= 0 && n != e.Size {
		return n, fmt.Errorf("размер распакованной записи %d не совпадает с индексом %d", n, e.Size)
	}
	return n, nil
}

// ExtractEntryBytes возвращает распакованное содержимое записи.
func (r *Reader) ExtractEntryBytes(e manifest.Entry) ([]byte, error) {
	var buf bytes.Buffer
	if e.Size > 0 && e.Size < int64(^uint(0)>>1) {
		buf.Grow(int(e.Size))
	}
	if _, err := r.ExtractEntry(e, &buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
