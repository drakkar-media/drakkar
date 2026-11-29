package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"

	"github.com/drakkar-media/drakkar/internal/database"
)

const (
	watchFolderInterval = 15 * time.Second
	// watchFolderSettle skips files modified this recently: still being
	// written by whatever dropped them there.
	watchFolderSettle = 5 * time.Second
)

// watchFolderImporter is queue.Service.ImportNZBPath.
type watchFolderImporter func(ctx context.Context, fileName, path string) (database.QueueSnapshot, error)

// runWatchFolder imports every *.nzb dropped into the configured watch
// folder (re-read each pass, so a settings change applies live). Imported
// files move to .imported/, failures to .failed/ with the reason logged, so
// nothing is imported twice and nothing is silently deleted.
func runWatchFolder(ctx context.Context, dir *atomic.Pointer[string], importNZB watchFolderImporter, logger zerolog.Logger) {
	ticker := time.NewTicker(watchFolderInterval)
	defer ticker.Stop()
	for {
		if d := dir.Load(); d != nil && strings.TrimSpace(*d) != "" {
			scanWatchFolder(ctx, strings.TrimSpace(*d), importNZB, logger)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func scanWatchFolder(ctx context.Context, dir string, importNZB watchFolderImporter, logger zerolog.Logger) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		logger.Warn().Err(err).Str("dir", dir).Msg("watch folder: cannot read")
		return
	}
	for _, e := range entries {
		if ctx.Err() != nil {
			return
		}
		if e.IsDir() || !strings.EqualFold(filepath.Ext(e.Name()), ".nzb") {
			continue
		}
		info, err := e.Info()
		if err != nil || time.Since(info.ModTime()) < watchFolderSettle {
			continue
		}
		path := filepath.Join(dir, e.Name())
		item, err := importNZB(ctx, e.Name(), path)
		dest := ".imported"
		if err != nil {
			dest = ".failed"
			logger.Warn().Err(err).Str("file", e.Name()).Msg("watch folder: import failed")
		} else {
			logger.Info().Str("file", e.Name()).Int64("queueItemId", item.QueueItemID).Msg("watch folder: imported")
		}
		if err := moveInto(dir, dest, e.Name()); err != nil {
			logger.Warn().Err(err).Str("file", e.Name()).Msg("watch folder: could not move processed file; removing it to avoid importing it again")
			_ = os.Remove(path)
		}
	}
}

func moveInto(dir, sub, name string) error {
	target := filepath.Join(dir, sub)
	if err := os.MkdirAll(target, 0o755); err != nil {
		return err
	}
	dest := filepath.Join(target, name)
	if _, err := os.Stat(dest); err == nil {
		dest = filepath.Join(target, time.Now().UTC().Format("20060102T150405")+"-"+name)
	}
	return os.Rename(filepath.Join(dir, name), dest)
}
