package uv

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/mirror"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/relay"
)

// TestDependencies_VerifiesInstalledPackages 锁定增补 2 C17 第 2 条：安装后只核对这次装进来的包，
// 上次没核对完时核对整个环境；坏包在线按包重装，离线报错；没核对完之前不算已同步。
func TestDependencies_VerifiesInstalledPackages(t *testing.T) {
	rejected := fakeRunnerResponse{result: UVResult{ExitCode: 2}, err: errors.New("uv sync failed")}
	const reinstall, refresh = "--reinstall-package demo", "--refresh"
	for _, test := range []struct {
		name string
		// existing 是同步前已在环境里的包，installs 是每次 uv sync 装进来的包；值为 true 表示文件与 RECORD 不符。
		existing map[string]bool
		installs []map[string]bool
		pending  bool
		offline  bool
		// responses 从第一次 uv sync 算起。
		responses []fakeRunnerResponse
		failures  []relay.FileFailure
		wantRetry string
		wantKind  string
		wantCode  protocol.Code
		wantLog   string
	}{
		{name: "fresh and intact", installs: []map[string]bool{{"demo": false}}},
		{name: "fresh and damaged", installs: []map[string]bool{{"demo": true, "other": false}, {"demo": false}}, wantRetry: reinstall, wantLog: "demo.py"},
		{name: "still damaged after reinstall", installs: []map[string]bool{{"demo": true}, {"demo": true}}, wantRetry: reinstall, wantLog: "demo.py"},
		{name: "damaged package added to existing environment", existing: map[string]bool{"other": false},
			installs: []map[string]bool{{"demo": true}, {"demo": false}}, wantRetry: reinstall, wantLog: "demo.py"},
		{name: "unchanged packages are not checked", existing: map[string]bool{"demo": true}},
		{name: "unfinished verification covers every package", existing: map[string]bool{"demo": true}, pending: true,
			installs: []map[string]bool{{}, {"demo": false}}, wantRetry: reinstall, wantLog: "demo.py"},
		{name: "uv rejects the cached package", existing: map[string]bool{"other": false},
			installs: []map[string]bool{{}, {"demo": false}}, responses: []fakeRunnerResponse{rejected, {}}, wantRetry: refresh},
		{name: "file in use is not a cache problem", existing: map[string]bool{"other": false},
			responses: []fakeRunnerResponse{{result: UVResult{ExitCode: 2, Stderr: "error: failed to remove file `demo.pyd`: The process cannot access the file because it is being used by another process. (os error 32)"}, err: errors.New("uv sync failed")}},
			wantCode:  protocol.CodeDependencySyncFailed, wantKind: "dependency_sync_nonzero"},
		{name: "network failure is not retried", responses: []fakeRunnerResponse{rejected},
			failures: []relay.FileFailure{{Item: "demo", DiagnosticOnly: true}}, wantCode: protocol.CodeDependencySyncFailed, wantKind: "dependency_sync_nonzero"},
		{name: "offline and intact", offline: true, installs: []map[string]bool{{"demo": false}}},
		{name: "offline and damaged", offline: true, installs: []map[string]bool{{"demo": true}},
			wantCode: protocol.CodeNetworkUnavailable, wantKind: "offline_cache_damaged", wantLog: "demo.py"},
		{name: "offline and rejected", offline: true, installs: []map[string]bool{{"demo": false}}, responses: []fakeRunnerResponse{rejected},
			wantCode: protocol.CodeNetworkUnavailable, wantKind: "offline_cache_miss"},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newRelayFixture(t, &fakeRelayFactory{session: &fakeRelaySession{
				baseURL: "http://127.0.0.1:39170", summary: relay.Summary{Failures: test.failures},
			}})
			for name, damaged := range test.existing {
				installTestDistribution(t, fixture.layout.VenvDir(), name, damaged)
			}
			mark := fixture.layout.DependencyCheckFile()
			if test.pending {
				if err := errors.Join(os.MkdirAll(filepath.Dir(mark), 0o700), os.WriteFile(mark, []byte("previous"), 0o600)); err != nil {
					t.Fatal(err)
				}
			}
			if len(test.responses) > 0 {
				fixture.runner.responses = append([]fakeRunnerResponse{{}}, test.responses...)
			}
			var syncs []string
			fixture.runner.onRun = func(args []string, _ RunOptions) {
				if args[0] != "sync" || slices.Contains(args, "--check") {
					return
				}
				if _, err := os.Stat(mark); err != nil {
					t.Errorf("uv sync started without the verification mark: %v", err)
				}
				if len(syncs) < len(test.installs) {
					for name, damaged := range test.installs[len(syncs)] {
						installTestDistribution(t, fixture.layout.VenvDir(), name, damaged)
					}
				}
				syncs = append(syncs, strings.Join(args, " "))
			}
			var logged []string
			request := fixture.request(t, mirror.PolicySpec{Offline: test.offline})
			request.RelayLog = func(_, _ string, fields map[string]any) {
				if files, ok := fields["damagedFiles"].([]string); ok {
					logged = files
				}
			}

			_, err := fixture.service.Sync(t.Context(), request)

			var failure *Error
			if test.wantCode == "" && err != nil {
				t.Fatalf("Sync() error = %v", err)
			}
			if test.wantCode != "" && (!errors.As(err, &failure) || failure.Code() != test.wantCode || failure.Details()["failureKind"] != test.wantKind) {
				t.Fatalf("Sync() error = %v, want %s with %s", err, test.wantCode, test.wantKind)
			}
			wantSyncs := 1
			if test.wantRetry != "" {
				wantSyncs = 2
			}
			if len(syncs) != wantSyncs || strings.Contains(syncs[0], "--re") || !strings.HasSuffix(syncs[len(syncs)-1], test.wantRetry) {
				t.Fatalf("sync calls = %q, want retry with %q", syncs, test.wantRetry)
			}
			if len(logged) > 1 || strings.Contains(strings.Join(logged, ""), "demo.py") != (test.wantLog != "") {
				t.Errorf("logged damaged files = %q, want %q", logged, test.wantLog)
			}
			check, err := fixture.service.Check(t.Context(), request)
			if err != nil || check.Synchronized != (test.wantCode == "") {
				t.Errorf("Check() = %+v, %v, want synchronized = %v", check, err, test.wantCode == "")
			}
			fixture.assertNoStagingLeftovers(t)
		})
	}
}

