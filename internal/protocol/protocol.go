// Пакет protocol описывает сетевой протокол между сервером и клиентами.
//
// Транспорт — незашифрованный TCP/HTTP, предназначен только для доверенных
// локальных сетей (без TLS и сертификатов).
//
// Канал управления (одно TCP-соединение, инициируемое клиентом, по умолчанию
// порт 9443):
//
//	клиент -> сервер : ровно одно сообщение hello сразу после подключения
//	сервер -> клиент : hello_ack (содержит идентификатор клиента, назначенный сервером)
//	сервер -> клиент : request  (далее ТОЛЬКО сервер отправляет запросы)
//	клиент -> сервер : response (один ответ на запрос, с тем же id)
//
// Клиент никогда не отправляет запросы, события или уведомления о состоянии по
// своей инициативе. Состояние возвращается только в ответ на серверный запрос
// "status".
//
// Клиент не имеет токена: он сообщает серверу свой сохранённый идентификатор
// (подсказку) и данные о машине, а сервер при первом контакте сам регистрирует
// клиента и назначает ему идентификатор в hello_ack. Клиент сохраняет этот
// идентификатор в своём конфигурационном файле.
//
// Передача архива выполняется отдельными HTTP-запросами, которые клиент
// инициирует после получения команды "upload" (см. upload.go в пакете server).
// HTTP-API загрузки обслуживается на том же TCP-порту, что и канал управления;
// клиент подтверждает свою личность заголовком X-Client-ID.
package protocol

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
)

// MaxMessageSize ограничивает размер одной JSON-строки. Результаты fs_list для
// каталога с большим числом записей могут быть объёмными, но должны оставаться
// заметно ниже этого предела.
const MaxMessageSize = 256 << 20

const (
	TypeHello    = "hello"
	TypeHelloAck = "hello_ack"
	TypeRequest  = "request"
	TypeResponse = "response"
)

// Root описывает дерево каталогов, которое клиент разрешает просматривать
// серверу.
type Root struct {
	Path  string `json:"path"` // канонический абсолютный путь
	Label string `json:"label"`
}

type Hello struct {
	Type string `json:"type"`
	// ClientID необязателен: это идентификатор, ранее назначенный сервером и
	// сохранённый в конфигурации клиента. Если он пуст или неизвестен серверу,
	// сервер регистрирует клиента заново и назначает новый идентификатор.
	ClientID string `json:"client_id,omitempty"`
	Version  string `json:"version"`
	OS       string `json:"os"`
	Arch     string `json:"arch"`
	Hostname string `json:"hostname"`
	Roots    []Root `json:"roots"`
}

type HelloAck struct {
	Type           string `json:"type"`
	OK             bool   `json:"ok"`
	Error          string `json:"error,omitempty"`
	PollIntervalMs int    `json:"poll_interval_ms,omitempty"`
	ServerTime     int64  `json:"server_time,omitempty"`
	// ClientID — идентификатор, назначенный сервером. Клиент сохраняет его и
	// предъявляет как подсказку при повторном подключении.
	ClientID string `json:"client_id,omitempty"`
	// TempDir — настроенная администратором временная папка для архивов.
	// Пустая строка означает автопоиск на клиенте.
	TempDir string `json:"temp_dir,omitempty"`
}

type Request struct {
	Type   string          `json:"type"`
	ID     uint64          `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params,omitempty"`
}

