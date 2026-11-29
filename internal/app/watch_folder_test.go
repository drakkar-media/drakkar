package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/drakkar-media/drakkar/internal/database"
)

func TestScanWatchFolderImportsAndMovesFiles(t *testing.T) {
	dir := t.TempDir()
	old := time.Now().Add(-time.Minute)
	for _, name := range []string{"good.nzb", "bad.NZB", "notes.txt"} {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("<nzb/>"), 0o644); err != nil {
			t.Fatal(err)
		}
		_ = os.Chtimes(p, old, old)
	}
	if err := os.WriteFile(filepath.Join(dir, "writing.nzb"), []byte("<nzb"), 0o644); err != nil { // too fresh
		t.Fatal(err)
	}
	var imported []string
	importer := func(_ context.Context, name, _ string) (database.QueueSnapshot, error) {
		imported = append(imported, name)
		if name == "bad.NZB" {
			return database.QueueSnapshot{}, errors.New("parse error")
		}
		return database.QueueSnapshot{QueueItemID: 1}, nil
	}
	scanWatchFolder(context.Background(), dir, importer, zerolog.Nop())
	if len(imported) != 2 {
		t.Fatalf("imported %v, want good.nzb and bad.NZB only", imported)
	}
	for _, want := range []string{".imported/good.nzb", ".failed/bad.NZB", "notes.txt", "writing.nzb"} {
		if _, err := os.Stat(filepath.Join(dir, want)); err != nil {
			t.Errorf("expected %s: %v", want, err)
		}
	}
}
