package services

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/mini-maxit/file-storage/internal/config"
	"github.com/mini-maxit/file-storage/pkg/filestorage/entities"
)

func newTestService(t *testing.T) (*FileService, string) {
	t.Helper()
	root := t.TempDir()
	fs := NewFileService(&config.Config{RootDirectory: root})
	if err := fs.CreateBucket(entities.Bucket{Name: "b"}); err != nil {
		t.Fatal(err)
	}
	return fs, root
}

// Run with -race: requests share one FileService.
func TestConcurrentAccess(t *testing.T) {
	fs, _ := newTestService(t)

	var wg sync.WaitGroup
	for i := range 20 {
		wg.Go(func() {
			key := fmt.Sprintf("dir/%d.txt", i)
			if err := fs.AddOrUpdateObject("b", key, strings.NewReader("data")); err != nil {
				t.Errorf("upload %s: %v", key, err)
			}
			_, _ = fs.GetBucket("b")
			_, _ = fs.ListObjects("b", "dir/")
			fs.GetAllBucketsMetadata()
			if i%2 == 0 {
				if err := fs.RemoveObject("b", key); err != nil {
					t.Errorf("remove %s: %v", key, err)
				}
			}
		})
	}
	wg.Wait()

	bucket, err := fs.GetBucket("b")
	if err != nil {
		t.Fatal(err)
	}
	if bucket.NumberOfObjects != 10 || bucket.Size != 40 {
		t.Errorf("got %d objects of %d bytes, want 10 of 40", bucket.NumberOfObjects, bucket.Size)
	}
	if err := fs.DeleteBucket("b"); err == nil {
		t.Error("deleted a bucket that still holds objects")
	}
}

func TestFailedUploadKeepsOldObject(t *testing.T) {
	fs, root := newTestService(t)
	if err := fs.AddOrUpdateObject("b", "a.txt", strings.NewReader("old content")); err != nil {
		t.Fatal(err)
	}

	broken := io.MultiReader(strings.NewReader("new"), errReader{})
	if err := fs.AddOrUpdateObject("b", "a.txt", broken); err == nil {
		t.Fatal("expected the interrupted upload to fail")
	}

	content, err := os.ReadFile(filepath.Join(root, "buckets", "b", "a.txt"))
	if err != nil || string(content) != "old content" {
		t.Errorf("got %q, %v; want the old content", content, err)
	}
	if left, _ := os.ReadDir(filepath.Join(root, ".uploads")); len(left) != 0 {
		t.Errorf("temporary files left behind: %v", left)
	}

	// A restart must index the object once and nothing else.
	objects, err := NewFileService(&config.Config{RootDirectory: root}).ListObjects("b", "")
	if err != nil || len(objects) != 1 || objects[0].Key != "a.txt" {
		t.Errorf("after restart got %v, %v", objects, err)
	}
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("connection lost") }
