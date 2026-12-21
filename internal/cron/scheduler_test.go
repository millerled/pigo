package cron

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCronAddJobFailsWhenStoreUnwritable(t *testing.T) {
	// Point storePath at an existing directory so os.Rename fails deterministically.
	dir := t.TempDir()
	badStore := filepath.Join(dir, "store_is_dir")
	if err := os.MkdirAll(badStore, 0o755); err != nil {
		t.Fatal(err)
	}
	s := NewScheduler(badStore, nil)
	_, err := s.AddJob("test", "0 9 * * *", "hello", "weixin", "u1")
	if err == nil {
		t.Fatalf("expected AddJob error when store is unwritable")
	}
	if s.Count() != 0 {
		t.Fatalf("expected job rolled back on save failure, count=%d", s.Count())
	}
}
