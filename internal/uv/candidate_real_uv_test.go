package uv_test

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/object"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/filesystem"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/handoff"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/oparchive"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/relay"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/uv"
)

type noopAudit struct{}

func (noopAudit) RecordDeletion(context.Context, filesystem.DeleteAuditRecord) error { return nil }

type pythonDirOverrideRunner struct {
	inner     *uv.UVRunner
	pythonDir string
}

func (r pythonDirOverrideRunner) Run(ctx context.Context, args []string, options uv.RunOptions) (uv.UVResult, error) {
	options.PythonInstallDir = r.pythonDir
	return r.inner.Run(ctx, args, options)
}

func buildRealWheel(t *testing.T, distName, version string, requires []string, initCode, entryPoints string) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)

	norm := strings.ReplaceAll(distName, "-", "_")
	distInfo := fmt.Sprintf("%s-%s.dist-info", norm, version)

	var meta strings.Builder
	fmt.Fprintf(&meta, "Metadata-Version: 2.1\nName: %s\nVersion: %s\n", distName, version)
	for _, req := range requires {
		fmt.Fprintf(&meta, "Requires-Dist: %s\n", req)
	}
	meta.WriteString("\n")
	wheelBytes := []byte("Wheel-Version: 1.0\nGenerator: auto-mas-test\nRoot-Is-Purelib: true\nTag: py3-none-any\n")

	addFile := func(name string, data []byte) string {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("zip create %s: %v", name, err)
		}
		if _, err := w.Write(data); err != nil {
			t.Fatalf("zip write %s: %v", name, err)
		}
		sum := sha256.Sum256(data)
		return fmt.Sprintf("%s,sha256=%s,%d", name, base64.RawURLEncoding.EncodeToString(sum[:]), len(data))
	}

	records := []string{
		addFile(norm+"/__init__.py", []byte(initCode)),
		addFile(distInfo+"/METADATA", []byte(meta.String())),
		addFile(distInfo+"/WHEEL", wheelBytes),
	}
	if entryPoints != "" {
		records = append(records, addFile(distInfo+"/entry_points.txt", []byte(entryPoints)))
	}
	records = append(records, distInfo+"/RECORD,,")

	w, err := zw.Create(distInfo + "/RECORD")
	if err != nil {
		t.Fatalf("zip create RECORD: %v", err)
	}
	if _, err := w.Write([]byte(strings.Join(records, "\n") + "\n")); err != nil {
		t.Fatalf("zip write RECORD: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}

	raw := buf.Bytes()
	sum := sha256.Sum256(raw)
	return raw, hex.EncodeToString(sum[:])
}

// buildRealSdist 构建零外部构建依赖（PEP 517 requires=[]）的真实 .tar.gz 源码包，
// 用于在零公网环境下实证真实 uv lock + uv sync --frozen 从 sdist 构建并核验宿主依赖（类比 pyautogui==0.9.54）。
func buildRealSdist(t *testing.T, distName, version, initCode string) ([]byte, string) {
	t.Helper()
	norm := strings.ReplaceAll(distName, "-", "_")
	prefix := fmt.Sprintf("%s-%s", norm, version)

	pyproject := fmt.Sprintf(`[build-system]
requires = []
build-backend = "mini_backend"
backend-path = ["."]

[project]
name = %q
version = %q
`, distName, version)

	pkgInfo := fmt.Sprintf("Metadata-Version: 2.1\nName: %s\nVersion: %s\n\n", distName, version)

	backend := fmt.Sprintf(`import base64, hashlib, os, zipfile

def build_wheel(wheel_directory, config_settings=None, metadata_directory=None):
    name = %q
    norm = %q
    ver = %q
    whl_name = f"{norm}-{ver}-py3-none-any.whl"
    dist_info = f"{norm}-{ver}.dist-info"
    meta = f"Metadata-Version: 2.1\nName: {name}\nVersion: {ver}\n\n".encode("utf-8")
    wheel = b"Wheel-Version: 1.0\nGenerator: mini_backend\nRoot-Is-Purelib: true\nTag: py3-none-any\n"
    init_bytes = %q.encode("utf-8")
    files = [
        (f"{norm}/__init__.py", init_bytes),
        (f"{dist_info}/METADATA", meta),
        (f"{dist_info}/WHEEL", wheel),
    ]
    records = []
    with zipfile.ZipFile(os.path.join(wheel_directory, whl_name), "w") as zf:
        for rel, data in files:
            zf.writestr(rel, data)
            digest = base64.urlsafe_b64encode(hashlib.sha256(data).digest()).rstrip(b"=").decode("ascii")
            records.append(f"{rel},sha256={digest},{len(data)}")
        records.append(f"{dist_info}/RECORD,,")
        zf.writestr(f"{dist_info}/RECORD", "\n".join(records) + "\n")
    return whl_name
`, distName, norm, version, initCode)

	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	addTar := func(name, content string) {
		data := []byte(content)
		hdr := &tar.Header{Name: prefix + "/" + name, Mode: 0o644, Size: int64(len(data))}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("tar header %s: %v", name, err)
		}
		if _, err := tw.Write(data); err != nil {
			t.Fatalf("tar write %s: %v", name, err)
		}
	}
	addTar("PKG-INFO", pkgInfo)
	addTar("pyproject.toml", pyproject)
	addTar("mini_backend.py", backend)
	if err := tw.Close(); err != nil {
		t.Fatalf("tar close: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	raw := buf.Bytes()
	sum := sha256.Sum256(raw)
	return raw, hex.EncodeToString(sum[:])
}

func findHostManagedPython312(t *testing.T, uvExe string) string {
	t.Helper()
	out, err := exec.Command(uvExe, "python", "dir").Output()
	if err != nil {
		t.Skipf("uv python dir unavailable: %v", err)
	}
	pythonDir := strings.TrimSpace(string(out))
	if findManagedPython312Install(pythonDir) == "" {
		t.Skipf("managed cpython-3.12.13 not installed under %s", pythonDir)
	}
	return pythonDir
}

func findManagedPython312Install(pythonDir string) string {
	matches, _ := filepath.Glob(filepath.Join(pythonDir, "cpython-3.12.13-*"))
	exeRel := filepath.Join("bin", "python3")
	if runtime.GOOS == "windows" {
		exeRel = "python.exe"
	}
	for _, candidate := range matches {
		if info, err := os.Stat(filepath.Join(candidate, exeRel)); err == nil && !info.IsDir() {
			return candidate
		}
	}
	return ""
}

// prepareTestManagedPythonDir places the test interpreter under the real Runtime layout.
func prepareTestManagedPythonDir(t *testing.T, layout *config.Layout, hostPythonDir string) string {
	t.Helper()
	srcDir := findManagedPython312Install(hostPythonDir)
	if srcDir == "" {
		t.Skipf("managed cpython-3.12.13 not installed under %s", hostPythonDir)
	}
	dstDir := filepath.Join(layout.PythonDir(), filepath.Base(srcDir))
	if err := copyTestTree(srcDir, dstDir); err != nil {
		t.Fatalf("copy managed python into layout.PythonDir: %v", err)
	}
	return layout.PythonDir()
}

func copyTestTree(srcRoot, dstRoot string) error {
	return filepath.WalkDir(srcRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(srcRoot, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dstRoot, rel)
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			linkTarget, err := os.Readlink(path)
			if err != nil {
				return err
			}
			return os.Symlink(linkTarget, target)
		}
		if info.IsDir() {
			return os.MkdirAll(target, info.Mode().Perm())
		}
		// Windows 锁定正在执行的映像，包括其他测试或本机解释器使用的硬链接。
		// 只复制可加载的二进制文件，避免临时目录清理与并行 Python 进程相互影响。
		ext := strings.ToLower(filepath.Ext(path))
		if runtime.GOOS != "windows" || (ext != ".exe" && ext != ".dll" && ext != ".pyd") {
			if err := os.Link(path, target); err == nil {
				return nil
			}
		}
		srcFile, err := os.Open(path)
		if err != nil {
			return err
		}
		defer func() { _ = srcFile.Close() }()
		dstFile, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, info.Mode().Perm())
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(dstFile, srcFile)
		return errors.Join(copyErr, dstFile.Close())
	})
}

