package pathutil

import (
	"reflect"
	"testing"
)

func TestCleanAndKeys(t *testing.T) {
	cases := []struct{ in, want string }{
		{`C:\Users\anna\docs\report.txt`, "C:/Users/anna/docs/report.txt"},
		{`c:/x//y/../z/`, "C:/x/z"},
		{`C:\`, "C:/"},
		{`c:`, "C:/"},
		{"/home//anna/./docs/", "/home/anna/docs"},
		{`//server/share/dir/../x`, "//server/share/x"},
		{"", ""},
	}
	for _, c := range cases {
		if got := Clean(c.in); got != c.want {
			t.Errorf("Clean(%q) = %q, ожидалось %q", c.in, got, c.want)
		}
	}
	if Key("C:/Users/Anna", true) != "c:/users/anna" {
		t.Error("ключ Windows должен быть в нижнем регистре")
	}
	if Key("C:/Users/Anna", false) != "C:/Users/Anna" {
		t.Error("ключ Linux должен сохранять регистр")
	}
}

func TestParentBaseAncestors(t *testing.T) {
	cases := []struct{ p, parent, base string }{
		{"C:/Users/anna/docs/report.txt", "C:/Users/anna/docs", "report.txt"},
		{"C:/Users", "C:/", "Users"},
		{"C:/", "", "C:/"},
		{"/home/anna/a.txt", "/home/anna", "a.txt"},
		{"/home", "/", "home"},
		{"/", "", "/"},
	}
	for _, c := range cases {
		if got := Parent(c.p); got != c.parent {
			t.Errorf("Parent(%q) = %q, ожидалось %q", c.p, got, c.parent)
		}
		if got := Base(c.p); got != c.base {
			t.Errorf("Base(%q) = %q, ожидалось %q", c.p, got, c.base)
		}
	}
	if got := Ancestors("C:/a/b/c.txt"); !reflect.DeepEqual(got, []string{"C:/", "C:/a", "C:/a/b"}) {
		t.Errorf("Ancestors для Windows = %v", got)
	}
	if got := Ancestors("/a/b.txt"); !reflect.DeepEqual(got, []string{"/", "/a"}) {
		t.Errorf("Ancestors для Linux = %v", got)
	}
}

func TestEntryPrefixAndJoin(t *testing.T) {
	if got := EntryPrefix("C:/Users/data"); got != "C_/Users/data" {
		t.Errorf("EntryPrefix для Windows = %q", got)
	}
	if got := EntryPrefix("/home/data"); got != "_/home/data" {
		t.Errorf("EntryPrefix для Linux = %q", got)
	}
	if got := EntryPrefix("C:/"); got != "C_" {
		t.Errorf("EntryPrefix для корня диска = %q", got)
	}
	if got := Join("C:/", "a/b.txt"); got != "C:/a/b.txt" {
		t.Errorf("Join = %q", got)
	}
	if got := Join("/", "a/b.txt"); got != "/a/b.txt" {
		t.Errorf("Join = %q", got)
	}
}

func TestSafeRelative(t *testing.T) {
	good := []string{"a.txt", "sub/dir/a.txt", "a b/c"}
	for _, g := range good {
		if !SafeRelative(g) {
			t.Errorf("SafeRelative(%q) = false", g)
		}
	}
	bad := []string{"", "/abs", "../x", "a/../b", "a/./b", `a\..\b`, "C:evil", "a\x00b"}
	for _, b := range bad {
		if SafeRelative(b) {
			t.Errorf("SafeRelative(%q) = true", b)
		}
	}
}

func TestMatchGlob(t *testing.T) {
	cases := []struct {
		pat, s  string
		windows bool
		want    bool
	}{
		{"*.tmp", "file.tmp", false, true},
		{"*.tmp", "file.TMP", false, false},
		{"*.tmp", "file.TMP", true, true},
		{"*.tmp", "dir/file.tmp", false, false},
		{"**/*.tmp", "dir/sub/file.tmp", false, true},
		{"**/*.tmp", "file.tmp", false, true},
		{"C:/data/**/*.log", "C:/data/a/b/c.log", false, true},
		{"C:/data/**/*.log", "C:/data/c.log", false, true},
		{"**/cache/**", "C:/data/cache/x/y.bin", true, true},
		{"**/node_modules/**", "C:/proj/node_modules/pkg/index.js", true, true},
		{"**/node_modules/**", "C:/proj/src/index.js", true, false},
		{"file?.txt", "file1.txt", false, true},
		{"file?.txt", "file12.txt", false, false},
		{"[ab]?.txt", "a1.txt", false, true},
		{"[!ab]?.txt", "a1.txt", false, false},
		{"[!ab]?.txt", "c1.txt", false, true},
		{"*", "anything", false, true},
		{"*", "a/b", false, false},
		{"**", "a/b/c", false, true},
		{"a*b*c", "aXXbYYc", false, true},
		{"a*b", "a/b", false, false},
	}
	for _, c := range cases {
		if got := MatchGlob(c.pat, c.s, c.windows); got != c.want {
			t.Errorf("MatchGlob(%q, %q, %v) = %v, ожидалось %v", c.pat, c.s, c.windows, got, c.want)
		}
	}
}
