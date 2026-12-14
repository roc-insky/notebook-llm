package backup

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/klauspost/compress/zstd"
)

// writeNotesArchive tars the live note tree (never trash, never backups) and
// compresses it with zstd. Header names are relative to the data directory,
// so the archive contains a single top-level notes/ directory.
func writeNotesArchive(ctx context.Context, root, dest string) error {
	f, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("backup: create notes archive: %w", err)
	}
	zw, err := zstd.NewWriter(f)
	if err != nil {
		_ = f.Close()
		return fmt.Errorf("backup: zstd writer: %w", err)
	}
	tw := tar.NewWriter(zw)
	if err := addNotesTree(ctx, tw, root); err != nil {
		_ = tw.Close()
		_ = zw.Close()
		_ = f.Close()
		return err
	}
	if err := tw.Close(); err != nil {
		_ = zw.Close()
		_ = f.Close()
		return fmt.Errorf("backup: close tar: %w", err)
	}
	if err := zw.Close(); err != nil {
		_ = f.Close()
		return fmt.Errorf("backup: close zstd: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("backup: sync notes archive: %w", err)
	}
	return f.Close()
}

func addNotesTree(ctx context.Context, tw *tar.Writer, root string) error {
	if _, err := os.Lstat(root); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil // an empty notebook still gets a valid (empty) archive
		}
		return err
	}
	base := filepath.Dir(root)
	return filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if d.Type()&os.ModeSymlink != 0 {
			// A symlink is not note data; following it could leak or loop.
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(base, p)
		if err != nil {
			return err
		}
		name := filepath.ToSlash(rel)
		hdr, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		hdr.Name = name
		if info.IsDir() {
			hdr.Name = strings.TrimSuffix(name, "/") + "/"
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return fmt.Errorf("backup: tar header %s: %w", name, err)
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		src, err := os.Open(p)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(tw, src)
		closeErr := src.Close()
		if copyErr != nil {
			return fmt.Errorf("backup: tar %s: %w", name, copyErr)
		}
		return closeErr
	})
}

// extractNotesArchive unpacks a notes archive into dataDir. Every member name
// is normalized and must stay below notes/; an absolute path, a backslash, a
// .. component, or a symlink member is a hard failure. Files are created with
// O_EXCL so a malicious duplicate cannot overwrite an earlier member.
func extractNotesArchive(ctx context.Context, dataDir, archive string) error {
	f, err := os.Open(archive)
	if err != nil {
		return fmt.Errorf("restore: open notes archive: %w", err)
	}
	defer f.Close()
	zr, err := zstd.NewReader(f)
	if err != nil {
		return fmt.Errorf("restore: read zstd: %w", err)
	}
	defer zr.Close()

	tr := tar.NewReader(zr)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("restore: read tar: %w", err)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		clean, err := safeMemberName(hdr.Name)
		if err != nil {
			return err
		}
		target := filepath.Join(dataDir, filepath.FromSlash(clean))
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o700); err != nil {
				return fmt.Errorf("restore: mkdir %s: %w", clean, err)
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
				return fmt.Errorf("restore: mkdir %s: %w", filepath.Dir(clean), err)
			}
			out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
			if err != nil {
				return fmt.Errorf("restore: create %s: %w", clean, err)
			}
			_, copyErr := io.Copy(out, tr)
			closeErr := out.Close()
			if copyErr != nil {
				return fmt.Errorf("restore: write %s: %w", clean, copyErr)
			}
			if closeErr != nil {
				return fmt.Errorf("restore: close %s: %w", clean, closeErr)
			}
		default:
			return fmt.Errorf("restore: unsafe member %q: unsupported type", hdr.Name)
		}
	}
}

// safeMemberName validates one archive member. The returned name is a clean
// slash path relative to the data directory and always lives under notes/.
func safeMemberName(name string) (string, error) {
	if name == "" || strings.ContainsRune(name, 0) || strings.Contains(name, "\\") {
		return "", fmt.Errorf("restore: unsafe member name %q", name)
	}
	if path.IsAbs(name) {
		return "", fmt.Errorf("restore: absolute member name %q", name)
	}
	clean := path.Clean(name)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("restore: unsafe member %q: escapes data dir", name)
	}
	if clean != "notes" && !strings.HasPrefix(clean, "notes/") {
		return "", fmt.Errorf("restore: unsafe member %q: outside notes/", name)
	}
	return clean, nil
}
