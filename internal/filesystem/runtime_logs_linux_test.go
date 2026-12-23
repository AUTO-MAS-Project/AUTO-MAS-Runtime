//go:build linux

package filesystem

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestRuntimeLogSampleDigest_RejectsTruncatedShortRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sample.log")
	payload := make([]byte, runtimeLogSampleBytes+64)
	for i := range payload {
		payload[i] = byte(i%251 + 1)
	}
	if err := os.WriteFile(path, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()

	// 头部短读：声称长度大于实际文件长度（且 <= 4 KiB）时返回 ErrIdentityChanged。
	shortPath := filepath.Join(t.TempDir(), "short.log")
	if err := os.WriteFile(shortPath, []byte("abc"), 0o600); err != nil {
		t.Fatal(err)
	}
	shortFile, err := os.Open(shortPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = shortFile.Close() }()
	if _, err := runtimeLogSampleDigest(t.Context(), shortFile, 16); !errors.Is(err, ErrIdentityChanged) {
		t.Fatalf("head short read error = %v, want ErrIdentityChanged", err)
	}

	// 尾部短读：文件超过 4 KiB 但声称长度大于实际长度时返回 ErrIdentityChanged。
	if _, err := runtimeLogSampleDigest(t.Context(), file, int64(len(payload)+128)); !errors.Is(err, ErrIdentityChanged) {
		t.Fatalf("tail short read error = %v, want ErrIdentityChanged", err)
	}
}
