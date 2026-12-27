package uv

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

type pinnedArchiveExtractor struct{ t *testing.T }

func (e pinnedArchiveExtractor) Extract(ctx context.Context, path, staging string) error {
	// 校验和解压分开打开路径。检查这段间隙里其他写者无法替换已验过的文件。
	if f, err := os.OpenFile(path, os.O_WRONLY, 0); err == nil {
		f.Close()
		e.t.Fatal("archive can be modified between verification and extraction")
	}
	return (zipExtractor{}).Extract(ctx, path, staging)
}

func TestBootstrap_OfflineBundlePinned(t *testing.T) {
	layout := newUVTestLayout(t)
	payload := makeUVArchive(t)
	spec := testArtifact(string(payload))
	root := layout.BootstrapCacheDir()
	path := filepath.Join(root, "uv", spec.Name)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".ready"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, payload, 0600); err != nil {
		t.Fatal(err)
	}
	service := newTestBootstrapper(t, layout, spec, &fakeDownloader{}, &fakeVersionChecker{}, pinnedArchiveExtractor{t}, &fakePublisher{})
	if _, err := service.Ensure(t.Context(), testOperationID, testMirrorPolicy(t)); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path, path+".saved"); err != nil {
		t.Fatal(err)
	}
}
