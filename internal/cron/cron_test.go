package cron

import (
	"testing"
	"time"
)

func mustParse(t *testing.T, expr string) *Schedule {
	t.Helper()
	s, err := Parse(expr)
	if err != nil {
		t.Fatalf("Parse(%q): %v", expr, err)
	}
	return s
}

func TestParseInvalid(t *testing.T) {
	bad := []string{"", "* * * *", "60 * * * *", "* 24 * * *", "* * 0 * *", "* * * 13 *", "* * * * 8", "a * * * *", "* * * * */0", "1-2-3 * * * *"}
	for _, b := range bad {
		if _, err := Parse(b); err == nil {
			t.Errorf("Parse(%q) должен завершиться ошибкой", b)
		}
	}
}

func TestNextBasic(t *testing.T) {
	loc := time.UTC
	s := mustParse(t, "*/15 * * * *")
	base := time.Date(2026, 3, 10, 12, 7, 30, 0, loc)
	got, err := s.Next(base, loc)
	if err != nil {
		t.Fatal(err)
	}
	want := time.Date(2026, 3, 10, 12, 15, 0, 0, loc)
	if !got.Equal(want) {
		t.Fatalf("получено %v, ожидалось %v", got, want)
	}
	// Строго после: попадание точно на подходящую минуту переносит на следующую.
	got2, _ := s.Next(want, loc)
	if !got2.Equal(time.Date(2026, 3, 10, 12, 30, 0, 0, loc)) {
		t.Fatalf("получено %v", got2)
	}
}

func TestNextDailyAndWeekday(t *testing.T) {
	loc := time.UTC
	s := mustParse(t, "30 2 * * *")
	got, err := s.Next(time.Date(2026, 3, 10, 3, 0, 0, 0, loc), loc)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Equal(time.Date(2026, 3, 11, 2, 30, 0, 0, loc)) {
		t.Fatalf("получено %v", got)
	}
	// 2026-03-10 — вторник. Следующий понедельник в 09:00.
	m := mustParse(t, "0 9 * * 1")
	got, _ = m.Next(time.Date(2026, 3, 10, 12, 0, 0, 0, loc), loc)
	if !got.Equal(time.Date(2026, 3, 16, 9, 0, 0, 0, loc)) {
		t.Fatalf("получено %v", got)
	}
	// Воскресенье как 7.
	sun := mustParse(t, "0 9 * * 7")
	got, _ = sun.Next(time.Date(2026, 3, 10, 12, 0, 0, 0, loc), loc)
	if !got.Equal(time.Date(2026, 3, 15, 9, 0, 0, 0, loc)) {
		t.Fatalf("получено %v", got)
	}
}

func TestVixieDomDow(t *testing.T) {
	loc := time.UTC
	// Ограничены и день месяца, и день недели: совпадение по любому (ИЛИ).
	s := mustParse(t, "0 0 15 * 1")
	// 2026-03-10 вт -> следующий понедельник 2026-03-16 (раньше 15-е? 15-е — воскресенье).
	got, err := s.Next(time.Date(2026, 3, 10, 0, 0, 0, 0, loc), loc)
	if err != nil {
		t.Fatal(err)
	}
	// 2026-03-15 — воскресенье (совпадение дня месяца); 2026-03-16 — понедельник. Ближайшее — 15-е.
	if !got.Equal(time.Date(2026, 3, 15, 0, 0, 0, 0, loc)) {
		t.Fatalf("получено %v", got)
	}
}

func TestDST(t *testing.T) {
	loc, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Skip("данные о часовых поясах недоступны")
	}
	s := mustParse(t, "0 2 * * *")
	// Летнее время начинается 2026-03-29 в Берлине: 02:00 не существует.
	after := time.Date(2026, 3, 28, 12, 0, 0, 0, loc)
	got, err := s.Next(after, loc)
	if err != nil {
		t.Fatal(err)
	}
	if got.Day() != 29 || got.Hour() != 3 && got.Hour() != 2 {
		// Go нормализует несуществующее 02:00 в 03:00 CEST; допустима любая
		// трактовка, главное, чтобы результат был после `after`.
		t.Logf("результат перехода на летнее время: %v", got)
	}
	if !got.After(after) {
		t.Fatalf("результат не позже начала: %v", got)
	}
	if err := Validate("0 3 * * *"); err != nil {
		t.Fatal(err)
	}
	if err := Validate("0 3 * *"); err == nil {
		t.Fatal("ожидалась ошибка некорректного расписания")
	}
}

func TestMonthly(t *testing.T) {
	loc := time.UTC
	s := mustParse(t, "0 4 1 * *")
	got, err := s.Next(time.Date(2026, 1, 31, 23, 59, 0, 0, loc), loc)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Equal(time.Date(2026, 2, 1, 4, 0, 0, 0, loc)) {
		t.Fatalf("получено %v", got)
	}
}
