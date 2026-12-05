package logs

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSetupSwitchesDirectory(t *testing.T) {
	previous := out
	out = &sink{level: INFO}
	t.Cleanup(func() {
		Close()
		out = previous
	})
	first, second := t.TempDir(), t.TempDir()
	Setup("info", first, 0)
	Info("test", "first")
	Setup("info", second, 0)
	Info("test", "second")
	Close()

	name := time.Now().Format("2006-01-02") + ".log"
	for dir, want := range map[string]string{first: "first", second: "second"} {
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Count(string(raw), "\n") != 1 || !strings.Contains(string(raw), want) {
			t.Fatalf("wrong log destination: %s", raw)
		}
	}
}

func TestFileWriteFailureStopsFileOutput(t *testing.T) {
	sink := &sink{dir: t.TempDir(), level: INFO}
	file := sink.open(time.Now())
	if file == nil {
		t.Fatal("could not open log")
	}
	file.Close()
	sink.write(INFO, "test", "line")
	if sink.file != nil || sink.dir != "" {
		t.Fatal("failed file output stayed enabled")
	}
}

func TestPruneAlignsToStartOfDay(t *testing.T) {
	dir := t.TempDir()
	files := []string{"2026-11-24.log", "2026-11-25.log", "2026-11-26.log"}
	for _, name := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	s := &sink{dir: dir, keep: 2, level: INFO}
	now := time.Date(2026, 11, 26, 23, 30, 0, 0, time.Local)
	s.prune(now)

	if _, err := os.Stat(filepath.Join(dir, "2026-11-24.log")); !os.IsNotExist(err) {
		t.Fatalf("expired log was not removed: %v", err)
	}
	for _, kept := range []string{"2026-11-25.log", "2026-11-26.log"} {
		if _, err := os.Stat(filepath.Join(dir, kept)); err != nil {
			t.Fatalf("recent log %s was removed: %v", kept, err)
		}
	}
}

func TestBriefHandlesNonPositiveLimit(t *testing.T) {
	if got := Brief("hello", 0); got != "" {
		t.Fatalf("Brief limit=0: %q", got)
	}
	if got := Brief("hello", -5); got != "" {
		t.Fatalf("Brief limit=-5: %q", got)
	}
}

func TestFormatLineDateAndColor(t *testing.T) {
	ts := time.Date(2026, 12, 1, 0, 33, 16, 789_000_000, time.Local)

	plain := formatLine(ts, INFO, "运行", "服务已启动，账号 1001", false)
	wantPlain := "[2026-12-01 00:33:16.789] [INFO] [运行] 服务已启动，账号 1001\n"
	if plain != wantPlain {
		t.Fatalf("plain = %q; want %q", plain, wantPlain)
	}

	colored := formatLine(ts, ERROR, "退出", "boom", true)
	wantColored := "\x1b[32m[2026-12-01 00:33:16.789]\x1b[0m " +
		"\x1b[31m\x1b[1m[ERROR]\x1b[0m " +
		"\x1b[32m[退出]\x1b[0m boom\n"
	if colored != wantColored {
		t.Fatalf("colored = %q; want %q", colored, wantColored)
	}

	dir := t.TempDir()
	s := &sink{dir: dir, level: DEBUG, colorReady: true, color: true}
	s.write(DEBUG, "网关", "续连成功")
	s.close()
	raw, err := os.ReadFile(filepath.Join(dir, time.Now().Format("2006-01-02")+".log"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	if strings.Contains(text, "\x1b[") || !strings.Contains(text, "] [DEBUG] [网关] 续连成功\n") {
		t.Fatalf("file log should be plain text with millisecond timestamp: %q", text)
	}
}
