package viper

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
	viperLib "github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/flyteorg/flyte/flytestdlib/config"
)

const (
	eventuallyWait = 10 * time.Second
	eventuallyTick = 50 * time.Millisecond
)

// countWatchers replaces newFSWatcher with a wrapper that counts how many watchers are created.
func countWatchers(t *testing.T) *int32 {
	var count int32
	orig := newFSWatcher
	newFSWatcher = func() (*fsnotify.Watcher, error) {
		atomic.AddInt32(&count, 1)
		return orig()
	}

	t.Cleanup(func() { newFSWatcher = orig })
	return &count
}

func writeConfig(t *testing.T, file, value string) {
	require.NoError(t, os.WriteFile(file, []byte("key: "+value+"\n"), 0600))
}

// snapshotOnChange registers a change callback that, from the watcher goroutine, records each viper's "key" value so the
// test can observe reloads without racing with the watcher.
func snapshotOnChange(c *CollectionProxy, vipers []*viperLib.Viper) func() []string {
	var latest atomic.Value
	latest.Store([]string{})
	c.OnConfigChange(func(in fsnotify.Event) {
		values := make([]string, 0, len(vipers))
		for _, v := range vipers {
			values = append(values, v.GetString("key"))
		}

		latest.Store(values)
	})

	return func() []string { return latest.Load().([]string) }
}

func newProxy(t *testing.T, files ...string) (*CollectionProxy, []*viperLib.Viper) {
	vipers := make([]*viperLib.Viper, 0, len(files))
	underlying := make([]Viper, 0, len(files))
	for _, f := range files {
		v := viperLib.New()
		v.SetConfigFile(f)
		vipers = append(vipers, v)
		underlying = append(underlying, v)
	}

	c := &CollectionProxy{underlying: underlying}
	require.NoError(t, c.ReadInConfig())
	return c, vipers
}

func TestCollectionProxy_WatchConfig_SingleWatcher(t *testing.T) {
	count := countWatchers(t)
	dir := t.TempDir()
	otherDir := t.TempDir()
	files := []string{
		filepath.Join(dir, "a.yaml"),
		filepath.Join(dir, "b.yaml"),
		filepath.Join(dir, "c.yaml"),
		filepath.Join(otherDir, "d.yaml"),
	}
	for _, f := range files {
		writeConfig(t, f, "v1")
	}

	c, vipers := newProxy(t, files...)
	latest := snapshotOnChange(c, vipers)
	c.WatchConfig()

	assert.Equal(t, int32(1), atomic.LoadInt32(count))

	// A change to any one of the files reloads it and fires the callback.
	writeConfig(t, files[1], "v2")
	assert.Eventually(t, func() bool {
		values := latest()
		return len(values) == len(files) && values[1] == "v2"
	}, eventuallyWait, eventuallyTick)

	writeConfig(t, files[3], "v3")
	assert.Eventually(t, func() bool {
		values := latest()
		return len(values) == len(files) && values[3] == "v3"
	}, eventuallyWait, eventuallyTick)

	assert.Equal(t, []string{"v1", "v2", "v1", "v3"}, latest())
	assert.Equal(t, int32(1), atomic.LoadInt32(count))
}

func TestCollectionProxy_WatchConfig_ConfigMapSymlinkSwap(t *testing.T) {
	if runtime.GOOS != "linux" {
		// fsnotify's kqueue backend (v1.9+) emits no event when a symlink is renamed over an existing one, so neither
		// this watcher nor viperLib.WatchConfig sees the swap there. ConfigMap volumes are Linux-only.
		t.Skip("symlink swap events are only reliably reported by inotify")
	}

	count := countWatchers(t)
	// Mimic a Kubernetes ConfigMap volume:
	//   <dir>/..v1/{a,b}.yaml
	//   <dir>/..data -> ..v1
	//   <dir>/{a,b}.yaml -> ..data/{a,b}.yaml
	dir := t.TempDir()
	names := []string{"a.yaml", "b.yaml"}
	require.NoError(t, os.Mkdir(filepath.Join(dir, "..v1"), 0700))
	for _, n := range names {
		writeConfig(t, filepath.Join(dir, "..v1", n), "v1")
	}

	require.NoError(t, os.Symlink("..v1", filepath.Join(dir, "..data")))
	files := make([]string, 0, len(names))
	for _, n := range names {
		f := filepath.Join(dir, n)
		require.NoError(t, os.Symlink(filepath.Join("..data", n), f))
		files = append(files, f)
	}

	c, vipers := newProxy(t, files...)
	latest := snapshotOnChange(c, vipers)
	c.WatchConfig()
	assert.Equal(t, int32(1), atomic.LoadInt32(count))

	// Atomically swap ..data to a new version, the way kubelet updates ConfigMap volumes.
	require.NoError(t, os.Mkdir(filepath.Join(dir, "..v2"), 0700))
	for _, n := range names {
		writeConfig(t, filepath.Join(dir, "..v2", n), "v2")
	}

	require.NoError(t, os.Symlink("..v2", filepath.Join(dir, "..data_tmp")))
	require.NoError(t, os.Rename(filepath.Join(dir, "..data_tmp"), filepath.Join(dir, "..data")))

	assert.Eventually(t, func() bool {
		values := latest()
		return len(values) == 2 && values[0] == "v2" && values[1] == "v2"
	}, eventuallyWait, eventuallyTick)
}

