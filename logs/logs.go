// Package logs 带级别的日志：[时间] [级别] 主体 | 内容
//
// 「主体」是这条日志说的是谁：系统级的就写分类词（启动 / 网关 / 后端 / 名册 /
// 身份 / 调用），跟具体机器人收发有关的用机器人显示名。
//
// 同时写控制台和按天切分的文件。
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
	bot   string

	day  string
	file *os.File
}

var out = &sink{level: INFO}

// Setup 定级别和文件输出。dir 留空就只写控制台
func Setup(level, dir string, keep int) {
	out.mu.Lock()
	defer out.mu.Unlock()

	out.level, out.dir, out.keep = Parse(level), dir, keep
}

// SetBot 记下机器人的显示名。启动时先拿 app_id 顶着，网关就绪后换成真名
func SetBot(name string) {
	out.mu.Lock()
	defer out.mu.Unlock()

	if name != "" {
		out.bot = name
	}
}

// Bot 当前的机器人显示名，收发日志拿它当主体
func Bot() string {
	out.mu.Lock()
	defer out.mu.Unlock()
	return out.bot
}

// Close 关掉日志文件，跟进程退出配对
func Close() {
	out.mu.Lock()
	defer out.mu.Unlock()

	if out.file != nil {
		out.file.Close()
		out.file, out.day = nil, ""
	}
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
	line := fmt.Sprintf("[%s] [%s] %s | %s\n",
		now.Format("2006-01-02 15:04:05"), names[level], tag,
		fmt.Sprintf(format, args...))

	os.Stderr.WriteString(line)

	if s.dir == "" {
		return
	}
	if file := s.open(now); file != nil {
		file.WriteString(line)
	}
}

// open 拿当天的日志文件，跨天了就换一个并清掉过期的
//
// 换文件失败只把 dir 清空退回只写控制台 —— 日志写不了不该把机器人带下去，但也不能
// 每行都去重试一次。
func (s *sink) open(now time.Time) *os.File {
	day := now.Format("2006-01-02")
	if s.file != nil && s.day == day {
		return s.file
	}

	if s.file != nil {
		s.file.Close()
		s.file = nil
	}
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
		return
	}

	deadline := now.AddDate(0, 0, -s.keep)
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".log") {
			continue
		}

		day, err := time.ParseInLocation("2006-01-02", strings.TrimSuffix(name, ".log"), time.Local)
		if err != nil || !day.Before(deadline) {
			continue
		}
		os.Remove(filepath.Join(s.dir, name))
	}
}

// Brief 压成一行再截断
//
// 压行不是为了好看：日志一行就是一条记录，正文里的换行会把一条摊成好几行，grep 和
// 采集都会跟着乱。
func Brief(text string, limit int) string {
	text = strings.Join(strings.Fields(text), " ")

	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	return string(runes[:limit]) + "…"
}
