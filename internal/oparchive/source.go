package oparchive

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"
)

type sourceEntry struct {
	info fs.FileInfo
	row  string
}
type sourceSnapshot map[string]sourceEntry

// 缺失的顶层目录沿用空目录水印，子项消失和重定向仍拒绝。
func walkSource(ctx context.Context, root string, directories []string, visit func(string, string, fs.FileInfo) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	flags, err := sourceVolumeFlags(root)
	if err != nil {
		return err
	}
	for _, dir := range directories {
		base := filepath.Join(root, dir)
		err := filepath.WalkDir(base, func(filename string, entry fs.DirEntry, err error) error {
			if e := ctx.Err(); e != nil {
				return e
			}
			if err != nil {
				if filename == base && errors.Is(err, fs.ErrNotExist) {
					return visit(filename, dir, nil)
				}
				return err
			}
			rel, err := filepath.Rel(root, filename)
			if err != nil {
				return err
			}
			name := filepath.ToSlash(rel)
			if !validName(name, directories) {
				return fmt.Errorf("unsafe source name %q", name)
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			if !info.IsDir() && (!info.Mode().IsRegular() || name == dir) {
				return fmt.Errorf("unexpected source type %q", name)
			}
			info, err = sourceInfoForVolume(flags, filename, info)
			if err != nil {
				return err
			}
			return visit(filename, name, info)
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func readRow(ctx context.Context, filename, name string, info fs.FileInfo, z *zip.Writer) (string, error) {
	if info == nil || info.IsDir() {
		if z != nil {
			if _, err := z.Create(name + "/"); err != nil {
				return "", err
			}
		}
		return name + "/\n", nil
	}
	f, err := os.Open(filename)
	if err != nil {
		return "", err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !os.SameFile(info, opened) {
		return "", ErrSourceChanged
	}
	h := sha256.New()
	var out io.Writer = h
	if z != nil {
		header := &zip.FileHeader{Name: name, Method: zip.Deflate}
		header.SetMode(opened.Mode().Perm())
		w, err := z.CreateHeader(header)
		if err != nil {
			return "", err
		}
		out = io.MultiWriter(h, w)
	}
	if _, err := io.Copy(out, cancelReader{ctx.Err, f}); err != nil {
		return "", err
	}
	return fmt.Sprintf("%s\x00%x\n", name, h.Sum(nil)), nil
}

func scan(ctx context.Context, root string, z *zip.Writer) (string, error) {
	return scanSource(ctx, root, z, make(sourceSnapshot), directories)
}

func scanSource(ctx context.Context, root string, z *zip.Writer, rows sourceSnapshot, directories []string) (string, error) {
	err := walkSource(ctx, root, directories, func(filename, name string, info fs.FileInfo) error {
		// Windows 延迟查询目录 ID，必须在首次遍历时固定。
		if info != nil && info.IsDir() && !os.SameFile(info, info) {
			return ErrSourceChanged
		}
		row, err := readRow(ctx, filename, name, info, z)
		if err != nil {
			return err
		}
		rows[name] = sourceEntry{info: info, row: row}
		return nil
	})
	if err != nil {
		return "", err
	}
	names := make([]string, 0, len(rows))
	for name := range rows {
		names = append(names, name)
	}
	slices.Sort(names)
	h := sha256.New()
	for _, name := range names {
		io.WriteString(h, rows[name].row)
	}
	return fmt.Sprintf("sha256:%x", h.Sum(nil)), nil
}

func (rows sourceSnapshot) recheck(ctx context.Context, root string, cutoff time.Time) error {
	count := 0
	err := walkSource(ctx, root, directories, func(filename, name string, info fs.FileInfo) error {
		count++
		old, ok := rows[name]
		if !ok {
			return ErrSourceChanged
		}
		if info == nil || old.info == nil {
			if info != nil || old.info != nil {
				return ErrSourceChanged
			}
			return nil
		}
		if info.IsDir() || old.info.IsDir() {
			if !info.IsDir() || !os.SameFile(old.info, info) {
				return ErrSourceChanged
			}
			return nil
		}
		if !info.ModTime().IsZero() && info.ModTime().Before(cutoff) && info.Size() == old.info.Size() && info.ModTime().Equal(old.info.ModTime()) && os.SameFile(old.info, info) {
			return nil
		}
		row, err := readRow(ctx, filename, name, info, nil)
		if err != nil {
			return err
		}
		if row != old.row {
			return ErrSourceChanged
		}
		return nil
	})
	if err == nil && count != len(rows) {
		return ErrSourceChanged
	}
	return err
}