func TestAccessor_DisableConfigWatch(t *testing.T) {
	file := filepath.Join(t.TempDir(), "config.yaml")
	writeConfig(t, file, "v1")

	for _, tc := range []struct {
		disable  bool
		watchers int32
	}{
		{disable: false, watchers: 1},
		{disable: true, watchers: 0},
	} {
		count := countWatchers(t)
		a := newAccessor(config.Options{
			SearchPaths:        []string{file},
			RootSection:        config.NewRootSection(),
			DisableConfigWatch: tc.disable,
		})
		assert.NoError(t, a.UpdateConfig(context.Background()))
		assert.Equal(t, tc.watchers, atomic.LoadInt32(count), "disable=%v", tc.disable)
	}
}

func TestCollectionProxy_WatchConfig_NoConfigFiles(t *testing.T) {
	count := countWatchers(t)
	// The accessor creates a file-less viper when no config files are found.
	c := &CollectionProxy{underlying: []Viper{viperLib.New()}}
	c.WatchConfig()
	assert.Equal(t, int32(0), atomic.LoadInt32(count))
}

func TestCollectionProxy_WatchConfig_WatcherCreationFails(t *testing.T) {
	orig := newFSWatcher
	newFSWatcher = func() (*fsnotify.Watcher, error) { return nil, errors.New("too many open files") }
	t.Cleanup(func() { newFSWatcher = orig })

	file := filepath.Join(t.TempDir(), "config.yaml")
	writeConfig(t, file, "v1")
	c, _ := newProxy(t, file)
	// Must log and carry on without hot reload rather than crash the process.
	assert.NotPanics(t, c.WatchConfig)
}

type fakeCloser struct {
	closed int32
	err    error
}

func (f *fakeCloser) Close() error {
	atomic.AddInt32(&f.closed, 1)
	return f.err
}

// startWatchLoop runs runWatchLoop on fake channels and returns them plus a func that waits for the loop to exit.
func startWatchLoop(t *testing.T, c *CollectionProxy, files []*watchedFile, closer *fakeCloser) (
	chan fsnotify.Event, chan error, func()) {
	events := make(chan fsnotify.Event)
	errs := make(chan error)
	done := make(chan struct{})
	go func() {
		c.runWatchLoop(context.Background(), events, errs, closer, files)
		close(done)
	}()

	return events, errs, func() {
		select {
		case <-done:
		case <-time.After(eventuallyWait):
			assert.Fail(t, "watch loop did not stop")
		}

		assert.Equal(t, int32(1), atomic.LoadInt32(&closer.closed))
	}
}

func TestCollectionProxy_RunWatchLoop_RemovedFiles(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a.yaml")
	b := filepath.Join(dir, "b.yaml")
	writeConfig(t, a, "v1")
	writeConfig(t, b, "v1")
	c, vipers := newProxy(t, a, b)
	var changes int32
	c.OnConfigChange(func(in fsnotify.Event) { atomic.AddInt32(&changes, 1) })
	files := []*watchedFile{newWatchedFile(vipers[0], a), newWatchedFile(vipers[1], b)}

	ctx := context.Background()
	assert.True(t, c.handleWatchEvent(ctx, fsnotify.Event{Name: filepath.Join(dir, "other.yaml"), Op: fsnotify.Write}, files))

	require.NoError(t, os.Remove(a))
	assert.True(t, c.handleWatchEvent(ctx, fsnotify.Event{Name: a, Op: fsnotify.Remove}, files))
	assert.False(t, files[0].active)

	// Removing the last watched file stops the loop and closes the watcher.
	closer := &fakeCloser{}
	events, _, wait := startWatchLoop(t, c, files, closer)
	require.NoError(t, os.Remove(b))
	events <- fsnotify.Event{Name: b, Op: fsnotify.Remove}
	wait()
	assert.Equal(t, int32(0), atomic.LoadInt32(&changes))
}

