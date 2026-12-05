// Package logs 向控制台和按天切分的文件输出分级日志。
package logs

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Level 日志级别，低于设定值的不输出
type Level int

const (
	ansiReset  = "\x1b[0m"
	ansiBold   = "\x1b[1m"
	ansiGreen  = "\x1b[32m"
	ansiCyan   = "\x1b[36m"
	ansiYellow = "\x1b[33m"
	ansiRed    = "\x1b[31m"

	timeLayout = "2006-01-02 15:04:05.000"
)

const (
	DEBUG Level = iota
	INFO
	WARN
	ERROR
)

var names = map[Level]string{
	DEBUG: "DEBUG",
	INFO:  "INFO",
	WARN:  "WARN",
	ERROR: "ERROR",
}

// Parse 配置里写的级别名，认不出按 info
func Parse(name string) Level {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "debug":
		return DEBUG
	case "warn", "warning":
		return WARN
	case "error":
		return ERROR
	default:
		return INFO
	}
}

type sink struct {
	mu    sync.Mutex
	level Level
	dir   string
	keep  int

	colorReady bool
	color      bool

	day  string
	file *os.File
}

var out = &sink{level: INFO}

func levelColor(level Level) string {
	switch level {
	case ERROR:
		return ansiRed + ansiBold
	case WARN:
		return ansiYellow + ansiBold
	case DEBUG:
		return ansiCyan
	default:
		return ansiBold
	}
}

func writeColored(b *strings.Builder, colored bool, color, value string) {
	if colored {
		b.WriteString(color)
	}
	b.WriteString(value)
	if colored {
		b.WriteString(ansiReset)
	}
}

func formatLine(now time.Time, level Level, tag, msg string, colored bool) string {
	var b strings.Builder
	b.Grow(len(msg) + 64)
	writeColored(&b, colored, ansiGreen, "["+now.Format(timeLayout)+"]")
	b.WriteByte(' ')
	writeColored(&b, colored, levelColor(level), "["+names[level]+"]")
	if tag != "" {
		b.WriteByte(' ')
		writeColored(&b, colored, ansiGreen, "["+tag+"]")
	}
	b.WriteByte(' ')
	b.WriteString(msg)
	b.WriteByte('\n')
	return b.String()
}

func (s *sink) consoleColoredLocked() bool {
	if !s.colorReady {
		s.colorReady = true
		if os.Getenv("NO_COLOR") == "" {
			s.color = enableConsoleColor(os.Stderr)
		}
	}
	return s.color
}

// Setup 定级别和文件输出。dir 留空就只写控制台
func Setup(level, dir string, keep int) {
	out.mu.Lock()
	defer out.mu.Unlock()

	if out.dir != dir {
		out.close()
	}
	out.level, out.dir, out.keep = Parse(level), dir, keep
}

// Close 关掉日志文件，跟进程退出配对
func Close() {
	out.mu.Lock()
	defer out.mu.Unlock()

	out.close()
}

// close 关闭当前日志文件，调用时持有锁。
func (s *sink) close() {
	if s.file == nil {
		return
	}
	if err := s.file.Close(); err != nil {
		fmt.Fprintf(os.Stderr, "cannot close log file: %v\n", err)
	}
	s.file, s.day = nil, ""
}

func Debug(tag, format string, args ...any) { out.write(DEBUG, tag, format, args...) }
func Info(tag, format string, args ...any)  { out.write(INFO, tag, format, args...) }
func Warn(tag, format string, args ...any)  { out.write(WARN, tag, format, args...) }
func Error(tag, format string, args ...any) { out.write(ERROR, tag, format, args...) }

func (s *sink) write(level Level, tag, format string, args ...any) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if level < s.level {
		return
	}

	now := time.Now()
	msg := fmt.Sprintf(format, args...)
	plain := formatLine(now, level, tag, msg, false)
	if s.consoleColoredLocked() {
		os.Stderr.WriteString(formatLine(now, level, tag, msg, true))
	} else {
		os.Stderr.WriteString(plain)
	}

	if s.dir == "" {
		return
	}
	if file := s.open(now); file != nil {
		if _, err := file.WriteString(plain); err != nil {
			fmt.Fprintf(os.Stderr, "cannot write log file, console only: %v\n", err)
			s.close()
			s.dir = ""
		}
	}
}

// open 打开 now 对应的日志文件，跨天时切换并清理过期文件。
func (s *sink) open(now time.Time) *os.File {
	day := now.Format("2006-01-02")
	if s.file != nil && s.day == day {
		return s.file
	}

	s.close()
	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "cannot create log dir, console only: %v\n", err)
		s.dir = ""
		return nil
	}

	file, err := os.OpenFile(filepath.Join(s.dir, day+".log"),
		os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		fmt.Fprintf(os.Stderr, "cannot open log file, console only: %v\n", err)
		s.dir = ""
		return nil
	}

	s.file, s.day = file, day
	s.prune(now)
	return file
}

// prune 删掉超过保留天数的日志，keep 小于 1 就不删
func (s *sink) prune(now time.Time) {
	if s.keep < 1 {
		return
	}

	entries, err := os.ReadDir(s.dir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "cannot read log dir: %v\n", err)
		return
	}

	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	deadline := today.AddDate(0, 0, -(s.keep - 1))
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".log") {
			continue
		}

		day, err := time.ParseInLocation("2006-01-02", strings.TrimSuffix(name, ".log"), now.Location())
		if err != nil || !day.Before(deadline) {
			continue
		}
		if err := os.Remove(filepath.Join(s.dir, name)); err != nil {
			fmt.Fprintf(os.Stderr, "cannot remove expired log %s: %v\n", name, err)
		}
	}
}

// Brief 将 text 合并为一行，并截取前 limit 个字符。
func Brief(text string, limit int) string {
	if limit <= 0 {
		return ""
	}
	text = strings.Join(strings.Fields(text), " ")

	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	return string(runes[:limit]) + "…"
}
