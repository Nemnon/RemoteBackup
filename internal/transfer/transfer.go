// Пакет transfer содержит 64-битную арифметику смещений, используемую
// протоколом возобновляемой загрузки на сервере и клиенте. Все смещения имеют
// тип int64, а все публичные функции безопасны на 32-битных платформах (int
// никогда не используется для байтовых счётчиков и смещений).
package transfer

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"sync/atomic"
)

const (
	// DefaultChunk задаёт, как часто сервер сбрасывает на диск (fsync)
	// полученные данные и фиксирует подтверждённое смещение в базе данных во
	// время потокового запроса.
	DefaultChunk int64 = 8 << 20 // 8 МиБ
	// MaxChunk ограничивает один шаг fsync.
	MaxChunk int64 = 64 << 20
)

var (
	ErrBadOffset  = errors.New("некорректное смещение")
	ErrBadSize    = errors.New("некорректный размер")
	ErrOverflow   = errors.New("переполнение счётчика байт")
	ErrOutOfRange = errors.New("смещение вне файла")
)

// ParseOffset разбирает десятичное байтовое смещение или размер. Значения
// больше 4 ГиБ принимаются и в 32-битных сборках.
func ParseOffset(s string) (int64, error) {
	if s == "" {
		return 0, fmt.Errorf("%w: пустое значение", ErrBadOffset)
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil || v < 0 {
		return 0, fmt.Errorf("%w: %q", ErrBadOffset, s)
	}
	return v, nil
}

// ValidateArchiveSize проверяет размер архива.
func ValidateArchiveSize(size int64) error {
	if size <= 0 {
		return fmt.Errorf("%w: %d", ErrBadSize, size)
	}
	return nil
}

// ChunkEnd возвращает конечное (исключающее) смещение следующего фрагмента,
// который начинается со смещения offset и не должен превышать total.
// max <= 0 означает DefaultChunk.
func ChunkEnd(offset, total, max int64) (int64, error) {
	if offset < 0 || total < 0 || offset > total {
		return 0, fmt.Errorf("%w: offset=%d total=%d", ErrOutOfRange, offset, total)
	}
	if max <= 0 {
		max = DefaultChunk
	}
	if max > MaxChunk {
		max = MaxChunk
	}
	remaining := total - offset
	if remaining < max {
		return total, nil
	}
	return offset + max, nil
}

// Add возвращает a+b для неотрицательных байтовых счётчиков с обнаружением
// переполнения.
func Add(a, b int64) (int64, error) {
	if a < 0 || b < 0 {
		return 0, fmt.Errorf("%w: %d + %d", ErrOutOfRange, a, b)
	}
	if a > math.MaxInt64-b {
		return 0, ErrOverflow
	}
	return a + b, nil
}

// ResumeOffset вычисляет подтверждённое смещение после повторного открытия
// частично загруженного файла. Источник истины — база данных: committed — это
// то, что было сброшено на диск и записано; partSize — фактическая длина файла.
// Если в файле есть лишние байты после подтверждённого смещения (сбой после
// записи, но до фиксации в БД), они отбрасываются возвратом committed (вызывающий
// обрезает файл). Если файл короче подтверждённого смещения (чего быть не
// должно), возвращается размер файла, чтобы клиент повторно отправил недостающий
// хвост.
func ResumeOffset(committed, partSize int64) int64 {
	if committed < 0 {
		committed = 0
	}
	if partSize < 0 {
		partSize = 0
	}
	if partSize < committed {
		return partSize
	}
	return committed
}

// AppendPlan проверяет входящий запрос на дозапись относительно состояния
// сеанса. offset должен совпадать с committed, а end = offset+length не должен
// превышать expectedSize. Байты за пределами 4 ГиБ не обрезаются.
func AppendPlan(offset, length, committed, expectedSize int64) (end int64, err error) {
	if offset < 0 || length < 0 || committed < 0 {
		return 0, ErrBadOffset
	}
	if expectedSize > 0 && (offset > expectedSize || length > expectedSize-offset) {
		return 0, fmt.Errorf("%w: offset=%d length=%d size=%d", ErrOutOfRange, offset, length, expectedSize)
	}
	if offset != committed {
		return 0, fmt.Errorf("%w: получено %d, подтверждено %d", ErrBadOffset, offset, committed)
	}
	end, err = Add(offset, length)
	if err != nil {
		return 0, err
	}
	return end, nil
}

// Progress — монотонный 64-битный байтовый счётчик, безопасный для
// одновременного использования горутиной загрузки и обработчиком снимка статуса
// (в том числе на 32-битных платформах, где обычное обращение к int64 не
// является атомарным).
type Progress struct {
	done atomic.Int64
}

// Set обновляет счётчик, если v больше текущего значения.
func (p *Progress) Set(v int64) {
	for {
		cur := p.done.Load()
		if v <= cur {
			return
		}
		if p.done.CompareAndSwap(cur, v) {
			return
		}
	}
}

// Reset безусловно устанавливает счётчик в v (используется при начале новой
// загрузки).
func (p *Progress) Reset(v int64) { p.done.Store(v) }

// Value возвращает текущее значение счётчика.
func (p *Progress) Value() int64 { return p.done.Load() }
