// Пакет manifest описывает список файлов, который клиент загружает вместе с
// каждым архивом. Он сопоставляет канонические пути файлов (с сохранением
// Unicode и букв дисков) именам записей и диапазонам внутри архива v3.
package manifest

import (
	"bufio"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
)

type Entry struct {
	Path       string `json:"path"`  // канонический путь, например C:/Users/anna/a.txt или /home/anna/a.txt
	Entry      string `json:"entry"` // имя записи в архиве
	Size       int64  `json:"size"`
	MtimeNs    int64  `json:"mtime_ns"`
	SHA256     string `json:"sha256"`
	Mode       uint32 `json:"mode,omitempty"`
	Offset     int64  `json:"offset"`     // смещение диапазона в файле архива
	Compressed int64  `json:"compressed"` // длина сжатых кадров диапазона
}

// MaxEntries защищает сервер от чрезмерно больших манифестов.
const MaxEntries = 50_000_000

// WriteGzip записывает записи в виде gzip-сжатых строк JSON.
func WriteGzip(path string, entries []Entry) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	zw := gzip.NewWriter(f)
	bw := bufio.NewWriterSize(zw, 256*1024)
	enc := json.NewEncoder(bw)
	for i := range entries {
		if err := enc.Encode(&entries[i]); err != nil {
			zw.Close()
			f.Close()
			return err
		}
	}
	if err := bw.Flush(); err != nil {
		zw.Close()
		f.Close()
		return err
	}
	if err := zw.Close(); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// Reader построчно читает записи из gzip-манифеста в формате JSON Lines.
type Reader struct {
	zr  *gzip.Reader
	f   *os.File
	dec *json.Decoder
	n   int
}

func OpenGzip(path string) (*Reader, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	zr, err := gzip.NewReader(bufio.NewReaderSize(f, 256*1024))
	if err != nil {
		f.Close()
		return nil, err
	}
	return &Reader{zr: zr, f: f, dec: json.NewDecoder(zr)}, nil
}

func (r *Reader) Next() (*Entry, error) {
	if r.n >= MaxEntries {
		return nil, errors.New("manifest: слишком много записей")
	}
	var e Entry
	if err := r.dec.Decode(&e); err != nil {
		if err == io.EOF {
			return nil, io.EOF
		}
		return nil, fmt.Errorf("manifest: %w", err)
	}
	r.n++
	return &e, nil
}

func (r *Reader) Close() error {
	err1 := r.zr.Close()
	err2 := r.f.Close()
	if err1 != nil {
		return err1
	}
	return err2
}
