package server

import (
	"fmt"
	"log"
	"os"
	"strings"
)

// LogLevel задаёт минимальную важность сообщений, которые попадают в журнал
// сервера. Сообщения менее важного уровня отбрасываются.
type LogLevel int

const (
	LogDebug LogLevel = iota
	LogInfo
	LogWarn
	LogError
	LogOff
)

// ParseLogLevel разбирает уровень подробности журнала. Пустая строка
// соответствует уровню info.
func ParseLogLevel(s string) (LogLevel, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "info":
		return LogInfo, nil
	case "debug":
		return LogDebug, nil
	case "warn", "warning":
		return LogWarn, nil
	case "error":
		return LogError, nil
	case "off", "none", "silent":
		return LogOff, nil
	default:
		return LogInfo, fmt.Errorf("неизвестный уровень журнала %q (допустимо: debug, info, warn, error, off)", s)
	}
}

func (l LogLevel) String() string {
	switch l {
	case LogDebug:
		return "debug"
	case LogInfo:
		return "info"
	case LogWarn:
		return "warn"
	case LogError:
		return "error"
	case LogOff:
		return "off"
	default:
		return "info"
	}
}

// Logger — обёртка над log.Logger с фильтрацией по уровню важности.
type Logger struct {
	base  *log.Logger
	level LogLevel
}

// NewLogger создаёт журнал с заданным уровнем подробности. Если base == nil,
// используется log.New(os.Stderr, "[server] ", log.LstdFlags).
func NewLogger(base *log.Logger, level LogLevel) *Logger {
	if base == nil {
		base = log.New(os.Stderr, "[server] ", log.LstdFlags)
	}
	return &Logger{base: base, level: level}
}

// Enabled сообщает, будет ли сообщение указанного уровня записано в журнал.
func (l *Logger) Enabled(level LogLevel) bool {
	if l == nil || l.level == LogOff {
		return false
	}
	return level >= l.level
}

func (l *Logger) logf(level LogLevel, tag, format string, args ...any) {
	if !l.Enabled(level) {
		return
	}
	l.base.Printf("["+tag+"] "+format, args...)
}

func (l *Logger) Debugf(format string, args ...any) { l.logf(LogDebug, "DEBUG", format, args...) }
func (l *Logger) Infof(format string, args ...any)  { l.logf(LogInfo, "INFO", format, args...) }
func (l *Logger) Warnf(format string, args ...any)  { l.logf(LogWarn, "WARN", format, args...) }
func (l *Logger) Errorf(format string, args ...any) { l.logf(LogError, "ERROR", format, args...) }

// Printf оставлен для совместимости и пишет сообщение уровня info.
func (l *Logger) Printf(format string, args ...any) { l.logf(LogInfo, "INFO", format, args...) }
