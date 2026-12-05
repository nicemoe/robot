package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadGroupedConfigDefaultsAndCustom(t *testing.T) {
	base := "auth:\n  bot_id: '100'\n  app_id: '200'\n  secret: 'sec'\nws:\n  url: 'ws://127.0.0.1:8000/ws'\n"

	cases := []struct {
		name            string
		extra           string
		wantCache       int
		wantDataDir     string
		wantAdmin       []string
		wantBotMessages bool
	}{
		{"omitted uses defaults", "", 24, "data", nil, false},
		{"zero cache defaults to 24", "group:\n  cache: 0\n", 24, "data", nil, false},
		{"negative cache defaults to 24", "group:\n  cache: -3\n", 24, "data", nil, false},
		{
			name:            "custom group and data",
			extra:           "group:\n  cache: 6\n  admin:\n    - G1\n    - G2\nauthor:\n  bot: true\ndata:\n  dir: 'custom-data'\n",
			wantCache:       6,
			wantDataDir:     "custom-data",
			wantAdmin:       []string{"G1", "G2"},
			wantBotMessages: true,
		},
	}

	for _, one := range cases {
		t.Run(one.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yml")
			if err := os.WriteFile(path, []byte(base+one.extra), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := Load(path)
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Group.Cache != one.wantCache {
				t.Fatalf("Group.Cache = %d, want %d", cfg.Group.Cache, one.wantCache)
			}
			if cfg.Data.Dir != one.wantDataDir {
				t.Fatalf("Data.Dir = %q, want %q", cfg.Data.Dir, one.wantDataDir)
			}
			if cfg.Author.Bot != one.wantBotMessages {
				t.Fatalf("Author.Bot = %v, want %v", cfg.Author.Bot, one.wantBotMessages)
			}
			if len(cfg.Group.Admin) != len(one.wantAdmin) {
				t.Fatalf("Group.Admin = %v, want %v", cfg.Group.Admin, one.wantAdmin)
			}
			for i, id := range one.wantAdmin {
				if cfg.Group.Admin[i] != id {
					t.Fatalf("Group.Admin[%d] = %q, want %q", i, cfg.Group.Admin[i], id)
				}
			}
		})
	}
}

func TestLoadLogDirResolution(t *testing.T) {
	base := "auth:\n  bot_id: '100'\n  app_id: '200'\n  secret: 'sec'\nws:\n  url: 'ws://127.0.0.1:8000/ws'\n"
	absDir := t.TempDir()

	cases := []struct {
		name  string
		extra string
		want  string
	}{
		{"empty stays empty", "log:\n  dir: ''\n", ""},
		{"relative joins default data dir", "log:\n  dir: 'logs'\n", filepath.Join("data", "logs")},
		{"relative joins custom data dir", "data:\n  dir: 'custom-data'\nlog:\n  dir: 'logs'\n", filepath.Join("custom-data", "logs")},
		{"absolute stays absolute", "data:\n  dir: 'custom-data'\nlog:\n  dir: '" + filepath.ToSlash(absDir) + "'\n", filepath.ToSlash(absDir)},
	}

	for _, one := range cases {
		t.Run(one.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yml")
			if err := os.WriteFile(path, []byte(base+one.extra), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := Load(path)
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Log.Dir != one.want {
				t.Fatalf("Log.Dir = %q, want %q", cfg.Log.Dir, one.want)
			}
		})
	}
}

func TestLoadWSAndLogFields(t *testing.T) {
	raw := "auth:\n  bot_id: '100'\n  app_id: '200'\n  secret: 'sec'\nws:\n  url: 'ws://127.0.0.1:8000/ws'\n  queue: 500\n  workers: 32\nlog:\n  days: 7\n"
	path := filepath.Join(t.TempDir(), "config.yml")
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.WS.Queue != 500 || cfg.WS.Workers != 32 || cfg.Log.Days != 7 {
		t.Fatalf("unexpected ws/log config: ws=%+v log=%+v", cfg.WS, cfg.Log)
	}
}
