package oparchive

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io/fs"
	"path/filepath"
	"time"
)

// StopStamp 在停稳核验读取之前取样，防止把读取之后的变更当成已核验内容。
type StopStamp struct {
	source  [32]byte
	archive [32]byte
}

// CaptureStop 只为可复用的本次核验采集元数据，近期写入仍交给完整复核。
func CaptureStop(ctx context.Context, root, id string, online bool) StopStamp {
	if _, err := archiveDir(root, id, !online); err != nil {
		return StopStamp{}
	}
	cutoff := time.Now().Add(-2 * time.Second)
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00", root)
	err := walkSource(ctx, root, func(filename, name string, info fs.FileInfo) error {
		fmt.Fprintf(h, "%s\x00", name)
		if info == nil {
			return nil
		}
		if !info.IsDir() && (info.ModTime().IsZero() || !info.ModTime().Before(cutoff)) {
			return ErrSourceChanged
		}
		return stampFile(h, filename)
	})
	if err != nil {
		return StopStamp{}
	}
	stamp := StopStamp{source: [32]byte(h.Sum(nil))}
	if online {
		stamp.archive = archiveStamp(root, id)
	}
	return stamp
}

func archiveStamp(root, id string) [32]byte {
	h := sha256.New()
	if err := stampFile(h, filepath.Join(root, archiveName(id))); err != nil {
		return [32]byte{}
	}
	return [32]byte(h.Sum(nil))
}

// Bind 把清单绑定到本次实际交付的记录。新写出的归档在 swap 仍要首次核验落盘字节。
func (s StopStamp) Bind(root string, r Record) [32]byte {
	if s.source == [32]byte{} {
		return [32]byte{}
	}
	archive := archiveStamp(root, r.BackupID)
	if archive == [32]byte{} || r.VerifiedAtStop == "reused" && archive != s.archive {
		return [32]byte{}
	}
	h := sha256.New()
	h.Write(s.source[:])
	h.Write(archive[:])
	if err := json.NewEncoder(h).Encode(r); err != nil {
		return [32]byte{}
	}
	return [32]byte(h.Sum(nil))
}

// VerifySwap 只接受同一租约内一次性使用的证据。无命中时保留原完整核验。
func VerifySwap(ctx context.Context, root, id string, r Record, proof [32]byte) error {
	if proof == [32]byte{} || checkRecord(id, r) != nil || CaptureStop(ctx, root, id, true).Bind(root, r) != proof {
		return VerifyAtStop(ctx, root, id, r)
	}
	path := filepath.Join(root, r.ArchivePath)
	if r.VerifiedAtStop != "reused" {
		_, _, err := checkArchive(ctx, path, r.ArchiveSHA256, func(z *zip.Reader) error {
			return checkRestoreSpace(ctx, root, z)
		})
		return err
	}
	z, err := zip.OpenReader(path)
	if err != nil {
		return err
	}
	defer z.Close()
	if err := validateEntries(&z.Reader); err != nil {
		return err
	}
	return checkRestoreSpace(ctx, root, &z.Reader)
}
