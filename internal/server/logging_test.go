package server

import (
	"bytes"
	"log"
	"strings"
	"testing"
)

func TestParseLogLevel(t *testing.T) {
	valid := map[string]LogLevel{
		"":        LogInfo,
		"info":    LogInfo,
		"INFO":    LogInfo,
		"debug":   LogDebug,
		" warn ":  LogWarn,
		"warning": LogWarn,
		"error":   LogError,
		"off":     LogOff,
		"none":    LogOff,
		"silent":  LogOff,
	}
	for in, want := range valid {
		got, err := ParseLogLevel(in)
		if err != nil {
			t.Errorf("ParseLogLevel(%q): неожиданная ошибка: %v", in, err)
			continue
		}
		if got != want {
			t.Errorf("ParseLogLevel(%q) = %v, ожидалось %v", in, got, want)
		}
	}
	if _, err := ParseLogLevel("verbose"); err == nil {
		t.Error("ParseLogLevel(\"verbose\"): ожидалась ошибка")
	}
}

func TestLoggerFiltersByLevel(t *testing.T) {
	var buf bytes.Buffer
	base := log.New(&buf, "", 0)
	lg := NewLogger(base, LogWarn)

	lg.Debugf("отладка %d", 1)
	lg.Infof("информация %d", 2)
	lg.Warnf("предупреждение %d", 3)
	lg.Errorf("ошибка %d", 4)
	lg.Printf("через printf %d", 5)

	out := buf.String()
	if strings.Contains(out, "отладка") || strings.Contains(out, "информация") || strings.Contains(out, "через printf") {
		t.Fatalf("при уровне warn записаны сообщения ниже warn:\n%s", out)
	}
	if !strings.Contains(out, "[WARN] предупреждение 3") || !strings.Contains(out, "[ERROR] ошибка 4") {
		t.Fatalf("при уровне warn отсутствуют ожидаемые сообщения:\n%s", out)
	}

	buf.Reset()
	lg = NewLogger(base, LogOff)
	lg.Debugf("d")
	lg.Infof("i")
	lg.Warnf("w")
	lg.Errorf("e")
	if buf.Len() != 0 {
		t.Fatalf("при уровне off журнал должен быть пуст, получено: %q", buf.String())
	}

	buf.Reset()
	lg = NewLogger(base, LogDebug)
	lg.Debugf("d")
	lg.Infof("i")
	lg.Warnf("w")
	lg.Errorf("e")
	out = buf.String()
	for _, want := range []string{"[DEBUG] d", "[INFO] i", "[WARN] w", "[ERROR] e"} {
		if !strings.Contains(out, want) {
			t.Errorf("при уровне debug отсутствует %q:\n%s", want, out)
		}
	}
}

func TestServerRejectsInvalidLogLevel(t *testing.T) {
	_, err := New(Config{
		DataDir:  t.TempDir(),
		LogLevel: "verbose",
		Log:      log.New(&bytes.Buffer{}, "", 0),
	})
	if err == nil {
		t.Fatal("New с некорректным уровнем журнала должен возвращать ошибку")
	}
	if !strings.Contains(err.Error(), "уровень журнала") {
		t.Fatalf("неожиданный текст ошибки: %v", err)
	}
}
