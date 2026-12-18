//go:build windows

package mediastore

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// holdWithoutDeleteSharing opens path the way external Windows tools such as
// scanners and indexers commonly do: os.Open shares read and write access but
// not delete, so Windows refuses to replace the file while it stays open.
func holdWithoutDeleteSharing(t *testing.T, path string) *os.File {
	t.Helper()
	file, err := os.Open(path)
	require.NoError(t, err)
	return file
}

func withReplaceRetryWindow(t *testing.T, window time.Duration) {
	t.Helper()
	previous := localReplaceRetry
	localReplaceRetry.window = window
	t.Cleanup(func() { localReplaceRetry = previous })
}

func saveOriginal(t *testing.T) (*LocalStorage, string) {
	t.Helper()
	dir := t.TempDir()
	storage := NewLocalStorage(dir, "/media")
	path, err := storage.Save(context.Background(), "workspace/media.bin", strings.NewReader("original"))
	require.NoError(t, err)
	return storage, path
}

func requireOnlyObject(t *testing.T, path, content string) {
	t.Helper()
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, content, string(got))
	entries, err := os.ReadDir(filepath.Dir(path))
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, filepath.Base(path), entries[0].Name())
}

func TestLocalStorageWindowsReplaceWaitsForReleasedExternalHandle(t *testing.T) {
	withReplaceRetryWindow(t, 10*time.Second)
	storage, path := saveOriginal(t)
	external := holdWithoutDeleteSharing(t, path)
	const holdFor = 200 * time.Millisecond
	released := make(chan struct{})
	go func() {
		time.Sleep(holdFor)
		_ = external.Close()
		close(released)
	}()

	started := time.Now()
	_, err := storage.Save(context.Background(), "workspace/media.bin", strings.NewReader("replacement"))
	<-released
	require.NoError(t, err)
	require.GreaterOrEqual(t, time.Since(started), holdFor, "Save must wait for the external handle")
	requireOnlyObject(t, path, "replacement")
}

func TestLocalStorageWindowsPersistentExternalHandleKeepsOriginal(t *testing.T) {
	withReplaceRetryWindow(t, 250*time.Millisecond)
	storage, path := saveOriginal(t)
	external := holdWithoutDeleteSharing(t, path)
	defer external.Close()

	_, err := storage.Save(context.Background(), "workspace/media.bin", strings.NewReader("replacement"))
	require.ErrorIs(t, err, os.ErrPermission)
	requireOnlyObject(t, path, "original")
}

func TestLocalStorageWindowsReplaceRetryStopsOnCancellation(t *testing.T) {
	withReplaceRetryWindow(t, time.Minute)
	storage, path := saveOriginal(t)
	external := holdWithoutDeleteSharing(t, path)
	defer external.Close()
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)

	started := time.Now()
	_, err := storage.Save(ctx, "workspace/media.bin", strings.NewReader("replacement"))
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorIs(t, err, os.ErrPermission)
	require.Less(t, time.Since(started), 10*time.Second)
	requireOnlyObject(t, path, "original")
}

func TestLocalStorageWindowsDirectoryDestinationIsNotRetried(t *testing.T) {
	withReplaceRetryWindow(t, time.Minute)
	dir := t.TempDir()
	storage := NewLocalStorage(dir, "/media")
	require.NoError(t, os.Mkdir(filepath.Join(dir, "target"), 0o755))

	started := time.Now()
	_, err := storage.Save(context.Background(), "target", strings.NewReader("content"))
	require.Error(t, err)
	require.Less(t, time.Since(started), 10*time.Second)
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, "target", entries[0].Name())
}
