package uv

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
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
		// wantLogs 是写下的坏文件诊断条数：发现一次，重装后仍不符再一次。
		wantLogs int
	}{
		{name: "fresh and intact", installs: []map[string]bool{{"demo": false}}},
		{name: "fresh and damaged", installs: []map[string]bool{{"demo": true, "other": false}, {"demo": false}}, wantRetry: reinstall, wantLogs: 1},
		{name: "still damaged after reinstall", installs: []map[string]bool{{"demo": true}, {"demo": true}}, wantRetry: reinstall, wantLogs: 2},
		{name: "damaged package added to existing environment", existing: map[string]bool{"other": false},
			installs: []map[string]bool{{"demo": true}, {"demo": false}}, wantRetry: reinstall, wantLogs: 1},
		{name: "unchanged packages are not checked", existing: map[string]bool{"demo": true}},
		{name: "unfinished verification covers every package", existing: map[string]bool{"demo": true}, pending: true,
			installs: []map[string]bool{{}, {"demo": false}}, wantRetry: reinstall, wantLogs: 1},
		{name: "uv rejects the cached package", existing: map[string]bool{"other": false},
			installs: []map[string]bool{{}, {"demo": false}}, responses: []fakeRunnerResponse{rejected, {}}, wantRetry: refresh},
		{name: "still failing after refresh", existing: map[string]bool{"other": false}, responses: []fakeRunnerResponse{rejected, rejected},
			wantRetry: refresh, wantCode: protocol.CodeDependencySyncFailed, wantKind: "dependency_sync_nonzero"},
		{name: "network failure is not retried", responses: []fakeRunnerResponse{rejected},
			failures: []relay.FileFailure{{Item: "demo", DiagnosticOnly: true}}, wantCode: protocol.CodeDependencySyncFailed, wantKind: "dependency_sync_nonzero"},
		{name: "offline and intact", offline: true, installs: []map[string]bool{{"demo": false}}},
		{name: "offline and damaged", offline: true, installs: []map[string]bool{{"demo": true}},
			wantCode: protocol.CodeNetworkUnavailable, wantKind: "offline_cache_damaged", wantLogs: 1},
		{name: "offline and rejected", offline: true, installs: []map[string]bool{{"demo": false}}, responses: []fakeRunnerResponse{rejected},
			wantCode: protocol.CodeNetworkUnavailable, wantKind: "offline_cache_miss"},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newRelayFixture(t, &fakeRelayFactory{session: &fakeRelaySession{
				baseURL: "http://127.0.0.1:39170", summary: relay.Summary{Files: 1, Bytes: 10, BySource: map[string]int64{"aliyun": 10}, Failures: test.failures},
			}})
			for name, damaged := range test.existing {
				installTestDistribution(t, fixture.layout.VenvDir(), name, damaged)
			}
			mark, request := fixture.layout.DependencyCheckFile(), fixture.request(t, mirror.PolicySpec{Offline: test.offline})
			if test.pending {
				current, err := inspectEnvironment(request)
				if err != nil {
					t.Fatal(err)
				}
				writeInstallMarkFile(t, mark, current)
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
			request.RelayLog = func(_, message string, fields map[string]any) {
				if files, ok := fields["damagedFiles"].([]string); ok {
					logged = append(logged, message+": "+strings.Join(files, " "))
				}
			}

			result, err := fixture.service.Sync(t.Context(), request)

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
			if len(logged) != test.wantLogs || strings.Count(strings.Join(logged, "\n"), "demo.py") != test.wantLogs {
				t.Errorf("logged damaged files = %q, want %d entries naming demo.py", logged, test.wantLogs)
			}
			if err == nil && !test.offline {
				// 重装另起一个中继会话，两次下载都要计入；刷新重试仍在同一会话内。
				wantBytes := int64(10)
				if test.wantRetry == reinstall {
					wantBytes = 20
				}
				if result.Relay.Bytes != wantBytes || result.Relay.BySource["aliyun"] != wantBytes {
					t.Errorf("relay summary = %+v, want %d bytes", result.Relay, wantBytes)
				}
			}
			check, err := fixture.service.Check(t.Context(), request)
			if err != nil || check.Synchronized != (test.wantCode == "") {
				t.Errorf("Check() = %+v, %v, want synchronized = %v", check, err, test.wantCode == "")
			}
			fixture.assertNoStagingLeftovers(t)
		})
	}
}

