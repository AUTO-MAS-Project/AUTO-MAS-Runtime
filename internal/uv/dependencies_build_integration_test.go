package uv

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/mirror"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/relay"
)

// TestDependencies_BuildDependenciesIntegration 是显式启用的真实 uv / Python 构建测试。
// 工具由调用者预先准备，测试本身只访问本地 TLS 镜像，禁止自动下载解释器。
func TestDependencies_BuildDependenciesIntegration(t *testing.T) {
	uvExe, pythonDir := os.Getenv("AUTO_MAS_TEST_UV_EXE"), os.Getenv("AUTO_MAS_TEST_PYTHON_DIR")
	if uvExe == "" || pythonDir == "" {
		t.Skip("set AUTO_MAS_TEST_UV_EXE and AUTO_MAS_TEST_PYTHON_DIR to enable real build integration")
	}
	for _, test := range []struct {
		name  string
		relay bool
	}{
		{name: "relay", relay: true},
		{name: "relay start failure rotates mirrors"},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newMirrorSyncFixture(t)
			files := buildDependencyArtifacts(t)
			var backendIndexes, helperIndexes, backendArtifacts, helperArtifacts, lockedArtifacts, rejected atomic.Int32
			var indexOutage, artifactOutage atomic.Bool
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				rejected.Add(1)
				http.Error(w, "external access blocked", http.StatusForbidden)
			}))
			t.Cleanup(proxy.Close)
			t.Setenv("HTTP_PROXY", proxy.URL)
			t.Setenv("HTTPS_PROXY", proxy.URL)
			t.Setenv("ALL_PROXY", proxy.URL)
			t.Setenv("NO_PROXY", "")
			t.Setenv("UV_DEFAULT_INDEX", "https://untrusted.invalid/simple")
			var server *httptest.Server
			server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				parts := strings.SplitN(strings.TrimPrefix(r.URL.Path, "/"), "/", 3)
				if len(parts) != 3 {
					http.NotFound(w, r)
					return
				}
				if parts[1] == "simple" {
					if parts[0] == "first" || indexOutage.Load() {
						http.Error(w, "build dependency index unavailable", http.StatusNotFound)
						return
					}
					name := strings.TrimSuffix(parts[2], "/")
					switch name {
					case "runtime-test-backend":
						backendIndexes.Add(1)
					case "runtime-test-wheel":
						helperIndexes.Add(1)
					default:
						http.NotFound(w, r)
						return
					}
					filename := strings.ReplaceAll(name, "-", "_") + "-1.0-py3-none-any.whl"
					page := fmt.Sprintf(`<a href="%s/%s/packages/%s#sha256=%x">%s</a>`,
						server.URL, parts[0], filename, sha256.Sum256(files[filename]), filename)
					w.Header().Set("Content-Type", "text/html")
					w.Header().Set("Content-Length", itoa(len(page)))
					_, _ = io.WriteString(w, page)
					return
				}
				content, ok := files[parts[2]]
				if parts[1] != "packages" || !ok || artifactOutage.Load() {
					http.NotFound(w, r)
					return
				}
				if r.Method == http.MethodGet {
					switch parts[2] {
					case "runtime_test_backend-1.0-py3-none-any.whl":
						backendArtifacts.Add(1)
					case "runtime_test_wheel-1.0-py3-none-any.whl":
						helperArtifacts.Add(1)
					case "runtime_test_sdist-1.0.tar.gz", "runtime_test_plain-1.0-py3-none-any.whl":
						lockedArtifacts.Add(1)
					}
				}
				// 与 PyPI、阿里云一致：制品声明长期有效，uv 刷新时也不会再来请求。
				w.Header().Set("Cache-Control", "max-age=365000000, immutable, public")
				w.Header().Set("Content-Length", itoa(len(content)))
				if r.Method != http.MethodHead {
					_, _ = w.Write(content)
				}
			}))
			certificate, rootPEM := buildIntegrationCertificate(t)
			server.TLS = &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12}
			server.StartTLS()
			t.Cleanup(server.Close)
			certFile := filepath.Join(t.TempDir(), "mirror.pem")
			if err := os.WriteFile(certFile, rootPEM, 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("SSL_CERT_FILE", certFile)
			project := "[project]\nname = \"auto-mas\"\nversion = \"0.0.1\"\nrequires-python = \"==3.12.*\"\ndependencies = [\"runtime-test-plain==1.0\", \"runtime-test-sdist==1.0\"]\n"
			sdist, plain := files["runtime_test_sdist-1.0.tar.gz"], files["runtime_test_plain-1.0-py3-none-any.whl"]
			lock := fmt.Sprintf(`version = 1
revision = 3
requires-python = "==3.12.*"
[[package]]
name = "auto-mas"
version = "0.0.1"
source = { virtual = "." }
dependencies = [{ name = "runtime-test-plain" }, { name = "runtime-test-sdist" }]
[package.metadata]
requires-dist = [
    { name = "runtime-test-plain", specifier = "==1.0" },
    { name = "runtime-test-sdist", specifier = "==1.0" },
]
[[package]]
name = "runtime-test-plain"
version = "1.0"
source = { registry = "https://pypi.org/simple" }
wheels = [{ url = "https://files.pythonhosted.org/packages/runtime_test_plain-1.0-py3-none-any.whl", hash = "sha256:%x", size = %d }]
[[package]]
name = "runtime-test-sdist"
version = "1.0"
source = { registry = "https://pypi.org/simple" }
sdist = { url = "https://files.pythonhosted.org/packages/runtime_test_sdist-1.0.tar.gz", hash = "sha256:%x", size = %d }
`, sha256.Sum256(plain), len(plain), sha256.Sum256(sdist), len(sdist))
			writeProject(t, fixture.layout, project, lock)
			// 去掉 plain 的同一份工程，用来先卸载再装回。
			trimmedProject := strings.Replace(project, `"runtime-test-plain==1.0", `, "", 1)
			trimmedLock := strings.Replace(strings.Replace(lock, `{ name = "runtime-test-plain" }, `, "", 1),
				"    { name = \"runtime-test-plain\", specifier = \"==1.0\" },\n", "", 1)
			plainStart, sdistStart := strings.Index(trimmedLock, "[[package]]\nname = \"runtime-test-plain\""), strings.Index(trimmedLock, "[[package]]\nname = \"runtime-test-sdist\"")
			trimmedLock = trimmedLock[:plainStart] + trimmedLock[sdistStart:]
			// 锁里仍列着 plain 的同一版本，但当前平台不再安装它。
			excludedProject := strings.Replace(project, `"runtime-test-plain==1.0"`, `"runtime-test-plain==1.0 ; sys_platform == 'never'"`, 1)
			excludedLock := strings.NewReplacer(`{ name = "runtime-test-plain" }`, `{ name = "runtime-test-plain", marker = "sys_platform == 'never'" }`,
				`{ name = "runtime-test-plain", specifier`, `{ name = "runtime-test-plain", marker = "sys_platform == 'never'", specifier`).Replace(lock)
			runner, err := NewRunner(RunnerConfig{
				Executable: uvExe, ProjectDir: fixture.layout.RepoDir(), PythonInstallDir: pythonDir,
				ProjectEnvDir: fixture.layout.VenvDir(), CacheDir: fixture.layout.UVCacheDir(),
			})
			if err != nil {
				t.Fatal(err)
			}
			realRunner := &buildIntegrationRunner{runner: runner, pythonDir: pythonDir}
			catalog := buildIntegrationCatalog(t, server.URL)
			service, err := NewDependenciesService(fixture.layout, realRunner, managedTreeRemover{layout: fixture.layout},
				WithDependenciesStagingRemover(managedTreeRemover{layout: fixture.layout}),
				WithDependenciesPlanner(mirror.CatalogPlanFunc(catalog)),
				WithDependenciesRelay(func(ctx context.Context, cfg relay.Config, deps relay.Deps) (relaySession, error) {
					if !test.relay {
						return nil, errors.New("relay unavailable")
					}
					deps.Client = server.Client()
					return relay.Start(ctx, cfg, deps)
				}),
			)
			if err != nil {
				t.Fatal(err)
			}
			request := fixture.request(t, mirror.PolicySpec{MirrorOnly: true})
			request.PythonVersion = "3.12.13"
			ctx, cancel := context.WithTimeout(t.Context(), 150*time.Second)
			defer cancel()
			if err := runner.CheckVersion(ctx, FixedVersion, protocol.StageUVVerify, nil); err != nil {
				t.Fatal(err)
			}
			result, err := service.Sync(ctx, request)
			if err != nil {
				t.Fatalf("Sync() error = %v, uv stderr = %s", err, realRunner.last.Stderr)
			}
			wantAttempts := 2
			if test.relay {
				wantAttempts = 1
			}
			if result.AttemptCount != wantAttempts || !result.Synchronized {
				t.Errorf("result = %+v, want %d successful attempts", result, wantAttempts)
			}
			if backendIndexes.Load() == 0 || helperIndexes.Load() == 0 || backendArtifacts.Load() == 0 || helperArtifacts.Load() == 0 || rejected.Load() != 0 {
				t.Errorf("requests backend index/artifact=%d/%d helper=%d/%d external=%d, want both build dependencies and no external requests",
					backendIndexes.Load(), backendArtifacts.Load(), helperIndexes.Load(), helperArtifacts.Load(), rejected.Load())
			}
			installed := filepath.Join(sitePackagesDir(fixture.layout.VenvDir(), PythonVersion{Major: 3, Minor: 12}), "runtime_test_sdist.py")
			if _, err := os.Stat(installed); err != nil {
				t.Errorf("built package Stat() error = %v", err)
			}
			if test.relay {
				// 每次同步都起一个新端口的中继。换端口重建环境不得重下已缓存的制品，离线也能重建。
				downloaded := lockedArtifacts.Load()
				if downloaded != 2 {
					t.Fatalf("locked artifact downloads = %d, want wheel and sdist once", downloaded)
				}
				for _, policy := range []mirror.PolicySpec{{MirrorOnly: true}, {Offline: true}} {
					if err := os.RemoveAll(fixture.layout.VenvDir()); err != nil {
						t.Fatal(err)
					}
					again := fixture.request(t, policy)
					again.PythonVersion = request.PythonVersion
					if _, err := service.Sync(ctx, again); err != nil {
						t.Fatalf("rebuild with %+v error = %v, uv stderr = %s", policy, err, realRunner.last.Stderr)
					}
					if _, err := os.Stat(installed); err != nil {
						t.Errorf("rebuilt package Stat() error = %v", err)
					}
					if got := lockedArtifacts.Load(); got != downloaded {
						t.Errorf("rebuild with %+v downloaded %d cached artifacts again", policy, got-downloaded)
					}
				}
			}
			// uv 把缓存硬链接进环境，写坏的文件会从缓存原样装回来。源码写坏时 uv 照常成功，元数据写坏时
			// 直接报错；两种都要换回正确内容，而且只重下坏的那个包。
			plainFile := filepath.Join(filepath.Dir(installed), "runtime_test_plain.py")
			metadataFile := filepath.Join("runtime_test_plain-1.0.dist-info", "METADATA")
			recordFile := filepath.Join("runtime_test_plain-1.0.dist-info", "RECORD")
			sync := func(label string, wantDownloads int32) {
				t.Helper()
				before := lockedArtifacts.Load()
				if _, err := service.Sync(ctx, request); err != nil {
					t.Fatalf("%s: Sync() error = %v, uv stderr = %s", label, err, realRunner.last.Stderr)
				}
				if got, err := os.ReadFile(plainFile); err != nil || string(got) != "plain = True\n" {
					t.Errorf("%s: installed file = %q, %v, want original content", label, got, err)
				}
				if got := lockedArtifacts.Load() - before; got != wantDownloads {
					t.Errorf("%s: artifact downloads = %d, want %d", label, got, wantDownloads)
				}
				if check, err := service.Check(ctx, request); err != nil || !check.Synchronized {
					t.Errorf("%s: Check() = %+v, %v, want synchronized", label, check, err)
				}
			}
			removeVenv := func() {
				t.Helper()
				if err := os.RemoveAll(fixture.layout.VenvDir()); err != nil {
					t.Fatal(err)
				}
			}
			offline := fixture.request(t, mirror.PolicySpec{Offline: true})
			offline.PythonVersion = request.PythonVersion
			if test.relay {
				damageCachedFile(t, fixture.layout.UVCacheDir(), "runtime_test_plain.py")
				removeVenv()
				sync("rebuild from damaged source", 1)
				removeVenv()
				sync("rebuild after recovery", 0)
				for _, name := range []string{metadataFile, recordFile} {
					damageCachedFile(t, fixture.layout.UVCacheDir(), name)
					removeVenv()
					sync("rebuild from damaged "+filepath.Base(name), 1)
				}
				// 空的 RECORD 不会让 uv 失败，它只补上自己写的几行，之后就不知道该卸载哪些文件。
				truncateCachedFile(t, fixture.layout.UVCacheDir(), recordFile)
				removeVenv()
				sync("rebuild from empty RECORD", 1)

				// 环境里还有别的包时增量装回：同样要核对新装的包。
				for _, name := range []string{"runtime_test_plain.py", metadataFile, recordFile} {
					writeProject(t, fixture.layout, trimmedProject, trimmedLock)
					if _, err := service.Sync(ctx, request); err != nil {
						t.Fatalf("uninstall Sync() error = %v, uv stderr = %s", err, realRunner.last.Stderr)
					}
					if _, err := os.Stat(plainFile); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("plain package still installed: %v", err)
					}
					damageCachedFile(t, fixture.layout.UVCacheDir(), name)
					writeProject(t, fixture.layout, project, lock)
					sync("reinstall into existing environment from damaged "+filepath.Base(name), 1)
				}

				// 发现损坏后没能重新下载、或离线换不回来：不得算已同步，之后的普通同步要换回正确内容。
				for _, name := range []string{"runtime_test_plain.py", metadataFile} {
					damageCachedFile(t, fixture.layout.UVCacheDir(), name)
					removeVenv()
					if _, err := service.Sync(ctx, offline); err == nil {
						t.Errorf("offline Sync() error = nil with damaged %s", name)
					}
					sync("online after offline failure", 1)
				}
				damageCachedFile(t, fixture.layout.UVCacheDir(), "runtime_test_plain.py")
				removeVenv()
				artifactOutage.Store(true)
				if _, err := service.Sync(ctx, request); err == nil {
					t.Error("Sync() error = nil while the damaged cache cannot be replaced")
				}
				artifactOutage.Store(false)
				if check, err := service.Check(ctx, request); err == nil && check.Synchronized {
					t.Error("Check() reports synchronized with a damaged package left in place")
				}
				sync("online after outage", 1)
			}

			// 文件已落盘、核对还没做就被取消：环境里包都在，下一次同步也要补上核对。
			damageCachedFile(t, fixture.layout.UVCacheDir(), "runtime_test_plain.py")
			removeVenv()
			cancelled, cancelSync := context.WithCancel(ctx)
			realRunner.afterSync = cancelSync
			if _, err := service.Sync(cancelled, request); !errors.Is(err, context.Canceled) {
				t.Fatalf("Sync() error = %v, want cancellation after installation", err)
			}
			realRunner.afterSync = nil
			if got, err := os.ReadFile(plainFile); err != nil || string(got) == "plain = True\n" {
				t.Fatalf("installed file = %q, %v, want damaged content left by the cancelled sync", got, err)
			}
			if check, err := service.Check(ctx, request); err != nil || check.Synchronized {
				t.Errorf("Check() = %+v, %v, want unsynchronized until verified", check, err)
			}
			sync("sync after cancelled verification", 1)

			// 安装中途停下后包记录不可信：RECORD 写坏、截断、为空或丢失，或 dist-info 已删而模块还在。
			// uv 会照着清理并退出 0，留下旧文件；这里要求同步与卸载之后环境都与锁一致。
			installedRecord := filepath.Join(filepath.Dir(installed), recordFile)
			wantDownloads := int32(0)
			if !test.relay {
				wantDownloads = 1 // 直连镜像时绕开缓存重装，缓存里的坏文件还在。
			}
			assertUninstalled := func(label string) {
				t.Helper()
				for _, path := range []string{plainFile, filepath.Dir(installedRecord)} {
					if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
						t.Errorf("%s: Stat(%q) error = %v, want not exist", label, path, err)
					}
				}
				if check, err := service.Check(ctx, request); err != nil || !check.Synchronized {
					t.Errorf("%s: Check() = %+v, %v, want synchronized", label, check, err)
				}
			}
			for name, breakRecord := range map[string]func() error{
				"zeroed RECORD":  func() error { return os.WriteFile(installedRecord, make([]byte, 300), 0o600) },
				"empty RECORD":   func() error { return os.WriteFile(installedRecord, nil, 0o600) },
				"missing RECORD": func() error { return os.Remove(installedRecord) },
				"truncated RECORD": func() error {
					content, err := os.ReadFile(installedRecord)
					before, _, _ := strings.Cut(string(content), "runtime_test_plain.py,")
					return errors.Join(err, os.WriteFile(installedRecord, []byte(before), 0o600))
				},
				"missing dist-info": func() error { return os.RemoveAll(filepath.Dir(installedRecord)) },
			} {
				interrupt := func() {
					t.Helper()
					current, err := inspectEnvironment(request)
					if err := errors.Join(err, breakRecord()); err != nil {
						t.Fatal(err)
					}
					writeInstallMarkFile(t, fixture.layout.DependencyCheckFile(), current)
				}
				interrupt()
				sync("sync after "+name, wantDownloads)
				interrupt()
				writeProject(t, fixture.layout, trimmedProject, trimmedLock)
				if _, err := service.Sync(ctx, request); err != nil {
					t.Errorf("uninstall after %s error = %v, uv stderr = %s", name, err, realRunner.last.Stderr)
				}
				assertUninstalled("uninstall after " + name)
				writeProject(t, fixture.layout, project, lock)
				sync("reinstall after "+name, wantDownloads)
				if !strings.HasSuffix(name, "RECORD") || name == "truncated RECORD" {
					continue
				}
				// 装完很久才断电也会写坏 RECORD，这时没有标记。
				if err := breakRecord(); err != nil {
					t.Fatal(err)
				}
				// 锁没有变时 uv 不会动这个包：不必重建，离线也照常可用。
				if _, err := service.Sync(ctx, offline); err != nil {
					t.Errorf("offline sync with %s and no mark error = %v, uv stderr = %s", name, err, realRunner.last.Stderr)
				}
				if _, err := os.Stat(plainFile); err != nil {
					t.Errorf("offline sync with %s and no mark: %v", name, err)
				}
				writeProject(t, fixture.layout, excludedProject, excludedLock)
				if _, err := service.Sync(ctx, request); err != nil {
					t.Errorf("uninstall with %s and no mark error = %v, uv stderr = %s", name, err, realRunner.last.Stderr)
				}
				assertUninstalled("uninstall with " + name + " and no mark")
				writeProject(t, fixture.layout, project, lock)
				sync("reinstall after "+name+" and no mark", wantDownloads)
			}

			// 卸载时文件被占用：uv 已删掉 dist-info 才失败，再跑一次它会当作已经卸载。松开后必须清干净。
			if runtime.GOOS == "windows" {
				inUse, err := os.Open(plainFile)
				if err != nil {
					t.Fatal(err)
				}
				writeProject(t, fixture.layout, trimmedProject, trimmedLock)
				if _, err := service.Sync(ctx, request); err == nil {
					t.Error("Sync() error = nil while a removed package is in use")
				}
				if check, err := service.Check(ctx, request); err == nil && check.Synchronized {
					t.Error("Check() reports synchronized with a half removed package")
				}
				if err := inUse.Close(); err != nil {
					t.Fatal(err)
				}
				if _, err := service.Sync(ctx, request); err != nil {
					t.Errorf("Sync() after release error = %v, uv stderr = %s", err, realRunner.last.Stderr)
				}
				assertUninstalled("uninstall after release")
				writeProject(t, fixture.layout, project, lock)
				sync("reinstall after release", wantDownloads)
			}
			if test.relay { // 构建依赖的索引全部不可用时必须失败，不得越过中继去访问官方源。
				indexOutage.Store(true)
				if err := errors.Join(os.RemoveAll(fixture.layout.VenvDir()), os.RemoveAll(fixture.layout.UVCacheDir())); err != nil {
					t.Fatal(err)
				}
				if _, err := service.Sync(ctx, request); err == nil {
					t.Error("Sync() error = nil with every build index unavailable")
				}
				if got := rejected.Load(); got != 0 {
					t.Errorf("external requests = %d with every relay index unavailable, want 0", got)
				}
			}
			for path, want := range map[string]string{fixture.layout.PyProjectFile(): project, fixture.layout.UVLockFile(): lock} {
				if got, err := os.ReadFile(path); err != nil || string(got) != want {
					t.Errorf("repository input changed: %s, error = %v", path, err)
				}
			}
			fixture.assertNoStagingLeftovers(t)
		})
	}
}