func TestCollectionProxy_RunWatchLoop_Stops(t *testing.T) {
	file := filepath.Join(t.TempDir(), "config.yaml")
	writeConfig(t, file, "v1")

	for _, tc := range []struct {
		name   string
		closer *fakeCloser
		stop   func(events chan fsnotify.Event, errs chan error)
	}{
		{"watcher error", &fakeCloser{}, func(_ chan fsnotify.Event, errs chan error) { errs <- errors.New("overflow") }},
		{"channel closed and close fails", &fakeCloser{err: errors.New("close failed")},
			func(events chan fsnotify.Event, _ chan error) { close(events) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, vipers := newProxy(t, file)
			events, errs, wait := startWatchLoop(t, c, []*watchedFile{newWatchedFile(vipers[0], file)}, tc.closer)
			tc.stop(events, errs)
			wait()
		})
	}
}

func TestCollectionProxy_HandleWatchEvent_InvalidConfig(t *testing.T) {
	file := filepath.Join(t.TempDir(), "config.yaml")
	writeConfig(t, file, "v1")
	c, vipers := newProxy(t, file)
	var changes int32
	c.OnConfigChange(func(in fsnotify.Event) { atomic.AddInt32(&changes, 1) })

	require.NoError(t, os.WriteFile(file, []byte("key: [unterminated\n"), 0600))
	files := []*watchedFile{newWatchedFile(vipers[0], file)}
	// Like viper, a file that fails to parse is logged and the callback still fires.
	assert.True(t, c.handleWatchEvent(context.Background(), fsnotify.Event{Name: file, Op: fsnotify.Write}, files))
	assert.Equal(t, int32(1), atomic.LoadInt32(&changes))
	assert.Equal(t, "v1", vipers[0].GetString("key"))
}

func TestCollectionProxy_WatchConfig_DirAliases(t *testing.T) {
	count := countWatchers(t)
	// One directory reached three ways: absolute, through a symlinked dir and relative to the working dir. inotify
	// names events after one spelling only, so every file must still match.
	dir := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	require.NoError(t, os.Symlink(dir, link))
	writeConfig(t, filepath.Join(dir, "a.yaml"), "v1")
	writeConfig(t, filepath.Join(dir, "b.yaml"), "v1")
	writeConfig(t, filepath.Join(dir, "c.yaml"), "v1")
	t.Chdir(dir)

	c, vipers := newProxy(t, filepath.Join(dir, "a.yaml"), filepath.Join(link, "b.yaml"), "c.yaml")
	latest := snapshotOnChange(c, vipers)
	c.WatchConfig()
	assert.Equal(t, int32(1), atomic.LoadInt32(count))

	for i, name := range []string{"a.yaml", "b.yaml", "c.yaml"} {
		writeConfig(t, filepath.Join(dir, name), "v2")
		assert.Eventually(t, func() bool {
			values := latest()
			return len(values) == 3 && values[i] == "v2"
		}, eventuallyWait, eventuallyTick, name)
	}
}

func TestCollectionProxy_WatchConfig_NoDirWatched(t *testing.T) {
	orig := newFSWatcher
	var created *fsnotify.Watcher
	newFSWatcher = func() (*fsnotify.Watcher, error) {
		w, err := orig()
		created = w
		return w, err
	}
	t.Cleanup(func() { newFSWatcher = orig })

	v := viperLib.New()
	v.SetConfigFile(filepath.Join(t.TempDir(), "missing", "config.yaml"))
	c := &CollectionProxy{underlying: []Viper{v}}
	c.WatchConfig()

	// With nothing to watch, the watcher is closed rather than left idle.
	require.NotNil(t, created)
	assert.Eventually(t, func() bool {
		select {
		case _, ok := <-created.Events:
			return !ok
		default:
			return false
		}
	}, eventuallyWait, eventuallyTick)
}

func TestCollectionProxy_RunWatchLoop_Overflow(t *testing.T) {
	file := filepath.Join(t.TempDir(), "config.yaml")
	writeConfig(t, file, "v1")
	c, vipers := newProxy(t, file)
	latest := snapshotOnChange(c, vipers)
	events, errs, wait := startWatchLoop(t, c, []*watchedFile{newWatchedFile(vipers[0], file)}, &fakeCloser{})

	// The change event was dropped; an overflow reloads every file and keeps the loop running.
	writeConfig(t, file, "v2")
	errs <- fsnotify.ErrEventOverflow
	assert.Eventually(t, func() bool {
		values := latest()
		return len(values) == 1 && values[0] == "v2"
	}, eventuallyWait, eventuallyTick)

	// The loop must still be consuming events after the overflow.
	writeConfig(t, file, "v3")
	select {
	case events <- fsnotify.Event{Name: file, Op: fsnotify.Write}:
	case <-time.After(eventuallyWait):
		t.Fatal("watch loop stopped after the overflow")
	}

	assert.Eventually(t, func() bool {
		values := latest()
		return len(values) == 1 && values[0] == "v3"
	}, eventuallyWait, eventuallyTick)

	close(events)
	wait()
}
