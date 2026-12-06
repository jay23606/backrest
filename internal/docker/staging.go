package docker

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/garethgeorge/backrest/internal/config/validationutil"
)

// StagingPlanDir returns the root directory under dataDir used for staging a plan's archive mounts.
func StagingPlanDir(dataDir, planID string) string {
	safePlanID := validationutil.SanitizeID(planID)
	if safePlanID == "" {
		safePlanID = "docker-plan"
	}
	return filepath.Join(dataDir, "docker-staging", safePlanID)
}

// StagingPathForMount returns a deterministic staging directory path for a container mount destination.
// Keeping this path deterministic across runs preserves restic parent snapshot matching and clean snapshot trees.
func StagingPathForMount(dataDir, planID, containerName, dest string) string {
	safeContainer := validationutil.SanitizeID(NormalizeContainerName(containerName))
	if safeContainer == "" {
		safeContainer = "container"
	}
	cleanDest := strings.TrimPrefix(path.Clean("/"+dest), "/")
	if cleanDest == "" || cleanDest == "." {
		cleanDest = "root"
	}
	return filepath.Join(StagingPlanDir(dataDir, planID), safeContainer, filepath.FromSlash(cleanDest))
}

// StageMountArchive safely extracts a Docker container archive tar stream into targetDir.
func StageMountArchive(ctx context.Context, r io.Reader, targetDir string) error {
	if err := os.RemoveAll(targetDir); err != nil {
		return fmt.Errorf("clean staging dir %q: %w", targetDir, err)
	}
	if err := os.MkdirAll(targetDir, 0700); err != nil {
		return fmt.Errorf("create staging dir %q: %w", targetDir, err)
	}

	type dirTime struct {
		path  string
		mtime time.Time
	}
	type deferredSymlink struct {
		linkname string
		outPath  string
	}
	var dirTimes []dirTime
	var symlinks []deferredSymlink

	tr := tar.NewReader(r)
	first := true
	stripPrefix := ""
	rootName := ""

	for {
		if err := ctx.Err(); err != nil {
			return err
		}

		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read docker archive tar: %w", err)
		}

		if err := validateTarPath(hdr.Name); err != nil {
			return err
		}
		slashName := strings.TrimPrefix(path.Clean("/"+filepath.ToSlash(hdr.Name)), "/")
		if first {
			first = false
			// Docker's /archive endpoint wraps a directory target in its basename directory
			// (e.g. "data/..."), whereas a single-file mount is emitted as "<filename>".
			if hdr.Typeflag == tar.TypeDir && slashName != "" && slashName != "." {
				rootName = slashName
				stripPrefix = slashName + "/"
				dirTimes = append(dirTimes, dirTime{path: targetDir, mtime: hdr.ModTime})
				continue
			}
		}

		relTar := slashName
		if stripPrefix != "" {
			if relTar == rootName {
				continue
			}
			relTar = strings.TrimPrefix(relTar, stripPrefix)
		}
		if relTar == "" || relTar == "." {
			continue
		}

		outPath, err := safeJoinUnder(targetDir, relTar)
		if err != nil {
			return err
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			perm := fs.FileMode(hdr.Mode)&0777 | 0700
			if err := os.MkdirAll(outPath, perm); err != nil {
				return fmt.Errorf("mkdir %q: %w", outPath, err)
			}
			// Ensure existing directories are writable by owner in case children came out-of-order.
			_ = os.Chmod(outPath, perm)
			dirTimes = append(dirTimes, dirTime{path: outPath, mtime: hdr.ModTime})

		case tar.TypeReg, tar.TypeRegA:
			if err := os.MkdirAll(filepath.Dir(outPath), 0700); err != nil {
				return fmt.Errorf("create parent dir for %q: %w", outPath, err)
			}
			perm := fs.FileMode(hdr.Mode)&0777 | 0600
			f, err := os.OpenFile(outPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
			if err != nil {
				return fmt.Errorf("create staged file %q: %w", outPath, err)
			}
			_, copyErr := io.Copy(f, tr)
			closeErr := f.Close()
			if copyErr != nil {
				return fmt.Errorf("write staged file %q: %w", outPath, copyErr)
			}
			if closeErr != nil {
				return fmt.Errorf("close staged file %q: %w", outPath, closeErr)
			}
			if !hdr.ModTime.IsZero() {
				_ = os.Chtimes(outPath, hdr.ModTime, hdr.ModTime)
			}

		case tar.TypeSymlink:
			// Defer symlink creation until after files/dirs are extracted so subsequent
			// archive entries cannot write through an earlier symlink.
			symlinks = append(symlinks, deferredSymlink{linkname: hdr.Linkname, outPath: outPath})

		case tar.TypeLink:
			if err := validateTarPath(hdr.Linkname); err != nil {
				return fmt.Errorf("unsafe hardlink target %q: %w", hdr.Linkname, err)
			}
			linkRel := strings.TrimPrefix(path.Clean("/"+filepath.ToSlash(hdr.Linkname)), "/")
			if stripPrefix != "" {
				linkRel = strings.TrimPrefix(linkRel, stripPrefix)
			}
			linkTarget, err := safeJoinUnder(targetDir, linkRel)
			if err != nil {
				return fmt.Errorf("unsafe hardlink target %q: %w", hdr.Linkname, err)
			}
			if err := os.MkdirAll(filepath.Dir(outPath), 0700); err != nil {
				return fmt.Errorf("create parent dir for hardlink %q: %w", outPath, err)
			}
			_ = os.RemoveAll(outPath)
			if err := os.Link(linkTarget, outPath); err != nil {
				return fmt.Errorf("create staged hardlink %q -> %q: %w", outPath, linkTarget, err)
			}

		default:
			// Skip device nodes, FIFOs, PAX headers, etc. cleanly.
		}
	}

	for _, sl := range symlinks {
		if err := os.MkdirAll(filepath.Dir(sl.outPath), 0700); err != nil {
			return fmt.Errorf("create parent dir for symlink %q: %w", sl.outPath, err)
		}
		_ = os.RemoveAll(sl.outPath)
		if err := os.Symlink(sl.linkname, sl.outPath); err != nil {
			return fmt.Errorf("create staged symlink %q: %w", sl.outPath, err)
		}
	}

	// Restore directory modification times bottom-up after file writes finish.
	for i := len(dirTimes) - 1; i >= 0; i-- {
		dt := dirTimes[i]
		if !dt.mtime.IsZero() {
			_ = os.Chtimes(dt.path, dt.mtime, dt.mtime)
		}
	}

	return nil
}

func validateTarPath(rawName string) error {
	rawSlash := filepath.ToSlash(rawName)
	if strings.HasPrefix(rawSlash, "/") || slices.Contains(strings.Split(rawSlash, "/"), "..") {
		return fmt.Errorf("unsafe tar path traversal %q", rawName)
	}
	return nil
}

func safeJoinUnder(rootDir, slashRel string) (string, error) {
	if err := validateTarPath(slashRel); err != nil {
		return "", err
	}
	cleanSlash := path.Clean("/" + slashRel)
	trimmed := strings.TrimPrefix(cleanSlash, "/")
	if trimmed == "" || trimmed == "." {
		return "", fmt.Errorf("empty tar entry path %q", slashRel)
	}
	joined := filepath.Join(rootDir, filepath.FromSlash(trimmed))
	rel, err := filepath.Rel(rootDir, joined)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("tar path %q escapes staging root", slashRel)
	}
	return joined, nil
}
