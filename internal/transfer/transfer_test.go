package transfer

import (
	"math"
	"runtime"
	"sync"
	"testing"
)

func TestParseOffsetLarge(t *testing.T) {
	// Значения 6 ТиБ и > 4 ГиБ должны разбираться и на 32-битных платформах.
	const sixTiB = int64(6) << 40
	v, err := ParseOffset("6597069766656")
	if err != nil || v != sixTiB {
		t.Fatalf("ParseOffset(6TiB) = %d, %v", v, err)
	}
	v, err = ParseOffset("4294967297") // 4 ГиБ + 1
	if err != nil || v != 4294967297 {
		t.Fatalf("ParseOffset(4GiB+1) = %d, %v", v, err)
	}
	for _, bad := range []string{"", "-1", "abc", "1.5", "9223372036854775808"} {
		if _, err := ParseOffset(bad); err == nil {
			t.Errorf("ParseOffset(%q) должен завершиться ошибкой", bad)
		}
	}
	if (^uint(0) >> 63) == 0 { // 32-битная платформа int, например GOARCH=386
		t.Logf("выполняется на 32-битной платформе int (GOARCH=%s)", runtime.GOARCH)
		// Защита на этапе компиляции/выполнения: int здесь 32-битный и не должен
		// обрезать значение.
		var x int64 = sixTiB
		if int64(int32(x)) == x {
			t.Fatal("неожиданно")
		}
	}
}

func TestChunkEndAndAdd(t *testing.T) {
	const fourGiB = int64(4) << 30
	end, err := ChunkEnd(fourGiB, fourGiB*2, DefaultChunk)
	if err != nil || end != fourGiB+DefaultChunk {
		t.Fatalf("ChunkEnd = %d, %v", end, err)
	}
	end, err = ChunkEnd(fourGiB*2-100, fourGiB*2, DefaultChunk)
	if err != nil || end != fourGiB*2 {
		t.Fatalf("ChunkEnd хвост = %d, %v", end, err)
	}
	if _, err := ChunkEnd(10, 5, 0); err == nil {
		t.Fatal("ожидалась ошибка выхода за диапазон")
	}
	sum, err := Add(fourGiB, fourGiB)
	if err != nil || sum != 8<<30 {
		t.Fatalf("Add = %d, %v", sum, err)
	}
	if _, err := Add(math.MaxInt64, 1); err != ErrOverflow {
		t.Fatalf("ожидалось переполнение, получено %v", err)
	}
	if _, err := Add(-1, 1); err == nil {
		t.Fatal("сложение с отрицательным должно завершиться ошибкой")
	}
}

func TestAppendPlanLarge(t *testing.T) {
	const total = int64(5)<<40 + 12345 // > 4 ТиБ
	const committed = int64(4)<<40 + 7
	// Следующий запрос начинается с подтверждённого смещения и передаёт 1 ГиБ.
	end, err := AppendPlan(committed, 1<<30, committed, total)
	if err != nil || end != committed+(1<<30) {
		t.Fatalf("AppendPlan = %d, %v", end, err)
	}
	if _, err := AppendPlan(committed+1, 10, committed, total); err == nil {
		t.Fatal("несовпадающее смещение должно завершиться ошибкой")
	}
	if _, err := AppendPlan(committed, total, committed, total); err == nil {
		t.Fatal("запись за ожидаемый размер должна завершиться ошибкой")
	}
	// Конец ровно на размере допустим.
	if end, err := AppendPlan(total-10, 10, total-10, total); err != nil || end != total {
		t.Fatalf("дозапись хвоста: %d, %v", end, err)
	}
}

func TestResumeOffset(t *testing.T) {
	const fourGiB = int64(4) << 30
	cases := []struct{ committed, part, want int64 }{
		{0, 0, 0},
		{100, 150, 100}, // байты после зафиксированного смещения отбрасываются
		{100, 100, 100},
		{100, 40, 40}, // файл короче БД: продолжаем с размера файла
		{fourGiB + 50, fourGiB + 50 + DefaultChunk, fourGiB + 50},
		{-5, 10, 0},
	}
	for _, c := range cases {
		if got := ResumeOffset(c.committed, c.part); got != c.want {
			t.Errorf("ResumeOffset(%d,%d)=%d, ожидалось %d", c.committed, c.part, got, c.want)
		}
	}
}

func TestProgressConcurrent(t *testing.T) {
	var p Progress
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := int64(0); i < 1000; i++ {
				p.Set(int64(g)<<40 + i)
			}
		}(g)
	}
	wg.Wait()
	if p.Value() < int64(7)<<40 {
		t.Fatalf("неожиданное значение %d", p.Value())
	}
	p.Reset(5)
	if p.Value() != 5 {
		t.Fatalf("сброс не сработал: %d", p.Value())
	}
	p.Set(3)
	if p.Value() != 5 {
		t.Fatalf("Set должен быть монотонным: %d", p.Value())
	}
}

func TestValidateArchiveSize(t *testing.T) {
	if err := ValidateArchiveSize(0); err == nil {
		t.Fatal("нулевой размер должен завершиться ошибкой")
	}
	if err := ValidateArchiveSize(int64(3) << 40); err != nil {
		t.Fatal(err)
	}
}