// TestDependencies_CancelledVerificationIsNotSynchronized 锁定核对途中取消或读不了环境时不能当成没有损坏。
func TestDependencies_CancelledVerificationIsNotSynchronized(t *testing.T) {
	t.Run("cancelled", func(t *testing.T) {
		fixture := newRelayFixture(t, &fakeRelayFactory{session: &fakeRelaySession{baseURL: "http://127.0.0.1:39170"}})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		fixture.runner.onRun = func(args []string, _ RunOptions) {
			if args[0] == "sync" && !slices.Contains(args, "--check") {
				installTestDistribution(t, fixture.layout.VenvDir(), "demo", true)
				cancel()
			}
		}
		request := fixture.request(t, mirror.PolicySpec{})
		if _, err := fixture.service.Sync(ctx, request); !errors.Is(err, context.Canceled) {
			t.Fatalf("Sync() error = %v, want cancellation", err)
		}
		if check, err := fixture.service.Check(t.Context(), request); err != nil || check.Synchronized {
			t.Fatalf("Check() = %+v, %v, want unsynchronized", check, err)
		}
	})
	t.Run("unreadable", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Windows 把目标是普通文件的读目录报成路径不存在")
		}
		fixture := newRelayFixture(t, &fakeRelayFactory{session: &fakeRelaySession{baseURL: "http://127.0.0.1:39170"}})
		// site-packages 是普通文件：不是「环境不存在」，不能按空环境继续。
		sitePackages := sitePackagesDir(fixture.layout.VenvDir(), PythonVersion{Major: 3, Minor: 12})
		if err := errors.Join(os.MkdirAll(filepath.Dir(sitePackages), 0o700), os.WriteFile(sitePackages, nil, 0o600)); err != nil {
			t.Fatal(err)
		}
		var failure *Error
		_, err := fixture.service.Sync(t.Context(), fixture.request(t, mirror.PolicySpec{}))
		if !errors.As(err, &failure) || failure.Details()["failureKind"] != "environment_unreadable" {
			t.Fatalf("Sync() error = %v, want environment_unreadable", err)
		}
	})
}

// TestDependencies_ReinstallArguments 锁定按包重装的参数：经中继靠刷新即可，直连镜像时要绕开缓存。
func TestDependencies_ReinstallArguments(t *testing.T) {
	request := DependenciesRequest{PythonVersion: "3.12.10", reinstall: []string{"demo", "other"}}
	want := []string{"--reinstall-package", "demo", "--reinstall-package", "other"}
	for index, extra := range map[string][]string{
		"http://127.0.0.1:39170/simple":          nil,
		"https://mirrors.aliyun.com/pypi/simple": {"--no-cache"},
		"":                                       {"--no-cache"},
	} {
		base := DependenciesRequest{PythonVersion: "3.12.10"}.syncArguments("repo", index)
		if got := request.syncArguments("repo", index)[len(base):]; !reflect.DeepEqual(got, append(slices.Clone(want), extra...)) {
			t.Errorf("reinstall arguments for %q = %q", index, got)
		}
	}
}

// installTestDistribution 像 uv 一样整体替换一个发行包；damaged 时文件内容与 RECORD 不符。
func installTestDistribution(t *testing.T, venv, name string, damaged bool) {
	t.Helper()
	const content = "value = 1\n"
	digest := sha256.Sum256([]byte(content))
	source := content
	if damaged {
		source = "broken"
	}
	sitePackages := sitePackagesDir(venv, PythonVersion{Major: 3, Minor: 12})
	distInfo := name + "-1.0.dist-info"
	if err := errors.Join(os.RemoveAll(filepath.Join(sitePackages, distInfo)), os.MkdirAll(filepath.Join(sitePackages, distInfo), 0o700)); err != nil {
		t.Fatal(err)
	}
	for path, text := range map[string]string{
		name + ".py":           source,
		distInfo + "/METADATA": "Metadata-Version: 2.1\nName: " + name + "\nVersion: 1.0\n",
		distInfo + "/RECORD": fmt.Sprintf("%s.py,sha256=%s,%d\n%s/RECORD,,\n",
			name, base64.RawURLEncoding.EncodeToString(digest[:]), len(content), distInfo),
	} {
		if err := os.WriteFile(filepath.Join(sitePackages, filepath.FromSlash(path)), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}