func buildIntegrationCertificate(t *testing.T) (tls.Certificate, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	root := &x509.Certificate{
		SerialNumber: big.NewInt(1), IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
	}
	rootDER, err := x509.CreateCertificate(rand.Reader, root, root, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf := &x509.Certificate{
		SerialNumber: big.NewInt(2), IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		NotBefore: root.NotBefore, NotAfter: root.NotAfter,
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leaf, root, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{leafDER, rootDER}, PrivateKey: key}, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: rootDER})
}

type buildIntegrationRunner struct {
	runner    *UVRunner
	pythonDir string
	last      UVResult
	// afterSync 在 uv sync 成功落盘后调用一次，随后按取消返回。
	afterSync context.CancelFunc
}

func (r *buildIntegrationRunner) Run(ctx context.Context, args []string, options RunOptions) (UVResult, error) {
	options.PythonInstallDir = r.pythonDir
	result, err := r.runner.Run(ctx, append(slices.Clone(args), "--no-python-downloads"), options)
	r.last = result
	if r.afterSync != nil && err == nil && args[0] == "sync" {
		r.afterSync()
		return result, context.Canceled
	}
	return result, err
}

func writeProject(t *testing.T, layout *config.Layout, project, lock string) {
	t.Helper()
	if err := errors.Join(os.WriteFile(layout.PyProjectFile(), []byte(project), 0o600), os.WriteFile(layout.UVLockFile(), []byte(lock), 0o600)); err != nil {
		t.Fatal(err)
	}
}

