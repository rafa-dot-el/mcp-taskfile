package main

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"time"

	"github.com/fsnotify/fsnotify"
)

const (
	debounceInterval = 500 * time.Millisecond
	// retryInterval spaces reload attempts while the last one failed. A missing
	// include is in no watched directory, so no event announces its creation.
	retryInterval = time.Second
)

// Watcher monitors a Taskfile for changes and triggers tool reload.
type Watcher struct {
	server       *Server
	rootDir      string
	logger       *slog.Logger
	watchedFiles map[string]struct{}
	// lastFailure is the error of the last reload, empty if it succeeded.
	lastFailure string
}

// NewWatcher creates a file watcher for the workspace root and any contributing
// Taskfiles discovered from it.
func NewWatcher(server *Server, dir string, logger *slog.Logger) *Watcher {
	rootDir, ok := normalizeTaskfilePath(".", dir)
	if !ok {
		rootDir = dir
	}

	return &Watcher{
		server:       server,
		rootDir:      rootDir,
		logger:       logger,
		watchedFiles: make(map[string]struct{}),
	}
}

// Run starts watching the Taskfile for changes. Blocks until ctx is cancelled.
func (w *Watcher) Run(ctx context.Context) {
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		w.logger.Error("failed to create file watcher", "err", err)
		return
	}
	defer func() { _ = watcher.Close() }()

	if err := w.refreshWatchSet(watcher); err != nil {
		w.logger.Error("failed to configure taskfile watcher", "dir", w.rootDir, "err", err)
		return
	}

	w.logger.Info("watching taskfiles for changes", "dir", w.rootDir)

	// The first reload runs at once: it finds a failed initial load, and any
	// change made before the watches were in place.
	timer := time.NewTimer(0)
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			return

		case event, ok := <-watcher.Events:
			if !ok {
				return
			}
			if w.shouldReloadForEvent(event) {
				timer.Reset(debounceInterval)
			}

		case <-timer.C:
			if !w.tryReload(watcher) {
				timer.Reset(retryInterval)
			}

		case err, ok := <-watcher.Errors:
			if !ok {
				return
			}
			w.logger.Warn("watcher error", "err", err)
		}
	}
}

// tryReload reloads and reports whether it succeeded. A failure that repeats is
// logged as an error once.
func (w *Watcher) tryReload(watcher *fsnotify.Watcher) bool {
	err := w.reload(watcher)
	if err == nil {
		w.lastFailure = ""
		return true
	}

	level := slog.LevelError
	if err.Error() == w.lastFailure {
		level = slog.LevelDebug
	}
	w.lastFailure = err.Error()
	w.logger.Log(context.Background(), level, "failed to reload taskfile", "dir", w.rootDir, "err", err)
	return false
}

func (w *Watcher) reload(watcher *fsnotify.Watcher) error {
	changed, err := w.server.ReloadTools()
	if err != nil {
		return err
	}
	if err := w.refreshWatchSet(watcher); err != nil {
		return fmt.Errorf("refreshing the watch set: %w", err)
	}
	if changed {
		w.logger.Info("taskfile changed, tools updated", "dir", w.rootDir)
	}
	return nil
}

func (w *Watcher) refreshWatchSet(watcher *fsnotify.Watcher) error {
	nextDirs := map[string]struct{}{
		w.rootDir: {},
	}
	nextFiles := make(map[string]struct{})

	for _, file := range w.server.SourceFiles() {
		normalized, ok := normalizeTaskfilePath(".", file)
		if !ok {
			continue
		}
		nextFiles[normalized] = struct{}{}
		nextDirs[filepath.Dir(normalized)] = struct{}{}
	}

	// Add every directory each time: a deleted directory loses its watch, and
	// one recreated at the same path needs a new one.
	for dir := range nextDirs {
		if err := watcher.Add(dir); err != nil {
			return err
		}
	}

	for _, dir := range watcher.WatchList() {
		if _, keep := nextDirs[dir]; keep {
			continue
		}
		if err := watcher.Remove(dir); err != nil {
			w.logger.Warn("failed to remove watch directory", "dir", dir, "err", err)
		}
	}

	w.watchedFiles = nextFiles
	return nil
}

func (w *Watcher) shouldReloadForEvent(event fsnotify.Event) bool {
	if event.Op&(fsnotify.Write|fsnotify.Create|fsnotify.Rename|fsnotify.Remove) == 0 {
		return false
	}

	path, ok := normalizeTaskfilePath(".", event.Name)
	if !ok {
		return false
	}

	if _, watched := w.watchedFiles[path]; watched {
		return true
	}

	return filepath.Dir(path) == w.rootDir && isRootTaskfileName(filepath.Base(path))
}

func isRootTaskfileName(name string) bool {
	return name == "Taskfile.yml" || name == "Taskfile.yaml"
}
