package book

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestConcurrentFlushKeepsAllGroups(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data.json")
	store, err := Open(path, "app")
	if err != nil {
		t.Fatal(err)
	}
	var jobs sync.WaitGroup
	for i := range 32 {
		jobs.Go(func() {
			store.Touch(fmt.Sprintf("group-%d", i))
			if err := store.Flush(); err != nil {
				t.Errorf("flush: %v", err)
			}
		})
	}
	jobs.Wait()
	if err := store.Flush(); err != nil {
		t.Fatal(err)
	}
	loaded, err := Open(path, "app")
	if err != nil {
		t.Fatal(err)
	}
	if got := len(loaded.List()); got != 32 {
		t.Fatalf("lost groups: got %d, want 32", got)
	}
}

func TestOpenSkipsNullAndEmptyEntries(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data.json")
	raw := `{"bot":{"app_id":"app","openid":"BOT1"},"groups":[null, {"openid":""}, {"openid":"G1","name":"测试"}]}`
	if err := os.WriteFile(path, []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}
	store, err := Open(path, "app")
	if err != nil {
		t.Fatal(err)
	}
	if store.OpenID() != "BOT1" {
		t.Fatalf("openid = %q, want BOT1", store.OpenID())
	}
	list := store.List()
	if len(list) != 1 || list[0].OpenID != "G1" {
		t.Fatalf("unexpected groups: %+v", list)
	}
}

func TestOpenReadErrorsAreReturned(t *testing.T) {
	dir := t.TempDir()
	if _, err := Open(dir, "app"); err == nil {
		t.Fatal("reading a directory succeeded")
	}
	path := filepath.Join(dir, "data.json")
	if err := os.WriteFile(path, []byte(`{`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path, "app"); err == nil {
		t.Fatal("corrupt data.json was ignored")
	}
}

func TestLearnOnlyChangesAfterSaveAndIsolatesByAppID(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "parent")
	store, err := Open(filepath.Join(blocker, "data.json"), "app")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(blocker, []byte("file"), 0o600); err != nil {
		t.Fatal(err)
	}
	changed, err := store.Learn("bot")
	if err == nil || changed || store.OpenID() != "" {
		t.Fatalf("failed save was accepted: changed=%v id=%q err=%v", changed, store.OpenID(), err)
	}
	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	if changed, err := store.Learn("bot"); err != nil || !changed {
		t.Fatalf("save retry failed: changed=%v err=%v", changed, err)
	}
	store.Touch("G1")
	store.Describe("G1", "测试群", 8)

	loaded, err := Open(store.path, "app")
	if err != nil || loaded.OpenID() != "bot" || len(loaded.List()) != 1 {
		t.Fatalf("saved data not restored: openid=%q groups=%+v err=%v", loaded.OpenID(), loaded.List(), err)
	}
	other, err := Open(store.path, "other")
	if err != nil || other.OpenID() != "" || len(other.List()) != 0 {
		t.Fatalf("other app mixed data: openid=%q groups=%+v err=%v", other.OpenID(), other.List(), err)
	}
}

func TestKeyMutationsPersistImmediately(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data.json")
	store, err := Open(path, "app")
	if err != nil {
		t.Fatal(err)
	}

	if !store.Touch("G1") {
		t.Fatal("first Touch should request group info")
	}
	loaded, err := Open(path, "app")
	if err != nil {
		t.Fatal(err)
	}
	if list := loaded.List(); len(list) != 1 || list[0].OpenID != "G1" {
		t.Fatalf("new group was not persisted immediately: %+v", list)
	}

	store.Describe("G1", "测试群", 42)
	loaded, err = Open(path, "app")
	if err != nil {
		t.Fatal(err)
	}
	if list := loaded.List(); len(list) != 1 || list[0].Name != "测试群" || list[0].Members != 42 {
		t.Fatalf("described group was not persisted immediately: %+v", list)
	}

	store.Remove("G1")
	loaded, err = Open(path, "app")
	if err != nil {
		t.Fatal(err)
	}
	if list := loaded.List(); len(list) != 0 {
		t.Fatalf("removed group was not persisted immediately: %+v", list)
	}
}

func TestTouchRespectsConfiguredInfoTTL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data.json")
	store, err := Open(path, "app", 2*time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	store.Touch("G1")
	store.Describe("G1", "测试群", 10)

	// 1 小时前查过，未超过 2 小时 TTL，不触发刷新。
	store.mu.Lock()
	store.items["G1"].NamedAt = time.Now().Add(-time.Hour).Unix()
	store.mu.Unlock()
	if store.Touch("G1") {
		t.Fatal("should not refresh before infoTTL expires")
	}

	// 2 小时前查过，达到 2 小时 TTL，应触发刷新。
	store.mu.Lock()
	store.items["G1"].NamedAt = time.Now().Add(-2 * time.Hour).Unix()
	store.mu.Unlock()
	if !store.Touch("G1") {
		t.Fatal("should refresh once infoTTL expires")
	}
}