// damageCachedFile 原地把缓存里解包好的文件写成等长的零字节；与它硬链接的环境文件一起变坏。
func damageCachedFile(t *testing.T, cacheDir, name string) {
	t.Helper()
	overwriteCachedFile(t, cacheDir, name, true)
}

// truncateCachedFile 原地把缓存里解包好的文件清空。
func truncateCachedFile(t *testing.T, cacheDir, name string) {
	t.Helper()
	overwriteCachedFile(t, cacheDir, name, false)
}

func overwriteCachedFile(t *testing.T, cacheDir, name string, keepSize bool) {
	t.Helper()
	damaged := 0
	err := filepath.WalkDir(cacheDir, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() || !strings.HasSuffix(path, string(os.PathSeparator)+name) {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		damaged++
		size := info.Size()
		if !keepSize {
			size = 0
		}
		return os.WriteFile(path, make([]byte, size), 0o600)
	})
	if err != nil || damaged == 0 {
		t.Fatalf("damage cached %s: files = %d, error = %v", name, damaged, err)
	}
}

func buildIntegrationCatalog(t *testing.T, base string) *mirror.Catalog {
	t.Helper()
	defaults, err := mirror.DefaultCatalog()
	if err != nil {
		t.Fatal(err)
	}
	var sources []mirror.Source
	for _, kind := range mirror.AllKinds() {
		if kind != mirror.KindPackageIndex {
			sources = append(sources, defaults.Sources(kind)...)
		}
	}
	for _, key := range []string{"first", "second"} {
		source, err := mirror.NewPackageIndexSource(mirror.PackageIndexSpec{
			Key: key, BaseURL: base + "/" + key + "/simple/", SimpleBase: base + "/" + key + "/simple", PackagesBase: base + "/" + key + "/packages/",
		})
		if err != nil {
			t.Fatal(err)
		}
		sources = append(sources, source)
	}
	for _, source := range defaults.Sources(mirror.KindPackageIndex) {
		if source.Official() {
			sources = append(sources, source)
		}
	}
	catalog, err := mirror.NewCatalog(sources)
	if err != nil {
		t.Fatal(err)
	}
	return catalog
}

