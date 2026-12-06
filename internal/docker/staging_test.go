package docker

import (
	"archive/tar"
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStageMountArchiveDirectoryAndPermissions(t *testing.T) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	mtime := time.Date(2025, 1, 15, 10, 30, 0, 0, time.UTC)

	_ = tw.WriteHeader(&tar.Header{Name: "data/", Mode: 0555, Typeflag: tar.TypeDir, ModTime: mtime})
	_ = tw.WriteHeader(&tar.Header{Name: "data/sub/", Mode: 0500, Typeflag: tar.TypeDir, ModTime: mtime})
	fileData := []byte("hello volume")
	_ = tw.WriteHeader(&tar.Header{Name: "data/sub/file.txt", Mode: 0444, Size: int64(len(fileData)), Typeflag: tar.TypeReg, ModTime: mtime})
	_, _ = tw.Write(fileData)
	_ = tw.WriteHeader(&tar.Header{Name: "data/link.txt", Linkname: "sub/file.txt", Typeflag: tar.TypeSymlink})
	_ = tw.WriteHeader(&tar.Header{Name: "data/hard.txt", Linkname: "data/sub/file.txt", Typeflag: tar.TypeLink})
	_ = tw.Close()

	target := filepath.Join(t.TempDir(), "staged")
	if err := StageMountArchive(context.Background(), &buf, target); err != nil {
		t.Fatalf("StageMountArchive() error = %v", err)
	}

	got, err := os.ReadFile(filepath.Join(target, "sub", "file.txt"))
	if err != nil {
		t.Fatalf("read staged file: %v", err)
	}
	if string(got) != "hello volume" {
		t.Fatalf("unexpected file contents %q", string(got))
	}

	info, err := os.Stat(filepath.Join(target, "sub", "file.txt"))
	if err != nil {
		t.Fatalf("stat staged file: %v", err)
	}
	if !info.ModTime().Equal(mtime) {
		t.Errorf("mtime = %v, want %v", info.ModTime(), mtime)
	}

	linkTarget, err := os.Readlink(filepath.Join(target, "link.txt"))
	if err != nil || linkTarget != "sub/file.txt" {
		t.Errorf("Readlink = (%q, %v), want sub/file.txt", linkTarget, err)
	}

	hardData, err := os.ReadFile(filepath.Join(target, "hard.txt"))
	if err != nil || string(hardData) != "hello volume" {
		t.Errorf("hardlink read = (%q, %v), want hello volume", string(hardData), err)
	}

	// Verify cleanup works despite restrictive 0555/0500 modes in the tar stream.
	if err := os.RemoveAll(target); err != nil {
		t.Fatalf("RemoveAll failed on staged files: %v", err)
	}
}

func TestStageMountArchiveSingleFile(t *testing.T) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	content := []byte("server {}")
	_ = tw.WriteHeader(&tar.Header{Name: "nginx.conf", Mode: 0644, Size: int64(len(content)), Typeflag: tar.TypeReg})
	_, _ = tw.Write(content)
	_ = tw.Close()

	target := filepath.Join(t.TempDir(), "staged-file")
	if err := StageMountArchive(context.Background(), &buf, target); err != nil {
		t.Fatalf("StageMountArchive() single file error = %v", err)
	}

	got, err := os.ReadFile(filepath.Join(target, "nginx.conf"))
	if err != nil || string(got) != "server {}" {
		t.Fatalf("got (%q, %v), want server {}", string(got), err)
	}
}

func TestStageMountArchiveRejectsPathTraversal(t *testing.T) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	content := []byte("evil")
	_ = tw.WriteHeader(&tar.Header{Name: "../../etc/passwd", Mode: 0644, Size: int64(len(content)), Typeflag: tar.TypeReg})
	_, _ = tw.Write(content)
	_ = tw.Close()

	target := filepath.Join(t.TempDir(), "staged-traversal")
	err := StageMountArchive(context.Background(), &buf, target)
	if err == nil || !strings.Contains(err.Error(), "traversal") {
		t.Fatalf("expected path traversal error, got %v", err)
	}
}

func TestStageMountArchiveDefersSymlinksAgainstTarSlip(t *testing.T) {
	outside := t.TempDir()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	_ = tw.WriteHeader(&tar.Header{Name: "data/", Mode: 0755, Typeflag: tar.TypeDir})
	_ = tw.WriteHeader(&tar.Header{Name: "data/escape", Linkname: outside, Typeflag: tar.TypeSymlink})
	content := []byte("owned")
	_ = tw.WriteHeader(&tar.Header{Name: "data/escape/pwned.txt", Mode: 0644, Size: int64(len(content)), Typeflag: tar.TypeReg})
	_, _ = tw.Write(content)
	_ = tw.Close()

	target := filepath.Join(t.TempDir(), "staged-symlinks")
	if err := StageMountArchive(context.Background(), &buf, target); err != nil {
		t.Fatalf("StageMountArchive() error = %v", err)
	}
	if _, err := os.Stat(filepath.Join(outside, "pwned.txt")); !os.IsNotExist(err) {
		t.Fatalf("symlink tar-slip wrote outside staging root: %v", err)
	}
}

func TestStagingPathForMount(t *testing.T) {
	got := StagingPathForMount("/data", "docker-pg", "postgres", "/var/lib/postgresql/data/")
	want := filepath.Join("/data", "docker-staging", "docker-pg", "postgres", "var", "lib", "postgresql", "data")
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}
