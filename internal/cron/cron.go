// Пакет cron реализует небольшой разборщик cron-выражений из 5 полей, который
// используется для расписаний заданий. Поля: минута час день-месяца месяц
// день-недели. День недели 0 и 7 означают воскресенье. Применяется стандартная
// семантика Vixie: если ограничены и день месяца, и день недели, день подходит,
// когда совпадает хотя бы одно из условий.
package cron

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

type Schedule struct {
	minute uint64
	hour   uint64
	dom    uint64
	month  uint64
	dow    uint64
	domAny bool
	dowAny bool
	raw    string
}

func (s *Schedule) String() string { return s.raw }

func Parse(expr string) (*Schedule, error) {
	fields := strings.Fields(strings.TrimSpace(expr))
	if len(fields) != 5 {
		return nil, fmt.Errorf("cron: ожидается 5 полей (минута час день-месяца месяц день-недели), получено %d", len(fields))
	}
	s := &Schedule{raw: strings.Join(fields, " ")}
	var err error
	if s.minute, err = parseField(fields[0], 0, 59, false); err != nil {
		return nil, fmt.Errorf("cron, минуты: %w", err)
	}
	if s.hour, err = parseField(fields[1], 0, 23, false); err != nil {
		return nil, fmt.Errorf("cron, часы: %w", err)
	}
	if s.dom, err = parseField(fields[2], 1, 31, false); err != nil {
		return nil, fmt.Errorf("cron, день месяца: %w", err)
	}
	if s.month, err = parseField(fields[3], 1, 12, false); err != nil {
		return nil, fmt.Errorf("cron, месяц: %w", err)
	}
	if s.dow, err = parseField(fields[4], 0, 7, true); err != nil {
		return nil, fmt.Errorf("cron, день недели: %w", err)
	}
	s.domAny = fields[2] == "*"
	s.dowAny = fields[4] == "*"
	return s, nil
}

func parseField(field string, min, max int, isDow bool) (uint64, error) {
	var bits uint64
	for _, part := range strings.Split(field, ",") {
		if part == "" {
			return 0, fmt.Errorf("пустой элемент списка в %q", field)
		}
		step := 1
		rangePart := part
		if i := strings.IndexByte(part, '/'); i >= 0 {
			rangePart = part[:i]
			n, err := strconv.Atoi(part[i+1:])
			if err != nil || n <= 0 {
				return 0, fmt.Errorf("неверный шаг в %q", part)
			}
			step = n
		}
		var lo, hi int
		if rangePart == "*" {
			lo, hi = min, max
			if isDow {
				hi = 6
			}
		} else if i := strings.IndexByte(rangePart, '-'); i >= 0 {
			a, err1 := strconv.Atoi(rangePart[:i])
			b, err2 := strconv.Atoi(rangePart[i+1:])
			if err1 != nil || err2 != nil {
				return 0, fmt.Errorf("неверный диапазон %q", rangePart)
			}
			lo, hi = a, b
		} else {
			n, err := strconv.Atoi(rangePart)
			if err != nil {
				return 0, fmt.Errorf("неверное значение %q", rangePart)
			}
			lo = n
			if strings.Contains(part, "/") {
				hi = max
				if isDow {
					hi = 6
				}
			} else {
				hi = n
			}
		}
		if lo < min || hi > max || lo > hi {
			return 0, fmt.Errorf("значение вне диапазона в %q (%d..%d)", part, min, max)
		}
		for v := lo; v <= hi; v += step {
			vv := v
			if isDow && vv == 7 {
				vv = 0
			}
			bits |= 1 << uint(vv)
		}
	}
	return bits, nil
}

func bit(bits uint64, v int) bool { return bits&(1<<uint(v)) != 0 }

func (s *Schedule) dayMatches(t time.Time) bool {
	if !bit(s.month, int(t.Month())) {
		return false
	}
	domOK := bit(s.dom, t.Day())
	dowOK := bit(s.dow, int(t.Weekday()))
	if s.domAny && s.dowAny {
		return true
	}
	if s.domAny {
		return dowOK
	}
	if s.dowAny {
		return domOK
	}
	return domOK || dowOK
}

// Next возвращает первое подходящее время строго после `after` в часовом поясе
// loc. Возвращает ошибку, если подходящего времени нет в пределах 5 лет.
func (s *Schedule) Next(after time.Time, loc *time.Location) (time.Time, error) {
	if loc == nil {
		loc = time.UTC
	}
	t := after.In(loc)
	// Начало следующей минуты.
	start := time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), 0, 0, loc).Add(time.Minute)
	limit := start.AddDate(5, 0, 0)
	y, mo, d := start.Date()
	day := time.Date(y, mo, d, 12, 0, 0, 0, loc)
	for !day.After(limit) {
		if s.dayMatches(day) {
			for h := 0; h < 24; h++ {
				if !bit(s.hour, h) {
					continue
				}
				for m := 0; m < 60; m++ {
					if !bit(s.minute, m) {
						continue
					}
					// Собираем время из календарных частей (полдень как опора,
					// чтобы не зависеть от перехода на летнее время в полночь).
					cand := time.Date(day.Year(), day.Month(), day.Day(), h, m, 0, 0, loc)
					if !cand.Before(start) {
						return cand, nil
					}
				}
			}
		}
		day = day.AddDate(0, 0, 1)
	}
	return time.Time{}, fmt.Errorf("cron: нет подходящего времени в пределах 5 лет для %q", s.raw)
}

// Validate проверяет корректность выражения расписания.
func Validate(expr string) error {
	if _, err := Parse(expr); err != nil {
		return err
	}
	return nil
}
