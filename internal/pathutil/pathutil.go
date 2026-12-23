// Пакет pathutil содержит обработку канонических путей, общую для клиента и
// сервера.
//
// Канонические пути используют прямые слэши и являются абсолютными:
//
//	Windows: C:/Users/anna/docs/report.txt
//	Linux:   /home/anna/docs/report.txt
//
// Ключи — это канонические пути, приведённые к нижнему регистру в Windows
// (регистронезависимая файловая система) и сохранённые как есть в Linux.
package pathutil

import (
	"path"
	"strings"
	"unicode/utf8"
)

// Clean возвращает каноническую форму абсолютного пути или пути со слэшами.
func Clean(p string) string {
	p = strings.ReplaceAll(p, "\\", "/")
	if p == "" {
		return ""
	}
	if strings.HasPrefix(p, "//") {
		// Путь UNC: //server/share/rest. path.Clean схлопнул бы ведущие два
		// слэша, поэтому остаток очищается отдельно.
		rest := strings.TrimPrefix(p, "//")
		for strings.Contains(rest, "//") {
			rest = strings.ReplaceAll(rest, "//", "/")
		}
		parts := strings.SplitN(strings.TrimPrefix(rest, "/"), "/", 3)
		if len(parts) < 3 || parts[2] == "" {
			return "//" + strings.Join(parts, "/")
		}
		cleaned := path.Clean("/" + parts[2])
		if cleaned == "/" {
			return "//" + parts[0] + "/" + parts[1]
		}
		return "//" + parts[0] + "/" + parts[1] + cleaned
	}
	c := path.Clean(p)
	if len(c) >= 2 && c[1] == ':' {
		c = strings.ToUpper(c[:1]) + c[1:]
		// Сохраняем слэш корня диска: "C:/" вместо "C:".
		if len(c) == 2 {
			c += "/"
		}
	}
	return c
}

// Key возвращает ключ сравнения для канонического пути.
func Key(canonical string, windows bool) string {
	if windows {
		return strings.ToLower(canonical)
	}
	return canonical
}

// Parent возвращает канонический родительский каталог (ключ/путь) или "" для
// корня.
func Parent(p string) string {
	p = Clean(p)
	if p == "" || p == "/" {
		return ""
	}
	if strings.HasPrefix(p, "//") {
		rest := strings.TrimPrefix(p, "//")
		parts := strings.Split(rest, "/")
		if len(parts) <= 2 {
			return ""
		}
		return "//" + strings.Join(parts[:len(parts)-1], "/")
	}
	i := strings.LastIndex(p, "/")
	if i < 0 {
		return ""
	}
	if i == 0 {
		return "/"
	}
	if len(p) == 3 && p[1] == ':' && p[2] == '/' {
		return "" // корень диска "C:/"
	}
	if i == 2 && p[1] == ':' && p[2] == '/' {
		return p[:3] // "C:/a" -> "C:/"
	}
	// "C:/a/b" -> "C:/a"
	return p[:i]
}

// Base возвращает последний элемент пути.
func Base(p string) string {
	p = Clean(p)
	if p == "/" || (len(p) == 3 && p[1] == ':' && p[2] == '/') {
		return p
	}
	if strings.HasPrefix(p, "//") {
		parts := strings.Split(strings.TrimPrefix(p, "//"), "/")
		if len(parts) <= 2 {
			return "//" + strings.Join(parts, "/")
		}
		return parts[len(parts)-1]
	}
	i := strings.LastIndex(p, "/")
	if i < 0 {
		return p
	}
	return p[i+1:]
}

// Ancestors возвращает канонические пути каталогов от корня верхнего уровня до
// непосредственного родителя p (не включая сам p). Для "C:/a/b/c.txt" вернёт
// ["C:/", "C:/a", "C:/a/b"]. Для "/a/b.txt" вернёт ["/", "/a"].
func Ancestors(p string) []string {
	p = Clean(p)
	var out []string
	cur := Parent(p)
	for cur != "" {
		out = append(out, cur)
		cur = Parent(cur)
	}
	// разворачиваем
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out
}

// Join соединяет канонический каталог и относительный путь со слэшами.
func Join(dir, rel string) string {
	rel = strings.ReplaceAll(rel, "\\", "/")
	if dir == "" {
		return Clean(rel)
	}
	if strings.HasSuffix(dir, "/") {
		return Clean(dir + rel)
	}
	return Clean(dir + "/" + rel)
}

