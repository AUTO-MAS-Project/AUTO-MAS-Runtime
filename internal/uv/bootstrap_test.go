package uv

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/mirror"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol"
)

func TestBootstrap_CacheHitAndVersionVerification(t *testing.T) {
	layout := newUVTestLayout(t)
	artifact := testArtifact("cached archive")
	executable, err := layout.UVExecutable(artifact.Version)
	if err != nil {
		t.Fatalf("UVExecutable() error = %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(executable), 0o700); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	if err := os.WriteFile(executable, []byte("fake uv"), 0o700); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	checker := &fakeVersionChecker{}
	downloader := &fakeDownloader{err: errors.New("cache hit must not download")}
	bootstrapper := newTestBootstrapper(t, layout, artifact, downloader, checker, nil, nil)
	policy := testMirrorPolicy(t)

	progressCalls := 0
	got, err := bootstrapper.EnsureWithProgress(
		t.Context(),
		testOperationID,
		policy,
		nil,
		func(mirror.DownloadProgress) error {
			progressCalls++
			return nil
		},
	)
	if err != nil {
		t.Fatalf("Ensure() error = %v", err)
	}
	if got != executable {
		t.Fatalf("Ensure() path = %q, want %q", got, executable)
	}
	if checker.calls != 1 {
		t.Fatalf("version checks = %d, want 1", checker.calls)
	}
	if downloader.calls != 0 {
		t.Fatalf("downloads = %d, want 0", downloader.calls)
	}
	if progressCalls != 0 {
		t.Fatalf("download progress calls = %d, want 0 for cache hit", progressCalls)
	}
}

func TestBootstrap_CachedExecutableFailurePreservesDiagnostics(t *testing.T) {
	layout := newUVTestLayout(t)
	artifact := testArtifact("cached archive")
	executable, err := layout.UVExecutable(artifact.Version)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(executable), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(executable, []byte("fake uv"), 0o700); err != nil {
		t.Fatal(err)
	}
	cause := errors.New("executable access denied")
	checker := &fakeVersionChecker{err: newError(
		protocol.CodeUVExecFailed, protocol.StageUVVerify, "uv 执行失败",
		map[string]any{"failureKind": "start_failed", "windowsError": uint64(5)}, cause,
	)}
	bootstrapper := newTestBootstrapper(t, layout, artifact, &fakeDownloader{}, checker, nil, nil)

	_, err = bootstrapper.Ensure(t.Context(), testOperationID, testMirrorPolicy(t))
	var failure *Error
	if !errors.As(err, &failure) || !errors.Is(err, cause) {
		t.Fatalf("Ensure() error = %v, want original execution failure", err)
	}
	if failure.Code() != protocol.CodeUVExecFailed || failure.Stage() != protocol.StageUVVerify {
		t.Fatalf("failure = %s/%s, want UV_EXEC_FAILED/uv.verify", failure.Code(), failure.Stage())
	}
	details := failure.Details()
	if details["failureKind"] != "start_failed" || details["windowsError"] != uint64(5) {
		t.Fatalf("failure details = %#v, want start_failed and windowsError=5", details)
	}
}

func TestBootstrap_ForwardsDownloadProgress(t *testing.T) {
	layout := newUVTestLayout(t)
	archiveBytes := makeUVArchive(t)
	artifact := testArtifact(string(archiveBytes))
	want := []mirror.DownloadProgress{
		{Received: 0, Total: 1024, Percent: 0},
		{Received: 512, Total: 1024, Percent: 50},
		{Received: 1024, Total: 1024, Percent: 100},
	}
	downloader := &fakeDownloader{payload: archiveBytes, progress: want}
	bootstrapper := newTestBootstrapper(
		t,
		layout,
		artifact,
		downloader,
		&fakeVersionChecker{},
		&fakeExtractor{},
		&fakePublisher{},
	)
	got := make([]mirror.DownloadProgress, 0, len(want))
	clock := time.Unix(100, 0)
	observation := NewArchiveObservation(func() time.Time { clock = clock.Add(3 * time.Millisecond); return clock })

	_, err := bootstrapper.EnsureWithProgress(
		WithArchiveObservation(t.Context(), observation),
		testOperationID,
		testMirrorPolicy(t),
		nil,
		func(progress mirror.DownloadProgress) error {
			got = append(got, progress)
			return nil
		},
	)
	if err != nil {
		t.Fatalf("EnsureWithProgress() error = %v", err)
	}
	if observation.Cached == nil || *observation.Cached || observation.Download == nil || observation.Verify == nil || observation.Unpack == nil || *observation.Download != 3*time.Millisecond || *observation.Verify != 3*time.Millisecond || *observation.Unpack != 3*time.Millisecond {
		t.Fatalf("archive observation = %+v, want completed download, verification and unpack", observation)
	}
	if len(got) != len(want) {
		t.Fatalf("progress events = %#v, want %#v", got, want)
	}
	for index := range want {
		// 轮换回调把本次尝试的源 key 填进 Source（增补 2 C18 第 5 条），目录首位是 agentsmirror。
		expected := want[index]
		expected.Source = "agentsmirror"
		expected.FileName = artifact.Name
		if got[index] != expected {
			t.Errorf("progress[%d] = %#v, want %#v", index, got[index], expected)
		}
	}
}

func TestBootstrap_DownloadProgressFailurePreservesCause(t *testing.T) {
	layout := newUVTestLayout(t)
	archiveBytes := makeUVArchive(t)
	artifact := testArtifact(string(archiveBytes))
	downloader := &fakeDownloader{
		payload: archiveBytes,
		progress: []mirror.DownloadProgress{
			{Received: 512, Total: 1024, Percent: 50},
		},
	}
	bootstrapper := newTestBootstrapper(
		t,
		layout,
		artifact,
		downloader,
		&fakeVersionChecker{},
		&fakeExtractor{},
		&fakePublisher{},
	)
	wantErr := errors.New("injected progress failure")

	_, err := bootstrapper.EnsureWithProgress(
		t.Context(),
		testOperationID,
		testMirrorPolicy(t),
		nil,
		func(mirror.DownloadProgress) error { return wantErr },
	)
	if !errors.Is(err, wantErr) {
		t.Fatalf("EnsureWithProgress() error = %v, want cause %v", err, wantErr)
	}
}

func TestBootstrap_DownloadProgressFailureStopsRotation(t *testing.T) {
	layout := newUVTestLayout(t)
	archiveBytes := makeUVArchive(t)
	artifact := testArtifact(string(archiveBytes))
	downloader := &fakeDownloader{
		payload: archiveBytes,
		progress: []mirror.DownloadProgress{
			{Received: 512, Total: 1024, Percent: 50},
		},
		wrapProgressFailure: true,
		path:                mustDownloadPath(t, layout, artifact.Name),
	}
	// 必须用真实 Rotator：fakeRotationRunner 只调一次尝试且不看 Outcome.Kind，
	// 区分不了 SwitchSource 与 TargetFailure，正是这个缺陷此前漏测的原因。
	rotator, err := mirror.NewRotator()
	if err != nil {
		t.Fatalf("NewRotator() error = %v", err)
	}
	bootstrapper, err := NewBootstrapper(
		layout,
		WithArtifact(artifact),
		WithDownloader(downloader),
		WithVersionChecker(&fakeVersionChecker{}),
		WithBootstrapRotator(rotator),
		WithArchiveExtractor(&fakeExtractor{}),
		WithPublisher(&fakePublisher{}),
	)
	if err != nil {
		t.Fatalf("NewBootstrapper() error = %v", err)
	}
	wantErr := errors.New("injected progress failure")

	_, err = bootstrapper.EnsureWithProgress(
		t.Context(),
		testOperationID,
		testMirrorPolicy(t),
		nil,
		func(mirror.DownloadProgress) error { return wantErr },
	)
	if downloader.calls != 1 {
		t.Fatalf("downloader calls = %d, want 1 (progress failure must stop rotation)", downloader.calls)
	}
	if !errors.Is(err, wantErr) {
		t.Fatalf("EnsureWithProgress() error = %v, want cause %v", err, wantErr)
	}
	var rotationErr *mirror.RotationError
	if errors.As(err, &rotationErr) {
		t.Fatalf("EnsureWithProgress() error = %v, must not be *mirror.RotationError", err)
	}
}

func TestBootstrap_RepairForwardsDownloadProgress(t *testing.T) {
	layout := newUVTestLayout(t)
	archiveBytes := makeUVArchive(t)
	artifact := testArtifact(string(archiveBytes))
	want := mirror.DownloadProgress{Received: 256, Total: 1024, Percent: 25}
	downloader := &fakeDownloader{
		payload:  archiveBytes,
		progress: []mirror.DownloadProgress{want},
	}
	bootstrapper := newTestBootstrapper(
		t,
		layout,
		artifact,
		downloader,
		&fakeVersionChecker{},
		&fakeExtractor{},
		&fakePublisher{},
	)
	var got mirror.DownloadProgress

	_, err := bootstrapper.RepairWithProgress(
		t.Context(),
		testOperationID,
		testMirrorPolicy(t),
		nil,
		func(progress mirror.DownloadProgress) error {
			got = progress
			return nil
		},
	)
	if err != nil {
		t.Fatalf("RepairWithProgress() error = %v", err)
	}
	want.Source = "agentsmirror"
	want.FileName = artifact.Name
	if got != want {
		t.Fatalf("repair progress = %#v, want %#v", got, want)
	}
}

func TestBootstrap_ChecksumMismatch(t *testing.T) {
	layout := newUVTestLayout(t)
	artifact := testArtifact("expected archive")
	downloader := &fakeDownloader{payload: []byte("tampered archive")}
	bootstrapper := newTestBootstrapper(t, layout, artifact, downloader, &fakeVersionChecker{}, nil, nil)

	_, err := bootstrapper.Ensure(t.Context(), testOperationID, testMirrorPolicy(t))
	var operationErr *Error
	if !errors.As(err, &operationErr) {
		t.Fatalf("Ensure() error = %T %v, want uv Error", err, err)
	}
	if operationErr.Code() != protocol.CodeUVChecksumMismatch {
		t.Fatalf("Ensure() code = %q, want %q", operationErr.Code(), protocol.CodeUVChecksumMismatch)
	}
	if downloader.request.ExpectedSize != 0 || !downloader.request.AllowUnknownSize {
		t.Fatalf("download size request = %#v, want response-sized request", downloader.request)
	}
}

func TestBootstrap_AtomicPublish(t *testing.T) {
	layout := newUVTestLayout(t)
	archiveBytes := makeUVArchive(t)
	artifact := testArtifact(string(archiveBytes))
	downloader := &fakeDownloader{payload: archiveBytes}
	checker := &fakeVersionChecker{}
	extractor := &fakeExtractor{}
	publisher := &fakePublisher{}
	bootstrapper := newTestBootstrapper(t, layout, artifact, downloader, checker, extractor, publisher)

	got, err := bootstrapper.Ensure(t.Context(), testOperationID, testMirrorPolicy(t))
	if err != nil {
		t.Fatalf("Ensure() error = %v", err)
	}
	want, err := layout.UVExecutable(artifact.Version)
	if err != nil {
		t.Fatalf("UVExecutable() error = %v", err)
	}
	if got != want {
		t.Fatalf("Ensure() path = %q, want %q", got, want)
	}
	if !publisher.result.MutationApplied {
		t.Fatal("publisher did not report the atomic mutation")
	}
	if publisher.request.Version != artifact.Version ||
		publisher.request.OperationID != testOperationID ||
		publisher.request.Destination != filepath.Dir(want) {
		t.Fatalf("publish request = %#v, want versioned destination", publisher.request)
	}
	if publisher.request.ExpectedSourceIdentity == nil {
		t.Fatal("publish request source identity = nil, want staging lease token")
	}
	if extractor.calls != 1 || checker.calls != 1 {
		t.Fatalf("extractor/checker calls = %d/%d, want 1/1", extractor.calls, checker.calls)
	}
}

// TestBootstrap_PublishedDownloadFailureIsTreatedAsSuccess 锁定 M-3 的修复。
//
// 真实下载器在「校验通过、成品已 rename 到最终位置」之后失败时，会同时返回
// 已填充的 DownloadResult 和 Published=true 的 DownloadFailure。修复前轮换回调
// 只看 downloadErr == nil，于是把这种失败当成源不可用并切换到下一个镜像；
// 下一个镜像的下载会撞上 ErrDestinationExists（成品已经在那里了），
// 一路耗尽后以 MIRROR_EXHAUSTED 收场——而磁盘上正躺着一个字节精确、
// 校验通过的归档。断言 downloader.calls == 1 就是在证明没有发生这次轮换。
func TestBootstrap_PublishedDownloadFailureIsTreatedAsSuccess(t *testing.T) {
	layout := newUVTestLayout(t)
	archiveBytes := makeUVArchive(t)
	artifact := testArtifact(string(archiveBytes))
	downloader := &fakeDownloader{
		payload: archiveBytes,
		failAfterWrite: &mirror.DownloadFailure{
			Kind:      mirror.FailureFilesystem,
			Published: true,
			Err:       errors.New("fake post-publish tail failure"),
		},
	}
	extractor := &fakeExtractor{}
	publisher := &fakePublisher{}
	bootstrapper := newTestBootstrapper(t, layout, artifact, downloader, &fakeVersionChecker{}, extractor, publisher)

	got, err := bootstrapper.Ensure(t.Context(), testOperationID, testMirrorPolicy(t))
	if err != nil {
		t.Fatalf("Ensure() error = %v, want published artifact to be accepted", err)
	}
	want, err := layout.UVExecutable(artifact.Version)
	if err != nil {
		t.Fatalf("UVExecutable() error = %v", err)
	}
	if got != want {
		t.Fatalf("Ensure() path = %q, want %q", got, want)
	}
	if downloader.calls != 1 {
		t.Fatalf("downloads = %d, want 1 (published artifact must not trigger rotation)", downloader.calls)
	}
	if extractor.calls != 1 {
		t.Fatalf("extractor calls = %d, want 1 (published archive must still be extracted)", extractor.calls)
	}
	if !publisher.result.MutationApplied {
		t.Fatal("publisher did not report the atomic mutation")
	}
}

func TestBootstrap_PostPublishVersionFailureIsCommitted(t *testing.T) {
	layout := newUVTestLayout(t)
	archiveBytes := makeUVArchive(t)
	artifact := testArtifact(string(archiveBytes))
	checker := &fakeVersionChecker{err: newError(
		protocol.CodeUVVersionMismatch,
		protocol.StageUVVerify,
		"uv 版本校验失败",
		map[string]any{"expectedVersion": artifact.Version},
		errors.New("fake post-publish mismatch"),
	)}
	bootstrapper := newTestBootstrapper(
		t,
		layout,
		artifact,
		&fakeDownloader{payload: archiveBytes},
		checker,
		&fakeExtractor{},
		&fakePublisher{},
	)

	_, err := bootstrapper.Ensure(t.Context(), testOperationID, testMirrorPolicy(t))
	var operationErr *Error
	if !errors.As(err, &operationErr) {
		t.Fatalf("Ensure() error = %T %v, want uv Error", err, err)
	}
	if !operationErr.Committed() {
		t.Fatalf("Ensure() committed = false, want true")
	}
	if operationErr.Details()["committed"] != true {
		t.Fatalf("Ensure() details = %#v, want committed=true", operationErr.Details())
	}
}

func TestBootstrap_VersionSpoofIsRejected(t *testing.T) {
	layout := newUVTestLayout(t)
	artifact := testArtifact("archive")
	executable, err := layout.UVExecutable(artifact.Version)
	if err != nil {
		t.Fatalf("UVExecutable() error = %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(executable), 0o700); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	if err := os.WriteFile(executable, []byte("spoof"), 0o700); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	checker := &fakeVersionChecker{err: newError(
		protocol.CodeUVVersionMismatch,
		protocol.StageUVVerify,
		"uv 版本校验失败",
		map[string]any{},
		errors.New("spoofed version"),
	)}
	bootstrapper := newTestBootstrapper(t, layout, artifact, &fakeDownloader{err: errors.New("stop")}, checker, nil, nil)

	_, err = bootstrapper.Ensure(t.Context(), testOperationID, testMirrorPolicy(t))
	var operationErr *Error
	if !errors.As(err, &operationErr) {
		t.Fatalf("Ensure() error = %T %v, want structured error", err, err)
	}
	if checker.calls != 1 {
		t.Fatalf("version checks = %d, want 1", checker.calls)
	}
}

func TestBootstrap_OfficialZipLayoutPublishesOnlyUV(t *testing.T) {
	layout := newUVTestLayout(t)
	archiveBytes := makeUVArchive(t)
	artifact := testArtifact(string(archiveBytes))
	downloader := &fakeDownloader{payload: archiveBytes}
	publisher := &fakePublisher{}
	bootstrapper := newTestBootstrapper(t, layout, artifact, downloader, &fakeVersionChecker{}, zipExtractor{}, publisher)

	if _, err := bootstrapper.Ensure(t.Context(), testOperationID, testMirrorPolicy(t)); err != nil {
		t.Fatalf("Ensure() error = %v", err)
	}
	uvPath := filepath.Join(publisher.request.Source, "uv.exe")
	contents, err := os.ReadFile(uvPath)
	if err != nil {
		t.Fatalf("ReadFile(%q) error = %v", uvPath, err)
	}
	if string(contents) != "fake uv" {
		t.Fatalf("extracted uv.exe = %q, want fixture content", contents)
	}
	entries, err := os.ReadDir(publisher.request.Source)
	if err != nil {
		t.Fatalf("ReadDir(%q) error = %v", publisher.request.Source, err)
	}
	if len(entries) != 1 || entries[0].Name() != "uv.exe" {
		t.Fatalf("published entries = %v, want only uv.exe", entries)
	}
}

func TestZipExtractor_RejectsUnsafeEntries(t *testing.T) {
	archivePath := filepath.Join(t.TempDir(), "uv.zip")
	file, err := os.Create(archivePath)
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	writer := zip.NewWriter(file)
	entry, err := writer.Create("../uv.exe")
	if err != nil {
		t.Fatalf("Create zip entry: %v", err)
	}
	if _, err := entry.Write([]byte("unsafe")); err != nil {
		t.Fatalf("Write zip entry: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close zip writer: %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("close archive: %v", err)
	}

	err = (zipExtractor{}).Extract(t.Context(), archivePath, t.TempDir())
	if err == nil {
		t.Fatal("Extract() error = nil, want unsafe path rejection")
	}
}

func TestZipExtractor_RejectsUnknownOfficialRootEntry(t *testing.T) {
	archivePath := filepath.Join(t.TempDir(), "uv.zip")
	file, err := os.Create(archivePath)
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	writer := zip.NewWriter(file)
	for _, name := range []string{"uv.exe", "uv-notes.txt"} {
		entry, createErr := writer.Create(name)
		if createErr != nil {
			t.Fatalf("Create(%q) error = %v", name, createErr)
		}
		if _, writeErr := io.WriteString(entry, name); writeErr != nil {
			t.Fatalf("Write(%q) error = %v", name, writeErr)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close zip writer: %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("close archive: %v", err)
	}

	err = (zipExtractor{}).Extract(t.Context(), archivePath, t.TempDir())
	if err == nil {
		t.Fatal("Extract() error = nil, want unknown entry rejection")
	}
}

const testOperationID = "01J00000000000000000000000"

func newUVTestLayout(t *testing.T) *config.Layout {
	t.Helper()
	root := t.TempDir()
	layout, err := config.NewLayout(root, root)
	if err != nil {
		t.Fatalf("NewLayout() error = %v", err)
	}
	return layout
}

func testArtifact(payload string) Artifact {
	digest := sha256.Sum256([]byte(payload))
	return Artifact{
		Version: "0.0.1",
		Kind:    mirror.KindUV,
		Name:    "uv-test.zip",
		SHA256:  hex.EncodeToString(digest[:]),
	}
}

func testMirrorPolicy(t *testing.T) mirror.Policy {
	t.Helper()
	policy, err := mirror.NewPolicy(mirror.PolicySpec{
		Preferred: map[mirror.Kind]string{},
	})
	if err != nil {
		t.Fatalf("NewPolicy() error = %v", err)
	}
	return policy
}

func newTestBootstrapper(
	t *testing.T,
	layout *config.Layout,
	artifact Artifact,
	downloader *fakeDownloader,
	checker *fakeVersionChecker,
	extractor ArchiveExtractor,
	publisher Publisher,
) *Bootstrapper {
	t.Helper()
	options := []BootstrapOption{
		WithArtifact(artifact),
		WithDownloader(func() *fakeDownloader {
			downloader.path = mustDownloadPath(t, layout, artifact.Name)
			return downloader
		}()),
		WithVersionChecker(checker),
		WithBootstrapRotator(fakeRotationRunner{}),
	}
	if extractor != nil {
		options = append(options, WithArchiveExtractor(extractor))
	}
	if publisher != nil {
		options = append(options, WithPublisher(publisher))
	}
	bootstrapper, err := NewBootstrapper(layout, options...)
	if err != nil {
		t.Fatalf("NewBootstrapper() error = %v", err)
	}
	return bootstrapper
}

type fakeDownloader struct {
	payload  []byte
	err      error
	progress []mirror.DownloadProgress
	// failAfterWrite 在制品已经写到最终位置之后才返回，用来复现真实下载器的
	// Published 失败：downloader.go 在 PublishNoReplace 之后失败时同时返回
	// 已填充的 DownloadResult 和 Published=true 的失败，此处必须保持一致。
	failAfterWrite error
	// wrapProgressFailure 为真时按真实下载器的方式把进度回调错误包成
	// Kind=FailureProgress 的 DownloadFailure，而不是原样返回。
	wrapProgressFailure bool
	calls               int
	request             mirror.DownloadRequest
	path                string
}

func (f *fakeDownloader) Download(
	ctx context.Context,
	request mirror.DownloadRequest,
) (mirror.DownloadResult, error) {
	f.calls++
	f.request = request
	if f.err != nil {
		return mirror.DownloadResult{}, f.err
	}
	if err := ctx.Err(); err != nil {
		return mirror.DownloadResult{}, err
	}
	if f.path == "" {
		return mirror.DownloadResult{}, errors.New("test downloader path is empty")
	}
	for _, progress := range f.progress {
		if request.Progress == nil {
			return mirror.DownloadResult{}, errors.New("test downloader progress callback is nil")
		}
		if err := request.Progress(progress); err != nil {
			if f.wrapProgressFailure {
				return mirror.DownloadResult{}, &mirror.DownloadFailure{Kind: mirror.FailureProgress, Err: err}
			}
			return mirror.DownloadResult{}, err
		}
	}
	if err := os.MkdirAll(filepath.Dir(f.path), 0o700); err != nil {
		return mirror.DownloadResult{}, err
	}
	if err := os.WriteFile(f.path, f.payload, 0o600); err != nil {
		return mirror.DownloadResult{}, err
	}
	if f.failAfterWrite != nil {
		return mirror.DownloadResult{Path: f.path}, f.failAfterWrite
	}
	return mirror.DownloadResult{Path: f.path}, nil
}

func mustDownloadPath(t *testing.T, layout *config.Layout, name string) string {
	t.Helper()
	path, err := layout.DownloadFile(name)
	if err != nil {
		t.Fatalf("DownloadFile() error = %v", err)
	}
	return path
}

type fakeVersionChecker struct {
	calls int
	err   error
}

func (f *fakeVersionChecker) Check(context.Context, string, string, LineFunc) error {
	f.calls++
	return f.err
}

type fakeExtractor struct{ calls int }

func (f *fakeExtractor) Extract(
	ctx context.Context,
	_, stagingDir string,
) error {
	f.calls++
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.MkdirAll(stagingDir, 0o700); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(stagingDir, "uv.exe"), []byte("uv"), 0o700)
}

type fakePublisher struct {
	request PublishRequest
	result  PublishResult
}

func (f *fakePublisher) Publish(_ context.Context, request PublishRequest) (PublishResult, error) {
	f.request = request
	if err := os.MkdirAll(request.Destination, 0o700); err != nil {
		return PublishResult{}, err
	}
	if err := os.WriteFile(filepath.Join(request.Destination, "uv.exe"), []byte("fake uv"), 0o700); err != nil {
		return PublishResult{}, err
	}
	f.result = PublishResult{MutationApplied: true}
	return f.result, nil
}

type fakeRotationRunner struct{}

func (fakeRotationRunner) Run(
	ctx context.Context,
	plan mirror.Plan,
	target mirror.Target,
	attempt mirror.AttemptFunc,
) (mirror.RotationResult, error) {
	sources := plan.Sources()
	if len(sources) == 0 {
		return mirror.RotationResult{}, errors.New("test rotation plan has no source")
	}
	value := attempt(ctx, mirror.Attempt{
		Source:    sources[0],
		Target:    target,
		SourceTry: 1,
		GlobalTry: 1,
	})
	if value.Kind != mirror.OutcomeSucceeded {
		return mirror.RotationResult{}, value.Err
	}
	return mirror.RotationResult{
		Source: sources[0],
		Reports: []mirror.AttemptReport{{
			Kind:       mirror.KindUV,
			SourceKey:  sources[0].Key(),
			SourceTry:  1,
			GlobalTry:  1,
			Target:     target,
			TargetHash: target.Fingerprint(),
			Outcome:    mirror.OutcomeSucceeded,
		}},
	}, nil
}

func makeUVArchive(t *testing.T) []byte {
	t.Helper()
	var buffer bytes.Buffer
	writer := zip.NewWriter(&buffer)
	entries := []struct {
		name    string
		content string
	}{
		{name: "uv.exe", content: "fake uv"},
		{name: "uvw.exe", content: "fake uvw"},
		{name: "uvx.exe", content: "fake uvx"},
	}
	for _, fixture := range entries {
		entry, err := writer.Create(fixture.name)
		if err != nil {
			t.Fatalf("zip Create(%q) error = %v", fixture.name, err)
		}
		if _, err := io.WriteString(entry, fixture.content); err != nil {
			t.Fatalf("zip Write(%q) error = %v", fixture.name, err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("zip Close() error = %v", err)
	}
	return buffer.Bytes()
}

func TestBootstrap_OfflineBundle(t *testing.T) {
	for _, tc := range []struct {
		name           string
		ready, corrupt bool
		downloads      int
	}{
		{"offline hit", true, false, 0},
		{"incomplete", false, false, 1},
		{"corrupt", true, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			layout := newUVTestLayout(t)
			payload := makeUVArchive(t)
			spec := testArtifact(string(payload))
			root := filepath.Join(layout.RuntimeDir(), "bootstrap-cache")
			path := filepath.Join(root, "uv", spec.Name)
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			if tc.ready {
				if err := os.WriteFile(filepath.Join(root, ".ready"), nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			body := payload
			if tc.corrupt {
				body = []byte("broken")
			}
			if err := os.WriteFile(path, body, 0600); err != nil {
				t.Fatal(err)
			}
			downloader := &fakeDownloader{payload: payload}
			publisher := &fakePublisher{}
			service := newTestBootstrapper(t, layout, spec, downloader, &fakeVersionChecker{}, &fakeExtractor{}, publisher)
			_, err := service.Ensure(t.Context(), testOperationID, testMirrorPolicy(t))
			if err != nil || downloader.calls != tc.downloads || !publisher.result.MutationApplied {
				t.Fatalf("downloaded %d times, want %d, published=%v, err=%v", downloader.calls, tc.downloads, publisher.result.MutationApplied, err)
			}
			if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, body) {
				t.Fatalf("modified bootstrap archive: %v", err)
			}
		})
	}
}

func TestBootstrap_OfflineBundleRejectsUntrustedWheel(t *testing.T) {
	dir := t.TempDir()
	filename := "demo-1-py3-none-any.whl"
	source := "https://files.pythonhosted.org/packages/" + filename
	payload := []byte("locked")
	digest := sha256.Sum256(payload)
	path := filepath.Join(dir, filename)
	if err := os.WriteFile(path, payload, 0600); err != nil {
		t.Fatal(err)
	}
	plan := validatedCandidatePlan{
		lockBytes:    []byte("url = \"" + source + "\""),
		lockedWheels: []LockedWheelRecord{{ArtifactKind: "wheel", Filename: filename, SHA256: hex.EncodeToString(digest[:]), URL: source, Size: int64(len(payload))}},
	}
	if got := string(useBundledWheels(t.Context(), dir, plan)); got != "url = \""+bundleURL(path)+"\"" {
		t.Fatalf("unexpected installation copy: %q", got)
	}
	plan.lockedWheels[0].Size++
	if got := useBundledWheels(t.Context(), dir, plan); !bytes.Equal(got, plan.lockBytes) {
		t.Fatalf("used a wheel of incorrect size: %q", got)
	}
	plan.lockedWheels[0].Size--
	if err := os.WriteFile(path, []byte("broken"), 0600); err != nil {
		t.Fatal(err)
	}
	if got := useBundledWheels(t.Context(), dir, plan); !bytes.Equal(got, plan.lockBytes) {
		t.Fatalf("used a wheel of incorrect hash: %q", got)
	}
}
