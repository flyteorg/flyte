package viper

import (
	"context"
	"errors"
	"io"
	"path/filepath"

	"github.com/fsnotify/fsnotify"

	"github.com/flyteorg/flyte/flytestdlib/logger"
)

// newFSWatcher creates the fsnotify watcher (one inotify instance on Linux). Overridable in tests.
var newFSWatcher = fsnotify.NewWatcher

// watchedFile tracks the state viper's WatchConfig keeps for a single config file.
type watchedFile struct {
	viper      Viper
	configFile string
	// watchDir is the canonical (absolute, symlink-free) parent directory that is added to the watcher.
	watchDir string
	// watchPath is the config file's path under watchDir, i.e. how the watcher names events for it.
	watchPath      string
	realConfigFile string
	active         bool
}

func newWatchedFile(v Viper, filename string) *watchedFile {
	configFile := filepath.Clean(filename)
	realConfigFile, _ := filepath.EvalSymlinks(filename)
	watchDir := canonicalDir(filepath.Dir(configFile))
	return &watchedFile{
		viper:          v,
		configFile:     configFile,
		watchDir:       watchDir,
		watchPath:      filepath.Join(watchDir, filepath.Base(configFile)),
		realConfigFile: realConfigFile,
		active:         true,
	}
}

// canonicalDir resolves dir to an absolute, symlink-free path. On Linux, inotify keeps one watch per inode and names
// its events after the last path added for it, so different spellings of one directory (relative vs absolute, or via a
// symlinked dir) must be added once, under a single name, for events to match every file in it. Bind mounts of one
// directory at different paths are not resolved.
func canonicalDir(dir string) string {
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}

	if real, err := filepath.EvalSymlinks(dir); err == nil {
		return real
	}

	return dir
}

// matches reports whether a watcher event path refers to this config file.
func (f *watchedFile) matches(eventFile string) bool {
	return eventFile == f.watchPath || eventFile == f.configFile
}

// watchConfigFiles starts a single fsnotify watcher for all the config files of the underlying vipers. It mirrors
// viperLib.WatchConfig semantics (watch the parent directories so atomic saves and Kubernetes ConfigMap ..data symlink
// swaps are detected, re-read the affected viper and fire the change callback) but uses one watcher per process instead
// of one per config file, since each watcher consumes an inotify instance (fs.inotify.max_user_instances is per UID).
func (c *CollectionProxy) watchConfigFiles() {
	ctx := context.Background()
	files := make([]*watchedFile, 0, len(c.underlying))
	dirs := make([]string, 0, 1)
	seenDirs := map[string]bool{}
	for _, v := range c.underlying {
		filename := v.ConfigFileUsed()
		if len(filename) == 0 {
			continue
		}

		f := newWatchedFile(v, filename)
		files = append(files, f)

		if !seenDirs[f.watchDir] {
			seenDirs[f.watchDir] = true
			dirs = append(dirs, f.watchDir)
		}
	}

	if len(files) == 0 {
		return
	}

	watcher, err := newFSWatcher()
	if err != nil {
		logger.Errorf(ctx, "Failed to create config file watcher, config changes will not be picked up until restart. Error: %v", err)
		return
	}

	watchedDirs := 0
	for _, dir := range dirs {
		if err := watcher.Add(dir); err != nil {
			logger.Warnf(ctx, "Failed to watch config directory [%v]. Error: %v", dir, err)
		} else {
			watchedDirs++
		}
	}

	if watchedDirs == 0 {
		logger.Errorf(ctx, "Failed to watch any config directory %v, config changes will not be picked up until restart.", dirs)
		if err := watcher.Close(); err != nil {
			logger.Warnf(ctx, "Failed to close config file watcher. Error: %v", err)
		}

		return
	}

	logger.Debugf(ctx, "Watching [%d] config file(s) in [%d/%d] dir(s) with a single watcher", len(files), watchedDirs,
		len(dirs))

	go c.runWatchLoop(ctx, watcher.Events, watcher.Errors, watcher, files)
}

// runWatchLoop processes watcher events until the watcher fails, its channels close or no watched files remain, then
// closes the watcher.
func (c *CollectionProxy) runWatchLoop(ctx context.Context, events <-chan fsnotify.Event, errs <-chan error,
	watcher io.Closer, files []*watchedFile) {
	defer func() {
		if err := watcher.Close(); err != nil {
			logger.Warnf(ctx, "Failed to close config file watcher. Error: %v", err)
		}
	}()

	for {
		select {
		case event, ok := <-events:
			if !ok {
				return
			}

			if !c.handleWatchEvent(ctx, event, files) {
				logger.Infof(ctx, "All watched config files were removed, stopping config file watcher.")
				return
			}
		case err, ok := <-errs:
			if !ok {
				return
			}

			if errors.Is(err, fsnotify.ErrEventOverflow) {
				// Events were dropped, so changes may have been missed. Re-read everything and keep watching.
				logger.Warnf(ctx, "Config file watcher queue overflowed, reloading all config files. Error: %v", err)
				c.reloadAll(ctx, files)
				continue
			}

			logger.Errorf(ctx, "Config file watcher error, stopping config file watcher. Error: %v", err)
			return
		}
	}
}

// handleWatchEvent applies viperLib.WatchConfig's per-file event filtering to every watched file. It re-reads each
// affected viper, fires the change callback once if any file changed and returns whether any file is still watched.
func (c *CollectionProxy) handleWatchEvent(ctx context.Context, event fsnotify.Event, files []*watchedFile) bool {
	eventFile := filepath.Clean(event.Name)
	changed := false
	remaining := 0
	for _, f := range files {
		if !f.active {
			continue
		}

		currentConfigFile, _ := filepath.EvalSymlinks(f.configFile)
		// We only care about the config file in the following cases:
		// 1 - the config file was modified or created
		// 2 - the real path to the config file changed (e.g. k8s ConfigMap replacement)
		if (f.matches(eventFile) && (event.Has(fsnotify.Write) || event.Has(fsnotify.Create))) ||
			(currentConfigFile != "" && currentConfigFile != f.realConfigFile) {
			f.realConfigFile = currentConfigFile
			if err := f.viper.ReadInConfig(); err != nil {
				logger.Warnf(ctx, "Failed to read config file [%v]. Error: %v", f.configFile, err)
			}

			changed = true
		} else if f.matches(eventFile) && event.Has(fsnotify.Remove) {
			f.active = false
			continue
		}

		remaining++
	}

	if changed && c.onConfigChange != nil {
		c.onConfigChange(event)
	}

	return remaining > 0
}

// reloadAll re-reads every watched config file and fires the change callback once.
func (c *CollectionProxy) reloadAll(ctx context.Context, files []*watchedFile) {
	for _, f := range files {
		if !f.active {
			continue
		}

		f.realConfigFile, _ = filepath.EvalSymlinks(f.configFile)
		if err := f.viper.ReadInConfig(); err != nil {
			logger.Warnf(ctx, "Failed to read config file [%v]. Error: %v", f.configFile, err)
		}
	}

	if c.onConfigChange != nil {
		c.onConfigChange(fsnotify.Event{})
	}
}