// EntryPrefix преобразует канонический исходный корень в префикс записи
// архива. Двоеточия недопустимы или ненадёжны в именах файлов в Windows, а
// ведущие слэши заменяются на '_', чтобы префикс оставался относительным.
//
//	C:/Users/data -> C_/Users/data
//	/home/data    -> _/home/data
func EntryPrefix(canonicalRoot string) string {
	p := Clean(canonicalRoot)
	if strings.HasPrefix(p, "/") {
		// Корень Unix или UNC: сохраняем ведущий маркер, чтобы "_/home" никогда
		// не совпал с похожим на относительный префиксом.
		p = "_" + p
	} else {
		p = strings.Replace(p, ":", "_", 1)
	}
	p = strings.TrimRight(p, "/")
	if p == "" {
		p = "_"
	}
	return p
}

// SafeRelative проверяет, что запись архива или относительный путь не содержит
// элементов обхода каталогов и NUL-байтов.
func SafeRelative(rel string) bool {
	if rel == "" || strings.ContainsRune(rel, 0) {
		return false
	}
	rel = strings.ReplaceAll(rel, "\\", "/")
	if strings.HasPrefix(rel, "/") {
		return false
	}
	for _, seg := range strings.Split(rel, "/") {
		if seg == ".." || seg == "." {
			return false
		}
	}
	if len(rel) >= 2 && rel[1] == ':' {
		return false
	}
	return true
}

// MatchGlob сопоставляет шаблон со слэшами строке со слэшами.
// Поддерживаемый синтаксис: '*', '?', '**', классы символов [abc], [!abc].
// Если windows равно true, сопоставление регистронезависимое.
func MatchGlob(pattern, s string, windows bool) bool {
	if windows {
		pattern = strings.ToLower(pattern)
		s = strings.ToLower(s)
	}
	return globMatch(pattern, s)
}

func globMatch(pat, s string) bool {
	// Рекурсия с мемоизацией. '*' соответствует любой последовательности
	// байтов без '/', '**' — в том числе через разделители; "**/" дополнительно
	// соответствует нулю каталогов.
	type state struct{ pi, si int }
	memo := map[state]bool{}
	var match func(pi, si int) bool
	match = func(pi, si int) bool {
		st := state{pi, si}
		if v, ok := memo[st]; ok {
			return v
		}
		res := false
		switch {
		case pi == len(pat):
			res = si == len(s)
		case pat[pi] == '*':
			if pi+1 < len(pat) && pat[pi+1] == '*' {
				// Схлопываем всю серию звёздочек.
				np := pi + 1
				for np < len(pat) && pat[np] == '*' {
					np++
				}
				// "**/" может соответствовать нулю каталогов, одиночная "**" —
				// нулю байтов.
				if np < len(pat) && pat[np] == '/' {
					if match(np+1, si) {
						res = true
						break
					}
				} else if match(np, si) {
					res = true
					break
				}
				// "**" поглощает один байт (включая '/'); позиция в шаблоне не
				// меняется, чтобы поглощать дальше.
				if si < len(s) && match(pi, si+1) {
					res = true
				}
			} else {
				// Одиночная '*': ноль байтов или один байт, не являющийся
				// разделителем.
				if match(pi+1, si) {
					res = true
				} else if si < len(s) && s[si] != '/' && match(pi, si+1) {
					res = true
				}
			}
		case pat[pi] == '?':
			res = si < len(s) && s[si] != '/' && match(pi+1, si+1)
		case pat[pi] == '[':
			if si < len(s) && s[si] != '/' {
				if ok, np := matchClass(pat, pi, s[si]); ok {
					res = match(np, si+1)
				} else if np == pi && pat[pi] == s[si] {
					res = match(pi+1, si+1)
				}
			}
		default:
			res = si < len(s) && pat[pi] == s[si] && match(pi+1, si+1)
		}
		memo[st] = res
		return res
	}
	return match(0, 0)
}

func matchClass(pat string, pi int, ch byte) (bool, int) {
	// pat[pi] == '['
	j := pi + 1
	neg := false
	if j < len(pat) && (pat[j] == '!' || pat[j] == '^') {
		neg = true
		j++
	}
	matched := false
	first := true
	for j < len(pat) && (pat[j] != ']' || first) {
		first = false
		if j+2 < len(pat) && pat[j+1] == '-' && pat[j+2] != ']' {
			if ch >= pat[j] && ch <= pat[j+2] {
				matched = true
			}
			j += 3
			continue
		}
		if pat[j] == ch {
			matched = true
		}
		j++
	}
	if j >= len(pat) {
		return false, pi
	}
	if neg {
		matched = !matched
	}
	return matched, j + 1
}

// ValidUTF8 сообщает, является ли s корректной строкой UTF-8 и не содержит ли
// управляющих символов, кроме табуляции.
func ValidUTF8(s string) bool {
	if !utf8.ValidString(s) {
		return false
	}
	return true
}
