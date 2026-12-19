package mediastore

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLocalStorageNestedObjectLifecycle(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "media")
	storage := NewLocalStorage(dir, "/media")
	const key = "workspace/video.bin"

	path, err := storage.Save(ctx, key, strings.NewReader("original"))
	require.NoError(t, err)
	require.Equal(t, filepath.Join(dir, "workspace", "video.bin"), path)

	readErr := errors.New("upload interrupted")
	_, err = storage.Save(ctx, key, io.MultiReader(strings.NewReader("partial"), failingReader{readErr}))
	require.ErrorIs(t, err, readErr)
	files, err := os.ReadDir(filepath.Dir(path))
	require.NoError(t, err)
	require.Len(t, files, 1)

	stream, err := storage.OpenRange(ctx, key, 3)
	require.NoError(t, err)
	content, err := io.ReadAll(stream)
	require.NoError(t, err)
	require.NoError(t, stream.Close())
	require.Equal(t, "ginal", string(content))

	require.NoError(t, storage.Delete(ctx, key))
	require.NoError(t, storage.Delete(ctx, key))
	_, err = storage.Open(ctx, key)
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestLocalStorageReplacesExistingObject(t *testing.T) {
	storage := NewLocalStorage(t.TempDir(), "/media")
	ctx := context.Background()
	_, err := storage.Save(ctx, "media.bin", strings.NewReader("old"))
	require.NoError(t, err)
	_, err = storage.Save(ctx, "media.bin", strings.NewReader("replacement"))
	require.NoError(t, err)
	got, err := storage.Open(ctx, "media.bin")
	require.NoError(t, err)
	content, err := io.ReadAll(got)
	require.NoError(t, err)
	require.NoError(t, got.Close())
	require.Equal(t, "replacement", string(content))
}

func TestLocalStorageReplacesObjectWhileOpenReaderHoldsIt(t *testing.T) {
	dir := t.TempDir()
	storage := NewLocalStorage(dir, "/media")
	ctx := context.Background()
	_, err := storage.Save(ctx, "workspace/media.bin", strings.NewReader("old"))
	require.NoError(t, err)
	reader, err := storage.Open(ctx, "workspace/media.bin")
	require.NoError(t, err)
	defer reader.Close()

	_, err = storage.Save(ctx, "workspace/media.bin", strings.NewReader("replacement"))
	require.NoError(t, err)

	held, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.Equal(t, "old", string(held))
	content, err := os.ReadFile(filepath.Join(dir, "workspace", "media.bin"))
	require.NoError(t, err)
	require.Equal(t, "replacement", string(content))
	entries, err := os.ReadDir(filepath.Join(dir, "workspace"))
	require.NoError(t, err)
	require.Len(t, entries, 1)
}

func TestLocalStorageRenameFailureCleansTemporaryFile(t *testing.T) {
	dir := t.TempDir()
	storage := NewLocalStorage(dir, "/media")
	require.NoError(t, os.Mkdir(filepath.Join(dir, "target"), 0755))
	_, err := storage.Save(context.Background(), "target", strings.NewReader("content"))
	require.Error(t, err)
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, "target", entries[0].Name())
}

func TestLocalStorageConcurrentSavesAreAtomic(t *testing.T) {
	storage := NewLocalStorage(t.TempDir(), "/media")
	const writers = 8
	contents := []string{"alpha", "bravo", "charlie", "delta"}
	var wg sync.WaitGroup
	errs := make([]error, writers)
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(i int, content string) {
			defer wg.Done()
			_, errs[i] = storage.Save(context.Background(), "shared.bin", strings.NewReader(content))
		}(i, contents[i%len(contents)])
	}
	wg.Wait()
	for _, err := range errs {
		require.NoError(t, err)
	}
	file, err := storage.Open(context.Background(), "shared.bin")
	require.NoError(t, err)
	got, err := io.ReadAll(file)
	require.NoError(t, err)
	require.NoError(t, file.Close())
	require.Contains(t, contents, string(got))
	entries, err := os.ReadDir(filepath.Dir(filepath.Join(storage.baseDir, "shared.bin")))
	require.NoError(t, err)
	require.Len(t, entries, 1)
}

type failingReader struct{ err error }

func (r failingReader) Read([]byte) (int, error) { return 0, r.err }