type Response struct {
	Type   string          `json:"type"`
	ID     uint64          `json:"id"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  string          `json:"error,omitempty"`
}

// Методы управления (сервер -> клиент).
const (
	MethodStatus        = "status"
	MethodStartRun      = "start_run"
	MethodUpload        = "upload"
	MethodAckRun        = "ack_run"
	MethodCancelRun     = "cancel_run"
	MethodUpdateClient  = "update_client"
	MethodFSList        = "fs_list"
	MethodSetConfig     = "set_config"
	MethodRestoreFile   = "restore_file"
	MethodRestoreFolder = "restore_folder"
)

// Фазы выполнения, сообщаемые клиентом в ответах на запрос status.
const (
	PhaseScanning     = "scanning"
	PhaseArchiving    = "archiving"
	PhaseArchiveReady = "archive_ready"
	PhaseUploading    = "uploading"
	PhaseUploaded     = "uploaded"
	PhaseEmpty        = "empty"
	PhaseError        = "error"
)

// Типы архивов.
const (
	ArchiveFull = "full"
	ArchiveDiff = "diff"
)

type RunProgress struct {
	FilesScanned  int64 `json:"files_scanned"`
	FilesTotal    int64 `json:"files_total"`
	FilesHashed   int64 `json:"files_hashed"`
	BytesScanned  int64 `json:"bytes_scanned"`
	BytesArchived int64 `json:"bytes_archived"`
	// ArchivePercent — процент создания архива (0–100).
	ArchivePercent int `json:"archive_percent,omitempty"`
	// ArchiveHashPercent — процент вычисления SHA-256 готового архива (0–100).
	ArchiveHashPercent int   `json:"archive_hash_percent,omitempty"`
	UploadBytes        int64 `json:"upload_bytes"`
	UploadTotal        int64 `json:"upload_total"`
}

type RunStatus struct {
	RunID          string      `json:"run_id"`
	JobID          string      `json:"job_id"`
	Type           string      `json:"type"`
	ArchiveID      string      `json:"archive_id"`
	BaseArchiveID  string      `json:"base_archive_id,omitempty"`
	Phase          string      `json:"phase"`
	Detail         string      `json:"detail,omitempty"`
	Progress       RunProgress `json:"progress"`
	Error          string      `json:"error,omitempty"`
	Warnings       []string    `json:"warnings,omitempty"`
	ArchiveSize    int64       `json:"archive_size,omitempty"`
	ArchiveSHA256  string      `json:"archive_sha256,omitempty"`
	ManifestSHA256 string      `json:"manifest_sha256,omitempty"`
	UploadID       string      `json:"upload_id,omitempty"`
	UpdatedAt      int64       `json:"updated_at,omitempty"`
}

type StatusResult struct {
	Run    *RunStatus    `json:"run,omitempty"`
	Update *UpdateStatus `json:"update,omitempty"`
	Now    int64         `json:"now"`
}

// Фазы автоматического обновления клиента. Клиент сообщает их в
// StatusResult.Update, пока обновление выполняется или завершилось ошибкой.
const (
	UpdatePhaseDownloading = "downloading"
	UpdatePhaseVerifying   = "verifying"
	UpdatePhaseRestarting  = "restarting"
	UpdatePhaseError       = "error"
)

// UpdateStatus — состояние автоматического обновления на клиенте.
type UpdateStatus struct {
	TargetVersion string `json:"target_version"`
	Phase         string `json:"phase"`
	Downloaded    int64  `json:"downloaded,omitempty"`
	Total         int64  `json:"total,omitempty"`
	Error         string `json:"error,omitempty"`
}

// UpdateClientParams — команда сервера скачать новую версию клиента,
// проверить SHA-256, заменить исполняемый файл и перезапуститься. URL — путь
// на HTTP-порту агента (например /agent/client-update/windows-386/2.1.0).
type UpdateClientParams struct {
	Version string `json:"version"`
	URL     string `json:"url"`
	SHA256  string `json:"sha256"`
	Size    int64  `json:"size"`
}

type UpdateClientResult struct {
	Accepted bool   `json:"accepted"`
	Version  string `json:"version,omitempty"`
	Phase    string `json:"phase,omitempty"`
}

type StartRunParams struct {
	RunID         string   `json:"run_id"`
	JobID         string   `json:"job_id"`
	JobName       string   `json:"job_name"`
	Type          string   `json:"type"` // full | diff
	ArchiveID     string   `json:"archive_id"`
	BaseArchiveID string   `json:"base_archive_id,omitempty"`
	Folders       []string `json:"folders"`
	ExcludeMasks  []string `json:"exclude_masks,omitempty"`
	ExcludePaths  []string `json:"exclude_paths,omitempty"`
	Preset        string   `json:"preset"` // fast | balanced | max
	DeepVerify    bool     `json:"deep_verify,omitempty"`
	KeepBaseIDs   []string `json:"keep_base_ids,omitempty"`
	Windows       bool     `json:"windows"`
}

type StartRunResult struct {
	Accepted bool   `json:"accepted"`
	Known    bool   `json:"known"`
	Phase    string `json:"phase,omitempty"`
}

type UploadParams struct {
	RunID      string `json:"run_id"`
	UploadID   string `json:"upload_id"`
	Offset     int64  `json:"offset"`
	ChunkBytes int64  `json:"chunk_bytes,omitempty"`
}

type UploadAck struct {
	Accepted bool   `json:"accepted"`
	Phase    string `json:"phase,omitempty"`
}

type AckRunParams struct {
	RunID  string `json:"run_id"`
	Reason string `json:"reason"` // published | empty | failed | already_published
}

// CancelRunParams — команда администратора прервать текущий запуск. Сервер
// отправляет её только подключённому клиенту; после отмены запуск завершается
// ошибкой «отменено администратором».
type CancelRunParams struct {
	RunID string `json:"run_id"`
}

type CancelRunResult struct {
	Accepted bool   `json:"accepted"`
	Phase    string `json:"phase,omitempty"`
}

type FSListParams struct {
	Path string `json:"path"`
}

type FSEntry struct {
	Name  string `json:"name"`
	Path  string `json:"path"`
	IsDir bool   `json:"is_dir"`
	Size  int64  `json:"size,omitempty"`
}

type FSListResult struct {
	Path    string    `json:"path"`
	Entries []FSEntry `json:"entries"`
}

// SetConfigParams — настройки клиента, передаваемые сервером без перезапуска.
type SetConfigParams struct {
	TempDir string `json:"temp_dir"`
}

type SetConfigResult struct {
	TempDir string `json:"temp_dir,omitempty"`
}

// RestoreFileParams — команда восстановить сохранённую версию файла на клиент
// в исходную папку. Клиент создаёт отсутствующую папку и сохраняет файл под
// новым именем с датой версии в начале имени; содержимое получает по HTTP из
// URL, подставляя адрес сервера. Ошибки возвращаются в ответе.
type RestoreFileParams struct {
	VersionID int64  `json:"version_id"`
	Path      string `json:"path"`
	MtimeNs   int64  `json:"mtime_ns"`
	Size      int64  `json:"size"`
	SHA256    string `json:"sha256"`
	URL       string `json:"url"`
}

type RestoreFileResult struct {
	Restored bool   `json:"restored"`
	Path     string `json:"path,omitempty"`
	Name     string `json:"name,omitempty"`
	Warning  string `json:"warning,omitempty"`
}

// RestoreFolderFile — файл, который нужно вернуть в восстанавливаемую папку.
// RelPath — путь относительно восстанавливаемой папки (с разделителями '/').
type RestoreFolderFile struct {
	VersionID int64  `json:"version_id"`
	Path      string `json:"path"`
	RelPath   string `json:"rel_path"`
	MtimeNs   int64  `json:"mtime_ns"`
	Size      int64  `json:"size"`
	SHA256    string `json:"sha256"`
	URL       string `json:"url"`
}

// RestoreFolderParams — команда восстановить папку на клиент в исходную
// родительскую папку под новым именем с датой в начале. Содержимое каждого
// файла клиент получает по HTTP из URL.
type RestoreFolderParams struct {
	Path    string              `json:"path"`
	MtimeNs int64               `json:"mtime_ns"`
	Files   []RestoreFolderFile `json:"files"`
}

type RestoreFolderResult struct {
	Restored bool   `json:"restored"`
	Path     string `json:"path,omitempty"`
	Name     string `json:"name,omitempty"`
	Warning  string `json:"warning,omitempty"`
	Files    int    `json:"files,omitempty"`
	Bytes    int64  `json:"bytes,omitempty"`
}

// Типы HTTP-API загрузки (JSON-тела).
type UploadError struct {
	Error  string `json:"error"`
	Code   string `json:"code"`
	Offset int64  `json:"offset,omitempty"`
}

type UploadStatusResponse struct {
	UploadID     string `json:"upload_id"`
	Offset       int64  `json:"offset"`
	ExpectedSize int64  `json:"expected_size"`
	State        string `json:"state"`
}

type CompleteRequest struct {
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

type CompleteResponse struct {
	Status string `json:"status"`
}

// WriteMessage сериализует v в одну JSON-строку и записывает её.
func WriteMessage(w io.Writer, mu *sync.Mutex, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if len(b) > MaxMessageSize {
		return fmt.Errorf("protocol: сообщение слишком большое (%d байт)", len(b))
	}
	b = append(b, '\n')
	if mu != nil {
		mu.Lock()
		defer mu.Unlock()
	}
	_, err = w.Write(b)
	return err
}

// ReadMessage читает одну JSON-строку размером до MaxMessageSize байт.
func ReadMessage(r *bufio.Reader) ([]byte, error) {
	var buf bytes.Buffer
	for {
		chunk, err := r.ReadSlice('\n')
		buf.Write(chunk)
		if buf.Len() > MaxMessageSize {
			return nil, errors.New("protocol: сообщение слишком большое")
		}
		if err == nil {
			break
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if err == io.EOF && buf.Len() > 0 {
			break
		}
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\r\n"), nil
}

// Decode разбирает сообщение и проверяет его тег типа.
func Decode(raw []byte, wantType string, dst any) error {
	var probe struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(raw, &probe); err != nil {
		return fmt.Errorf("protocol: некорректный JSON: %w", err)
	}
	if probe.Type != wantType {
		return fmt.Errorf("protocol: неожиданный тип сообщения %q (ожидался %q)", probe.Type, wantType)
	}
	return json.Unmarshal(raw, dst)
}