func buildDependencyArtifacts(t *testing.T) map[string][]byte {
	t.Helper()
	backend := `import base64, hashlib, os, zipfile
import runtime_test_wheel
def build_wheel(wheel_directory, config_settings=None, metadata_directory=None):
    name = "runtime_test_sdist-1.0-py3-none-any.whl"
    record = "runtime_test_sdist-1.0.dist-info/RECORD"
    files = {
        "runtime_test_sdist.py": "built = True\n",
        "runtime_test_sdist-1.0.dist-info/METADATA": "Metadata-Version: 2.1\nName: runtime-test-sdist\nVersion: 1.0\n",
        "runtime_test_sdist-1.0.dist-info/WHEEL": "Wheel-Version: 1.0\nGenerator: fixture\nRoot-Is-Purelib: true\nTag: py3-none-any\n",
    }
    rows = record + ",,\n"
    with zipfile.ZipFile(os.path.join(wheel_directory, name), "w") as wheel:
        for path, text in files.items():
            digest = base64.urlsafe_b64encode(hashlib.sha256(text.encode()).digest()).rstrip(b"=").decode()
            rows += f"{path},sha256={digest},{len(text)}\n"
            wheel.writestr(path, text)
        wheel.writestr(record, rows)
    return name
`
	files := map[string][]byte{}
	for module, source := range map[string]string{"runtime_test_backend": backend, "runtime_test_wheel": "fixture = True\n", "runtime_test_plain": "plain = True\n"} {
		var buffer bytes.Buffer
		writer := zip.NewWriter(&buffer)
		contents := map[string]string{
			module + ".py":                     source,
			module + "-1.0.dist-info/METADATA": "Metadata-Version: 2.1\nName: " + strings.ReplaceAll(module, "_", "-") + "\nVersion: 1.0\n",
			module + "-1.0.dist-info/WHEEL":    "Wheel-Version: 1.0\nGenerator: fixture\nRoot-Is-Purelib: true\nTag: py3-none-any\n",
		}
		record := module + "-1.0.dist-info/RECORD"
		rows := record + ",,\n"
		for path, text := range contents {
			digest := sha256.Sum256([]byte(text))
			rows += fmt.Sprintf("%s,sha256=%s,%d\n", path, base64.RawURLEncoding.EncodeToString(digest[:]), len(text))
		}
		contents[record] = rows
		for path, text := range contents {
			entry, err := writer.Create(path)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := io.WriteString(entry, text); err != nil {
				t.Fatal(err)
			}
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		files[module+"-1.0-py3-none-any.whl"] = buffer.Bytes()
	}
	project := "[build-system]\nrequires = [\"runtime-test-backend==1.0\", \"runtime-test-wheel==1.0\"]\nbuild-backend = \"runtime_test_backend\"\n[project]\nname = \"runtime-test-sdist\"\nversion = \"1.0\"\n"
	var buffer bytes.Buffer
	gzipWriter := gzip.NewWriter(&buffer)
	tarWriter := tar.NewWriter(gzipWriter)
	if err := tarWriter.WriteHeader(&tar.Header{Name: "runtime_test_sdist-1.0/pyproject.toml", Mode: 0o600, Size: int64(len(project))}); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(tarWriter, project); err != nil {
		t.Fatal(err)
	}
	if err := tarWriter.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gzipWriter.Close(); err != nil {
		t.Fatal(err)
	}
	files["runtime_test_sdist-1.0.tar.gz"] = buffer.Bytes()
	return files
}
