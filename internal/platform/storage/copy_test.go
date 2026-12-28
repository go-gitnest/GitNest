package storage

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
)

func TestCopyRepositoryCopiesBareContentToDerivedTarget(t *testing.T) {
	layout := newLayout(t)
	sourceID, targetID := uuid.NewString(), uuid.NewString()
	source, err := layout.EnsureRepository(sourceID)
	if err != nil {
		t.Fatalf("ensure source: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(source, "objects", "aa"), 0o750); err != nil {
		t.Fatalf("mkdir objects: %v", err)
	}
	if err := os.WriteFile(filepath.Join(source, "HEAD"), []byte("ref: refs/heads/main\n"), 0o640); err != nil {
		t.Fatalf("write HEAD: %v", err)
	}
	if err := os.WriteFile(filepath.Join(source, "objects", "aa", "pack"), []byte("content"), 0o640); err != nil {
		t.Fatalf("write object: %v", err)
	}
	if err := layout.CopyRepository(context.Background(), sourceID, targetID); err != nil {
		t.Fatalf("copy repository: %v", err)
	}
	target, err := layout.RepositoryPath(targetID)
	if err != nil {
		t.Fatalf("target path: %v", err)
	}
	for _, name := range []string{"HEAD", filepath.Join("objects", "aa", "pack")} {
		got, readErr := os.ReadFile(filepath.Join(target, name))
		if readErr != nil {
			t.Fatalf("read copied %s: %v", name, readErr)
		}
		want := "content"
		if name == "HEAD" {
			want = "ref: refs/heads/main\n"
		}
		if string(got) != want {
			t.Errorf("copied %s = %q, want %q", name, got, want)
		}
	}
}