// TestDependencies_RebuildsInterruptedEnvironment 锁定：安装中途停下、动过一半的环境从头重建，不留下旧文件；
// 还没动到的环境沿用；环境删不掉时不继续安装，也不算已同步。
func TestDependencies_RebuildsInterruptedEnvironment(t *testing.T) {
	const old = "old-1.0.dist-info"
	failed := fakeRunnerResponse{result: UVResult{ExitCode: 2}, err: errors.New("uv sync failed")}
	errCheckFailed := errors.New("uv sync --check failed")
	untouched := func(current installMark) installMark { return current }
	firstInstall := func(installMark) installMark { return installMark{} }
	zeroed := func(record string) error { return os.WriteFile(record, make([]byte, 64), 0o600) }
	emptied := func(record string) error { return os.WriteFile(record, nil, 0o600) }
	for _, test := range []struct {
		name string
		// mark 由环境现在的样子给出上次留下的标记，nil 表示上次正常结束。
		mark func(current installMark) installMark
		// garbled 把标记写成读不懂的内容。
		garbled bool
		// leftovers 去掉旧包的 dist-info，只剩认不出归属的模块。
		leftovers bool
		// breakOld 在留下标记之前写坏旧包的 RECORD。
		breakOld func(record string) error
		// checkExit 是 uv sync --check 的退出码：0 表示环境与锁一致，1 表示不一致，其它是检查本身失败。
		checkExit int
		// newRecord 改写首次装入的包的 RECORD。
		newRecord *string
		// relayDown 时逐源轮换。firstFails 让首次安装失败；uninstalls 与 upgrades 分别让失败和成功的那次卸载旧包。
		relayDown, firstFails, uninstalls, upgrades bool
		removeErr                                   error
		// wantErr 是同步应当返回的错误；此时原有环境必须还在。
		wantErr     error
		wantRebuilt bool
		wantSyncs   int
	}{
		{name: "previous sync finished", wantSyncs: 1},
		{name: "environment untouched", mark: untouched, wantSyncs: 1},
		{name: "package replaced", mark: func(current installMark) installMark {
			current.Installed[old] += "0"
			return current
		}, wantRebuilt: true, wantSyncs: 1},
		{name: "package removed", mark: func(current installMark) installMark {
			current.Installed["gone-1.0.dist-info"] = "1"
			return current
		}, wantRebuilt: true, wantSyncs: 1},
		{name: "module written before its dist-info", mark: func(current installMark) installMark {
			current.SitePackages--
			return current
		}, wantRebuilt: true, wantSyncs: 1},
		{name: "first installation interrupted", mark: firstInstall, wantRebuilt: true, wantSyncs: 1},
		{name: "unreadable mark", mark: untouched, garbled: true, wantRebuilt: true, wantSyncs: 1},
		{name: "only leftovers", mark: firstInstall, leftovers: true, wantRebuilt: true, wantSyncs: 1},
		{name: "environment in use", mark: firstInstall, removeErr: errors.New("file is in use")},
		{name: "old RECORD zeroed", breakOld: zeroed, checkExit: 1, wantRebuilt: true, wantSyncs: 1},
		{name: "old RECORD empty", breakOld: emptied, checkExit: 1, wantRebuilt: true, wantSyncs: 1},
		{name: "old RECORD missing", breakOld: os.Remove, checkExit: 1, wantRebuilt: true, wantSyncs: 1},
		{name: "old RECORD zeroed in synchronized environment", breakOld: zeroed, wantSyncs: 1},
		{name: "old RECORD empty in synchronized environment", breakOld: emptied, wantSyncs: 1},
		{name: "old RECORD empty and the check fails", breakOld: emptied, checkExit: 2, wantErr: errCheckFailed},
		{name: "old RECORD empty in untouched environment", breakOld: emptied, checkExit: 1, mark: untouched, wantRebuilt: true, wantSyncs: 1},
		{name: "old RECORD temporarily unreadable", breakOld: func(record string) error {
			return errors.Join(os.Remove(record), os.Mkdir(record, 0o700)) // 读目录会报错，但不是文件不存在。
		}, wantSyncs: 1},
		{name: "retry after partial uninstall", firstFails: true, uninstalls: true, wantRebuilt: true, wantSyncs: 3},
		{name: "retry without uninstall", firstFails: true, upgrades: true, wantSyncs: 2},
		{name: "next mirror after partial uninstall", relayDown: true, firstFails: true, uninstalls: true, wantRebuilt: true, wantSyncs: 3},
		{name: "next mirror without uninstall", relayDown: true, firstFails: true, upgrades: true, wantSyncs: 2},
		{name: "new package with unparsable RECORD", newRecord: new(strings.Repeat("\x00", 64)), wantRebuilt: true, wantSyncs: 2},
		{name: "new package with incomplete RECORD", newRecord: new("demo-1.0.dist-info/INSTALLER,,\n"), wantSyncs: 2},
		{name: "new package with empty RECORD", newRecord: new(""), wantRebuilt: true, wantSyncs: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			factory := &fakeRelayFactory{session: &fakeRelaySession{baseURL: "http://127.0.0.1:39170"}}
			if test.relayDown {
				factory.err = errors.New("relay unavailable")
			}
			fixture := newRelayFixture(t, factory)
			if test.removeErr != nil {
				fixture.service.remover = &fakeTreeRemover{err: test.removeErr}
			}
			venv := fixture.layout.VenvDir()
			sitePackages := sitePackagesDir(venv, PythonVersion{Major: 3, Minor: 12})
			request := fixture.request(t, mirror.PolicySpec{})
			installTestDistribution(t, venv, "old", false)
			if test.breakOld != nil {
				if err := test.breakOld(filepath.Join(sitePackages, old, "RECORD")); err != nil {
					t.Fatal(err)
				}
				if test.checkExit != 0 {
					// 锁检查通过之后才轮到 uv sync --check。
					fixture.runner.responses = []fakeRunnerResponse{{}, {result: UVResult{ExitCode: test.checkExit}, err: errCheckFailed}}
				}
			}
			if test.leftovers {
				if err := os.RemoveAll(filepath.Join(sitePackages, old)); err != nil {
					t.Fatal(err)
				}
			}
			if test.mark != nil {
				current, err := inspectEnvironment(request)
				if err != nil {
					t.Fatal(err)
				}
				writeInstallMarkFile(t, fixture.layout.DependencyCheckFile(), test.mark(current))
			}
			if test.garbled {
				if err := os.WriteFile(fixture.layout.DependencyCheckFile(), make([]byte, 64), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if test.firstFails {
				fixture.runner.responses = []fakeRunnerResponse{{}, failed}
			}
			syncs := 0
			fixture.runner.onRun = func(args []string, _ RunOptions) {
				if args[0] != "sync" || slices.Contains(args, "--check") {
					return
				}
				syncs++
				failing := syncs == 1 && test.firstFails
				if failing && test.uninstalls || !failing && test.upgrades {
					// 只删 dist-info、留下模块：看得出之后有没有重建环境。
					if err := os.RemoveAll(filepath.Join(sitePackages, old)); err != nil {
						t.Error(err)
					}
				}
				if failing {
					return
				}
				installTestDistribution(t, venv, "demo", false)
				if syncs == 1 && test.newRecord != nil {
					if err := os.WriteFile(filepath.Join(sitePackages, "demo-1.0.dist-info", "RECORD"), []byte(*test.newRecord), 0o600); err != nil {
						t.Error(err)
					}
				}
			}

			_, err := fixture.service.Sync(t.Context(), request)

			if want := cmp.Or(test.removeErr, test.wantErr); !errors.Is(err, want) {
				t.Fatalf("Sync() error = %v, want %v", err, want)
			}
			if syncs != test.wantSyncs {
				t.Errorf("uv sync calls = %d, want %d", syncs, test.wantSyncs)
			}
			if _, err := os.Stat(filepath.Join(sitePackages, "old.py")); errors.Is(err, os.ErrNotExist) != test.wantRebuilt {
				t.Errorf("old module Stat() error = %v, want rebuilt = %v", err, test.wantRebuilt)
			}
			if check, err := fixture.service.Check(t.Context(), request); err != nil || check.Synchronized != (test.removeErr == nil) {
				t.Errorf("Check() = %+v, %v, want synchronized = %v", check, err, test.removeErr == nil)
			}
		})
	}
}

// TestDependencies_FailedRebuildIsResumed 锁定：删除受管环境失败后，下一次同步继续删完再装，不沿用剩下的部分。
func TestDependencies_FailedRebuildIsResumed(t *testing.T) {
	fixture := newRelayFixture(t, &fakeRelayFactory{session: &fakeRelaySession{baseURL: "http://127.0.0.1:39170"}})
	installTestDistribution(t, fixture.layout.VenvDir(), "old", false)
	request := fixture.request(t, mirror.PolicySpec{})
	inUse := errors.New("file is in use")
	fixture.service.remover = &fakeTreeRemover{err: inUse}
	if _, err := fixture.service.Rebuild(t.Context(), request); !errors.Is(err, inUse) {
		t.Fatalf("Rebuild() error = %v, want %v", err, inUse)
	}
	if check, err := fixture.service.Check(t.Context(), request); err != nil || check.Synchronized {
		t.Errorf("Check() = %+v, %v, want unsynchronized", check, err)
	}
	fixture.service.remover = managedTreeRemover{layout: fixture.layout}
	if _, err := fixture.service.Sync(t.Context(), request); err != nil {
		t.Fatalf("Sync() error = %v", err)
	}
	if _, err := os.Stat(fixture.layout.VenvDir()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("old environment Stat() error = %v, want not exist", err)
	}
}

func writeInstallMarkFile(t *testing.T, path string, mark installMark) {
	t.Helper()
	payload, err := json.Marshal(mark)
	if err := errors.Join(err, os.MkdirAll(filepath.Dir(path), 0o700), os.WriteFile(path, payload, 0o600)); err != nil {
		t.Fatal(err)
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
	distInfo := name + "-1.0.dist-info"
	files := map[string]string{
		name + ".py":           "value = 1\n",
		distInfo + "/METADATA": "Metadata-Version: 2.1\nName: " + name + "\nVersion: 1.0\n",
	}
	record := distInfo + "/RECORD,,\n"
	for path, text := range files {
		digest := sha256.Sum256([]byte(text))
		record += fmt.Sprintf("%s,sha256=%s,%d\n", path, base64.RawURLEncoding.EncodeToString(digest[:]), len(text))
	}
	files[distInfo+"/RECORD"] = record
	if damaged {
		files[name+".py"] = "broken"
	}
	sitePackages := sitePackagesDir(venv, PythonVersion{Major: 3, Minor: 12})
	if err := errors.Join(os.RemoveAll(filepath.Join(sitePackages, distInfo)), os.MkdirAll(filepath.Join(sitePackages, distInfo), 0o700)); err != nil {
		t.Fatal(err)
	}
	for path, text := range files {
		if err := os.WriteFile(filepath.Join(sitePackages, filepath.FromSlash(path)), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}