func currentTargetPlatform() string {
	if runtime.GOOS == "linux" && runtime.GOARCH == "amd64" {
		return "linux-x64"
	}
	if runtime.GOOS == "linux" && runtime.GOARCH == "arm64" {
		return "linux-arm64"
	}
	return "win32-x64"
}

func mismatchedTargetPlatform() string {
	if runtime.GOOS == "windows" {
		return "linux-x64"
	}
	return "win32-x64"
}

// TestCandidateService_RealUVLocalSimpleEndToEnd 使用本机真实 uv、真实受管 filesystem.Operator
// 与本地 httptest PEP 503 索引（零公网）实证：
// 1. 多源故障切换与受管隔离清理、sdist-only 宿主依赖构建、HostConstraints/ExcludedVersions 约束语义；
// 2. 带 console_scripts 的真实 wheel 安装、真实解释器版本/平台/架构探针与 PEP 376 RECORD 核验；
// 3. 平台声明与真实解释器不符被拒、重写 solver-input.json / 缺失证据被 Prepare 与 Verify 双重拒绝；
// 4. 注入额外未锁定包与装后字节篡改被拒；
// 5. 源上同版本替换 wheel 字节被真实 uv sync --frozen 拒绝并清理失败候选、保留现役环境；
// 6. 真实 uv 确定无解分类为 DEPENDENCY_UNSOLVABLE。
func TestCandidateService_RealUVLocalSimpleEndToEnd(t *testing.T) {
	if runtime.GOOS != "windows" && runtime.GOOS != "linux" {
		t.Skip("candidate targets require Windows or Linux")
	}
	uvExe, err := exec.LookPath("uv")
	if err != nil {
		t.Skip("real uv not found in PATH")
	}
	pythonDir := findHostManagedPython312(t, uvExe)

	const (
		opID          = "01K9T7R000A1B2C3D4E5F6G7H8"
		opUnsolvable  = "01K9T7S000A1B2C3D4E5F6G7H8"
		opWrongPlat   = "01K9T7T000A1B2C3D4E5F6G7H8"
		pkgName       = "auto-mas-demo-plugin"
		hostSdistName = "demo-sdist-host"
		sdkVer        = "5.10.0b1"
		wheel013      = "auto_mas_demo_plugin-0.1.3-py3-none-any.whl"
		wheel014      = "auto_mas_demo_plugin-0.1.4-py3-none-any.whl"
		hostSdistFile = "demo_sdist_host-0.9.54.tar.gz"
	)

	revokedWheel, revokedSHA := buildRealWheel(t, pkgName, "0.1.3", []string{"auto-mas-core==" + sdkVer}, "VALUE = 0\n", "")
	goodWheel, goodSHA := buildRealWheel(
		t,
		pkgName,
		"0.1.4",
		[]string{"auto-mas-core==" + sdkVer, hostSdistName + ">=0.9.54"},
		"def main():\n    return 1\n",
		"[console_scripts]\ndemo-plugin-cli = auto_mas_demo_plugin:main\n",
	)
	tamperedWheel, _ := buildRealWheel(
		t,
		pkgName,
		"0.1.4",
		[]string{"auto-mas-core==" + sdkVer, hostSdistName + ">=0.9.54"},
		"def main():\n    return 999  # same version replaced bytes\n",
		"[console_scripts]\ndemo-plugin-cli = auto_mas_demo_plugin:main\n",
	)
	hostSdistBytes, hostSdistSHA := buildRealSdist(t, hostSdistName, "0.9.54", "HOST_SDIST = True\n")
	var serveTampered atomic.Bool
	var refuseWheel atomic.Bool

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/bad/simple/", "/bad/simple/" + pkgName + "/", "/bad/simple/" + hostSdistName + "/":
			http.Error(w, "upstream mirror failure", http.StatusBadGateway)
		case "/good/simple/" + pkgName + "/":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprintf(w, "<!doctype html><html><body><a href=\"/good/packages/%s#sha256=%s\">%s</a><a href=\"/good/packages/%s#sha256=%s\">%s</a></body></html>\n",
				wheel013, revokedSHA, wheel013, wheel014, goodSHA, wheel014)
		case "/good/simple/" + hostSdistName + "/":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprintf(w, "<!doctype html><html><body><a href=\"/good/packages/%s#sha256=%s\">%s</a></body></html>\n",
				hostSdistFile, hostSdistSHA, hostSdistFile)
		case "/good/packages/" + wheel013:
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(revokedWheel)
		case "/good/packages/" + wheel014:
			if refuseWheel.Load() {
				t.Error("verified offline wheel was fetched from the network")
				http.Error(w, "offline", http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			if serveTampered.Load() {
				_, _ = w.Write(tamperedWheel)
				return
			}
			_, _ = w.Write(goodWheel)
		case "/good/packages/" + hostSdistFile:
			w.Header().Set("Content-Type", "application/gzip")
			_, _ = w.Write(hostSdistBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	// t.TempDir 会把完整测试名拼入路径，Windows 上再叠加源摘要和 uv 的
	// wheel 缓存层级会超过路径上限。只缩短测试根目录，保留真实缓存布局。
	root, err := os.MkdirTemp("", "mas-uv-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(root); err != nil {
			t.Errorf("remove candidate test root: %v", err)
		}
	})
	layout, err := config.NewLayout(root, root)
	if err != nil {
		t.Fatalf("NewLayout: %v", err)
	}
	pythonDir = prepareTestManagedPythonDir(t, layout, pythonDir)
	cmd := exec.CommandContext(t.Context(), uvExe, "venv", "--python", "3.12.13", "--managed-python", "--no-python-downloads", layout.VenvDir())
	cmd.Env = append(os.Environ(), "UV_PYTHON_INSTALL_DIR="+pythonDir)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("create managed baseline: %v: %s", err, output)
	}
	activeSentinel := filepath.Join(layout.VenvDir(), "active.sentinel")
	if err := os.WriteFile(activeSentinel, []byte("intact"), 0o600); err != nil {
		t.Fatalf("write active sentinel: %v", err)
	}

	stagedRel := "runtime/candidates/" + opID + "/repo"
	staged := filepath.Join(root, filepath.FromSlash(stagedRel))
	baselineCommit := writeHandoffRepo(t, layout.RepoDir(), "5.10.0b1", "baseline")
	// 先在发行方目录产生目标提交。模拟用户确认前只持有提交号和宿主声明。
	published := filepath.Join(root, "published")
	targetCommit := writeHandoffRepo(t, published, sdkVer, "candidate")

	input := uv.SolverInput{
		SchemaVersion: 1,
		OperationID:   opID,
		Target: uv.SolverTarget{
			AppVersion:         "v5.10.0-beta.1",
			SDKVersion:         sdkVer,
			PythonVersion:      "3.12.13",
			Platform:           currentTargetPlatform(),
			TargetSourceCommit: targetCommit,
		},
		Baseline:          uv.SolverBaseline{AppVersion: "v5.10.0-beta.1", SDKVersion: sdkVer},
		StagedSourceDir:   stagedRel,
		HostDependencies:  []string{hostSdistName + "==0.9.54"},
		HostConstraints:   []string{"unused-constrained-pkg<2.0"},
		Requirements:      []string{pkgName + ">=0.1.3"},
		SDKPinnedPackages: []string{pkgName},
		ExcludedVersions: map[string][]string{
			pkgName:                {"0.1.3"},
			"other-revoked-plugin": {"0.1.0"},
		},
		Sources: []uv.SolverSource{
			{Key: "mirror-bad", SimpleURL: server.URL + "/bad/simple"},
			{Key: "mirror-good", SimpleURL: server.URL + "/good/simple"},
		},
	}
	writeTestSolverInput(t, layout, input)

	rawRunner, err := uv.NewRunner(uv.RunnerConfig{
		Executable:       uvExe,
		ProjectDir:       layout.RepoDir(),
		PythonInstallDir: pythonDir,
		ProjectEnvDir:    layout.VenvDir(),
		CacheDir:         layout.UVCacheDir(),
	})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	fsOp, err := filesystem.New(context.Background(), layout, noopAudit{})
	if err != nil {
		t.Fatalf("filesystem.New: %v", err)
	}
	service, err := uv.NewCandidateService(layout, pythonDirOverrideRunner{inner: rawRunner, pythonDir: pythonDir}, fsOp, nil)
	if err != nil {
		t.Fatalf("NewCandidateService: %v", err)
	}

	// 1. 真实 uv lock：源 1 HTTP 502 后经受管 filesystem 清理并隔离切换源 2，接受 sdist 宿主依赖。
	solveRes, err := service.Solve(context.Background(), uv.CandidateSolveRequest{OperationID: opID})
	if err != nil {
		evPath, _ := layout.OperationEvidenceFile(opID)
		evBytes, _ := os.ReadFile(evPath)
		t.Fatalf("real uv Solve() failed: %v\nevidence.json:\n%s", err, string(evBytes))
	}
	if solveRes.SelectedSource != "mirror-good" || solveRes.AttemptCount != 2 || len(solveRes.Wheels) != 2 {
		t.Fatalf("Solve() = %+v, want mirror-good with 2 attempts and 2 locked artifacts", solveRes)
	}
	if _, err := os.Stat(filepath.Dir(staged)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("solve created candidate material: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(staged), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(published, staged); err != nil {
		t.Fatal(err)
	}
	preflight, err := service.Verify(t.Context(), uv.CandidateVerifyRequest{OperationID: opID, LockOnly: true})
	if err != nil || preflight.Verified || preflight.LockSHA256 != solveRes.LockSHA256 || len(preflight.Wheels) != len(solveRes.Wheels) {
		t.Fatalf("lock preflight = %+v, %v", preflight, err)
	}
	evidenceRaw, err := os.ReadFile(filepath.Join(layout.AppRoot(), filepath.FromSlash(solveRes.EvidencePath)))
	if err != nil {
		t.Fatalf("read evidence.json: %v", err)
	}
	var evidence uv.SolveEvidence
	if err := json.Unmarshal(evidenceRaw, &evidence); err != nil {
		t.Fatalf("unmarshal evidence.json: %v", err)
	}
	if evidence.SolverInputDigest != input.Digest() || !evidence.SourceAttempts[0].QueryIncomplete || evidence.SourceAttempts[1].Status != "succeeded" {
		t.Fatalf("unexpected evidence: %+v", evidence)
	}

	managedUV, err := layout.UVExecutable(uv.FixedVersion)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(managedUV), 0o700); err != nil {
		t.Fatal(err)
	}
	binary, err := os.ReadFile(uvExe)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(managedUV, binary, 0o700); err != nil {
		t.Fatal(err)
	}

	t.Run("managed workspace via production relay", func(t *testing.T) {
		// 使用相同制品构建独立的 PyPI 锁夹具。原求解的输入、证据和原生锁保持不变。
		data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(solveRes.LockPath)))
		if err != nil {
			t.Fatal(err)
		}
		locked := []byte(strings.NewReplacer(server.URL+"/good/simple", "https://pypi.org/simple", server.URL+"/good/packages/", "https://files.pythonhosted.org/packages/").Replace(string(data)))
		request := input
		request.OperationID = "01K9T7V000A1B2C3D4E5F6G7H8"
		request.StagedSourceDir = ""
		request.Sources = []uv.SolverSource{{Key: "pypi", SimpleURL: "https://pypi.org/simple"}}
		dir := filepath.Dir(writeTestSolverInput(t, layout, request))
		ev := evidence
		ev.OperationID = request.OperationID
		ev.SelectedSource, ev.SelectedIndexURL = request.Sources[0].Key, request.Sources[0].SimpleURL
		ev.SourceAttempts = []uv.SourceAttempt{{Tool: "uv", Source: ev.SelectedSource, IndexURL: ev.SelectedIndexURL, Status: "succeeded"}}
		ev.SolverInputDigest = request.Digest()
		ev.LockSHA256 = fmt.Sprintf("%x", sha256.Sum256(locked))
		raw, err := json.Marshal(ev)
		if err != nil {
			t.Fatal(err)
		}
		for name, content := range map[string][]byte{"native.uv.lock": locked, "evidence.json": raw} {
			if err := os.WriteFile(filepath.Join(dir, name), content, 0600); err != nil {
				t.Fatal(err)
			}
		}
		// 直接访问非回环地址时立即失败，避免中继回退让用例依赖公网。
		proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Error("unexpected non-loopback request")
			w.WriteHeader(http.StatusForbidden)
		}))
		defer proxy.Close()
		for _, key := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY"} {
			t.Setenv(key, proxy.URL)
		}
		t.Setenv("NO_PROXY", "127.0.0.1,localhost")
		upstream := httptest.NewTLSServer(server.Config.Handler)
		defer upstream.Close()
		env, err := uv.NewProductionEnvironment(layout, uv.WithLocalCandidateRelay(t, upstream))
		if err != nil {
			t.Fatal(err)
		}
		var logs []string
		var transferred atomic.Bool
		prepared, err := env.PrepareCandidate(t.Context(), uv.CandidatePrepareRequest{OperationID: request.OperationID,
			Progress: func(p relay.Progress) error {
				if p.Received > 0 {
					transferred.Store(true)
				}
				return nil
			},
			Line: func(_ context.Context, stream, line string) error { logs = append(logs, stream+": "+line); return nil },
		})
		if err != nil || !transferred.Load() || prepared.LockSHA256 != ev.LockSHA256 || len(prepared.Wheels) != 2 {
			t.Fatalf("managed prepare=%+v, transfer=%v, error=%v, logs=%v", prepared, transferred.Load(), err, logs)
		}
		if after, err := os.ReadFile(filepath.Join(dir, "native.uv.lock")); err != nil || !bytes.Equal(locked, after) {
			t.Fatalf("native lock changed: %v", err)
		}

		// uv 缓存里的插件源码或 RECORD 写坏后再次准备：核验发现后重装坏的包，结果与正常准备一致。
		for _, name := range []string{"/__init__.py", ".dist-info/RECORD"} {
			damaged := 0
			if err := filepath.WalkDir(layout.UVCacheDir(), func(path string, entry fs.DirEntry, err error) error {
				slash := filepath.ToSlash(path)
				if err != nil || entry.IsDir() || !strings.Contains(slash, "/auto_mas_demo_plugin") || !strings.HasSuffix(slash, name) {
					return err
				}
				damaged++
				return os.WriteFile(path, []byte("broken((("), 0o600)
			}); err != nil || damaged == 0 {
				t.Fatalf("damage cached plugin %s: files = %d, error = %v", name, damaged, err)
			}
			var reported []string
			healed, err := env.PrepareCandidate(t.Context(), uv.CandidatePrepareRequest{OperationID: request.OperationID,
				RelayLog: func(_, _ string, fields map[string]any) {
					if files, ok := fields["damagedFiles"].([]string); ok {
						reported = append(reported, files...)
					}
				},
			})
			if err != nil || healed.CandidateDigest != prepared.CandidateDigest {
				t.Fatalf("prepare with damaged %s = %+v, error = %v, want digest %s", name, healed, err, prepared.CandidateDigest)
			}
			if len(reported) != 1 || !strings.Contains(reported[0], "auto_mas_demo_plugin") || !strings.Contains(reported[0], name) {
				t.Errorf("reported damaged files = %q, want the plugin %s", reported, name)
			}
		}

		t.Run("bootstrap-cache", func(t *testing.T) {
			// 排除上轮 uv 缓存命中，同时禁止从源下载已随包分发的 wheel。
			if err := os.Rename(layout.UVCacheDir(), filepath.Join(layout.RuntimeDir(), "prior-cache")); err != nil {
				t.Fatal(err)
			}
			cache := filepath.Join(layout.RuntimeDir(), "bootstrap-cache")
			if err := os.MkdirAll(filepath.Join(cache, "wheels"), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(cache, "wheels", wheel014), goodWheel, 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(cache, ".ready"), nil, 0600); err != nil {
				t.Fatal(err)
			}
			refuseWheel.Store(true)
			defer refuseWheel.Store(false)
			defer os.Remove(filepath.Join(cache, ".ready"))
			prepared, err := env.PrepareCandidate(t.Context(), uv.CandidatePrepareRequest{OperationID: request.OperationID})
			if err != nil || prepared.LockSHA256 != ev.LockSHA256 || len(prepared.Wheels) != 2 {
				t.Fatalf("prepare with bundled wheel = %+v, error = %v", prepared, err)
			}
			verified, err := env.VerifyCandidate(t.Context(), uv.CandidateVerifyRequest{OperationID: request.OperationID, ExpectedDigest: prepared.CandidateDigest})
			if err != nil || !verified.Verified || verified.InstalledDistCount != 2 {
				t.Fatalf("verify with bundled wheel = %+v, error = %v", verified, err)
			}
			if after, err := os.ReadFile(filepath.Join(dir, "native.uv.lock")); err != nil || !bytes.Equal(locked, after) {
				t.Fatalf("native lock changed: %v", err)
			}
		})
	})

	// 2. 真实 uv sync --frozen：构建 sdist 宿主依赖 + 安装 console_scripts 插件 wheel 并全量核验。
	var prepLogs []string
	prepRes, err := service.Prepare(context.Background(), uv.CandidatePrepareRequest{
		OperationID: opID,
		Line: func(_ context.Context, stream, line string) error {
			prepLogs = append(prepLogs, stream+": "+line)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("real uv Prepare() failed: %v\nlogs:\n%s", err, strings.Join(prepLogs, "\n"))
	}
	verifyRes, err := service.Verify(context.Background(), uv.CandidateVerifyRequest{OperationID: opID, ExpectedDigest: prepRes.CandidateDigest})
	if err != nil || !verifyRes.Verified || verifyRes.InstalledDistCount != 2 {
		t.Fatalf("real uv Verify() = (%+v, %v), want verified with 2 dists", verifyRes, err)
	}

	t.Run("T08 partial swap and takeover", func(t *testing.T) {
		dataRoot := t.TempDir()
		runtimeExe := os.Getenv("AUTO_MAS_HANDOFF_TEST_RUNTIME")
		backup, err := oparchive.Backup(t.Context(), dataRoot, opID, nil)
		if err != nil {
			t.Fatal(err)
		}
		baselineDigest, err := uv.EnvironmentDigest(t.Context(), layout, layout.VenvDir(), nil)
		if err != nil {
			t.Fatal(err)
		}
		record := map[string]any{
			"schemaVersion": 1, "handoffProtocol": 1, "writer": "electron", "operationId": opID,
			"kind": "same_sdk_hot_update", "stage": "swapping", "status": "in_progress",
			"baseline":        map[string]any{"appVersion": input.Target.AppVersion, "sourceCommit": baselineCommit, "environmentDigest": baselineDigest},
			"target":          map[string]any{"appVersion": input.Target.AppVersion, "targetSourceCommit": targetCommit},
			"candidate":       map[string]any{"venvDir": prepRes.VenvDir, "stagedSourceDir": stagedRel, "candidateDigest": prepRes.CandidateDigest},
			"backup":          backup,
			"failureEvidence": map[string]any{"excludedVersions": map[string][]string{}},
			"processHandoff":  map[string]any{"oldBackend": map[string]any{"pid": 2147483647, "startedAt": time.Now().UTC()}},
		}
		run := func(action string) map[string]any {
			t.Helper()
			payload, err := json.Marshal(record)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "runtime-state", "operations", "active.json"), payload, 0o600); err != nil {
				t.Fatal(err)
			}
			if runtimeExe != "" {
				var stderr bytes.Buffer
				cmd := exec.CommandContext(t.Context(), runtimeExe, "operation", action,
					"--operation-id", opID, "--app-root", root, "--data-root", dataRoot, "--output", "ndjson", "--offline")
				cmd.Stderr = &stderr
				out, err := cmd.Output()
				if err != nil {
					t.Fatalf("%s: %v\n%s\n%s", action, err, out, &stderr)
				}
				var event struct {
					Type    string
					Success bool
					Details map[string]any
				}
				var sawWorkspace bool
				dec := json.NewDecoder(bytes.NewReader(out))
				for dec.More() {
					if err := dec.Decode(&event); err != nil {
						t.Fatal(err)
					}
					if event.Type == "state" && event.Details["workspace"] != nil {
						sawWorkspace = true
					}
				}
				if action == "baseline-digest" && !sawWorkspace {
					t.Fatalf("missing workspace check before digest: %s", out)
				}
				if event.Type != "result" || !event.Success {
					t.Fatalf("%s no successful CLI result: %s", action, out)
				}
				return event.Details
			}
			details, err := handoff.Run(t.Context(), layout, dataRoot, opID, action, noopAudit{}, service.Verify, false)
			if err != nil {
				t.Fatalf("%s: %v", action, err)
			}
			return details
		}
		if runtimeExe != "" {
			if details := run("baseline-digest"); details["environmentDigest"] != baselineDigest {
				t.Fatalf("CLI baseline digest does not match: %v", details)
			}
		}
		if details := run("verify-takeover"); details["nextStage"] != nil {
			t.Fatalf("unmoved candidate reported active: %v", details)
		}
		previous := filepath.Join(root, "runtime", "previous", opID)
		if err := os.MkdirAll(previous, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(layout.VenvDir(), filepath.Join(previous, "venv")); err != nil {
			t.Fatal(err)
		}
		swapped := run("swap")
		if details := swapped; details["nextStage"] != "verifying_boot" {
			t.Fatalf("partial swap did not converge: %v", details)
		}
		if _, err := os.Stat(filepath.Join(layout.VenvDir(), uv.ManagedPluginsMarker)); err != nil {
			t.Fatal(err)
		}
		beforeImport, err := uv.EnvironmentDigest(t.Context(), layout, layout.VenvDir(), nil)
		if err != nil {
			t.Fatal(err)
		}
		if swapped["environmentDigest"] != beforeImport {
			t.Fatalf("swap digest %v != baseline %s", swapped["environmentDigest"], beforeImport)
		}
		python := config.PythonExecutableInVenv(layout.VenvDir())
		probe := exec.CommandContext(t.Context(), python, "-E", "-c",
			"import auto_mas_demo_plugin, pathlib; assert pathlib.Path(auto_mas_demo_plugin.__cached__).is_file()")
		if out, err := probe.CombinedOutput(); err != nil {
			t.Fatalf("real installed plugin import did not write bytecode: %v: %s", err, out)
		}
		afterImport, err := uv.EnvironmentDigest(t.Context(), layout, layout.VenvDir(), nil)
		if err != nil || afterImport != beforeImport {
			t.Fatalf("real Python bytecode changed the baseline digest: %v", err)
		}
		if err := os.Mkdir(filepath.Join(dataRoot, "config"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dataRoot, "config", "frontend_config.json"), []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
		if details := run("verify-takeover"); details["nextStage"] != "verifying_boot" {
			t.Fatalf("moved source or venv failed takeover: %v", details)
		}
		if details := run("swap"); details["nextStage"] != "verifying_boot" {
			t.Fatalf("swap replay rejected later frontend save: %v", details)
		}
		record["stage"] = "rolling_back"
		if details := run("recover"); details["recoveryResult"] != "restored_previous" || details["skippedCommit"] != targetCommit {
			t.Fatalf("matched environment and source were not recovered: %v", details)
		}
		if _, err := os.Stat(filepath.Join(layout.VenvDir(), uv.ManagedPluginsMarker)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("old M5 environment unexpectedly marked as managed: %v", err)
		}
	})

	// 3. 重写 solver-input.json 新增待装插件（基线与源不变）→ Prepare 与 Verify 均必须拒绝复用旧锁。
	var uvErr *uv.Error
	rewritten := input
	rewritten.Requirements = append(append([]string(nil), input.Requirements...), "auto-mas-extra-plugin==1.0.0")
	writeTestSolverInput(t, layout, rewritten)
	if _, err := service.Prepare(context.Background(), uv.CandidatePrepareRequest{OperationID: opID}); !errors.As(err, &uvErr) || uvErr.Code() != protocol.CodeCandidateVerifyFailed {
		t.Fatalf("Prepare() after solver-input rewrite = %v, want CANDIDATE_VERIFY_FAILED", err)
	}
	if _, err := service.Verify(context.Background(), uv.CandidateVerifyRequest{OperationID: opID}); !errors.As(err, &uvErr) || uvErr.Code() != protocol.CodeCandidateVerifyFailed {
		t.Fatalf("Verify() after solver-input rewrite = %v, want CANDIDATE_VERIFY_FAILED", err)
	}
	writeTestSolverInput(t, layout, input)

	// 其他系统或架构上的依赖冲突不应阻断本次目标。即使运行器不同也以交接声明为准。
	for i, p := range []struct{ target, system, machine string }{
		{"win32-x64", "win32", "AMD64"},
		{"linux-x64", "linux", "x86_64"},
		{"linux-arm64", "linux", "aarch64"},
	} {
		scoped := input
		scoped.OperationID = fmt.Sprintf("01K9T7V000A1B2C3D4E5F6G7H%d", i)
		scoped.StagedSourceDir = ""
		scoped.Target.Platform = p.target
		scoped.Sources = input.Sources[1:]
		scoped.HostDependencies = []string{
			hostSdistName + "==0.9.54",
			fmt.Sprintf("%s==0.9.55; sys_platform != '%s' or platform_machine != '%s'", hostSdistName, p.system, p.machine),
		}
		writeTestSolverInput(t, layout, scoped)
		if _, err := service.Solve(t.Context(), uv.CandidateSolveRequest{OperationID: scoped.OperationID}); err != nil {
			t.Errorf("Solve(%s) with conflict outside target: %v", p.target, err)
		}
	}

	// 4. 可跨平台求解，但 Prepare 必须拒绝与本机不匹配的平台，不能留下候选环境。
	wrongPlatInput := input
	wrongPlatInput.OperationID = opWrongPlat
	wrongPlatInput.StagedSourceDir = ""
	wrongPlatInput.Target.Platform = mismatchedTargetPlatform()
	wrongPlatInput.Sources = []uv.SolverSource{{Key: "mirror-good", SimpleURL: server.URL + "/good/simple"}}
	writeTestSolverInput(t, layout, wrongPlatInput)
	if _, err := service.Solve(context.Background(), uv.CandidateSolveRequest{OperationID: opWrongPlat}); err != nil {
		t.Fatalf("Solve() for platform mismatch setup failed: %v", err)
	}
	if _, err := service.Prepare(context.Background(), uv.CandidatePrepareRequest{OperationID: opWrongPlat}); !errors.As(err, &uvErr) || uvErr.Code() != protocol.CodeCandidateVerifyFailed {
		t.Fatalf("Prepare() with mismatched target platform = %v, want CANDIDATE_VERIFY_FAILED", err)
	}
	wrongPlatVenv, _ := layout.CandidateVenvDir(opWrongPlat)
	if _, statErr := os.Stat(wrongPlatVenv); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("platform-mismatched candidate venv was not cleaned up: %v", statErr)
	}

	// 5. 注入额外未锁定 .dist-info → Verify 拒绝。
	candVenvFull := filepath.Join(layout.AppRoot(), filepath.FromSlash(prepRes.VenvDir))
	sitePackages := filepath.Join(candVenvFull, "Lib", "site-packages")
	if runtime.GOOS != "windows" {
		sitePackages = filepath.Join(candVenvFull, "lib", "python3.12", "site-packages")
	}
	rogueDir := filepath.Join(sitePackages, "rogue_pkg-0.0.1.dist-info")
	if err := os.MkdirAll(rogueDir, 0o700); err != nil {
		t.Fatalf("mkdir rogue dist-info: %v", err)
	}
	if err := os.WriteFile(filepath.Join(rogueDir, "METADATA"), []byte("Metadata-Version: 2.1\nName: rogue-pkg\nVersion: 0.0.1\n\n"), 0o600); err != nil {
		t.Fatalf("write rogue metadata: %v", err)
	}
	if _, err := service.Verify(context.Background(), uv.CandidateVerifyRequest{OperationID: opID}); !errors.As(err, &uvErr) || uvErr.Code() != protocol.CodeCandidateVerifyFailed {
		t.Fatalf("Verify() with rogue package = %v, want CANDIDATE_VERIFY_FAILED", err)
	}
	_ = os.RemoveAll(rogueDir)

	// 6. 篡改候选 venv 中已安装文件字节 → Verify 立即失败。
	if err := os.WriteFile(filepath.Join(sitePackages, "auto_mas_demo_plugin", "__init__.py"), []byte("def main():\n    return 2\n"), 0o600); err != nil {
		t.Fatalf("tamper installed file: %v", err)
	}
	if _, err := service.Verify(context.Background(), uv.CandidateVerifyRequest{OperationID: opID}); !errors.As(err, &uvErr) || uvErr.Code() != protocol.CodeCandidateVerifyFailed {
		t.Fatalf("Verify() after tampering = %v, want CANDIDATE_VERIFY_FAILED", err)
	}

	// 7. 源上同版本替换 wheel 字节 + 清空 uv cache → 真实 uv sync --frozen 拒绝安装，受管清理失败候选，保留现役环境。
	_ = os.RemoveAll(layout.UVCacheDir())
	serveTampered.Store(true)
	if _, err := service.Prepare(context.Background(), uv.CandidatePrepareRequest{OperationID: opID}); err == nil {
		t.Fatalf("real uv Prepare() with tampered same-version wheel succeeded, want failure")
	}
	if _, statErr := os.Stat(candVenvFull); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("failed candidate venv was not cleaned up: %v", statErr)
	}
	if got, readErr := os.ReadFile(activeSentinel); readErr != nil || string(got) != "intact" {
		t.Fatalf("active venv modified: %q, err=%v", string(got), readErr)
	}

	// 8. 真实 uv 确定无解：排除全部可用版本（0.1.3 与 0.1.4）→ 稳定分类为 DEPENDENCY_UNSOLVABLE 且不修改现役环境。
	unsolvableInput := input
	unsolvableInput.OperationID = opUnsolvable
	unsolvableInput.StagedSourceDir = ""
	unsolvableInput.Sources = []uv.SolverSource{{Key: "mirror-good", SimpleURL: server.URL + "/good/simple"}}
	unsolvableInput.ExcludedVersions = map[string][]string{pkgName: {"0.1.3", "0.1.4"}}
	writeTestSolverInput(t, layout, unsolvableInput)
	if _, err := service.Solve(context.Background(), uv.CandidateSolveRequest{OperationID: opUnsolvable}); !errors.As(err, &uvErr) || uvErr.Code() != protocol.CodeDependencyUnsolvable {
		t.Fatalf("real uv unsolvable Solve() = %v, want DEPENDENCY_UNSOLVABLE", err)
	}
	if got, readErr := os.ReadFile(activeSentinel); readErr != nil || string(got) != "intact" {
		t.Fatalf("active venv modified after unsolvable solve: %q, err=%v", string(got), readErr)
	}
}

func writeHandoffRepo(t *testing.T, dir, sdk, content string) string {
	t.Helper()
	repo, err := git.PlainInit(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	tree, err := repo.Worktree()
	if err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{
		"main.py":                              content,
		"plugins/auto_mas_core/pyproject.toml": "[project]\nname = 'auto-mas-core'\nversion = '" + sdk + "'\n",
		"plugins/auto_mas_core/src/auto_mas_core/__init__.py": "# Core SDK\n",
	} {
		target := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := tree.Add(name); err != nil {
			t.Fatal(err)
		}
	}
	head, err := tree.Commit(content, &git.CommitOptions{Author: &object.Signature{Name: "T08 Test", Email: "test@example.invalid", When: time.Now()}})
	if err != nil {
		t.Fatal(err)
	}
	return head.String()
}
