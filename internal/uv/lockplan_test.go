package uv

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestPlanLock_RealDevLockTotalsWindowsArtifacts 用 upstream/dev@cca4ac486 的真实锁证明规划器
// 只计入 Windows 可安装制品：darwin / linux 专属包被排除，每项都带 sha256 与大小，总量落在实测区间。
func TestPlanLock_RealDevLockTotalsWindowsArtifacts(t *testing.T) {
	t.Parallel()

	lock := readLockFixture(t, "dev-cca4ac486.lock")
	plan, err := windowsTestPlanLock(lock, PythonVersion{Major: 3, Minor: 12, Patch: 13})
	if err != nil {
		t.Fatalf("windowsTestPlanLock() error = %v", err)
	}
	names := make(map[string]LockArtifact, len(plan.Items))
	for _, item := range plan.Items {
		if item.Size <= 0 || len(item.SHA256) != 64 || item.Path == "" || strings.HasPrefix(item.Path, "/") {
			t.Errorf("artifact %+v is incomplete", item)
		}
		names[item.Package] = item
	}
	for _, excluded := range []string{"pyobjc-core", "pyobjc-framework-quartz", "rubicon-objc", "python-xlib", "python3-xlib", "evdev", "pytest", "auto-mas"} {
		if _, ok := names[excluded]; ok {
			t.Errorf("%s is planned, want excluded on windows", excluded)
		}
	}
	for _, required := range []string{"opencv-python", "numpy", "pywin32", "keyboard", "socksio", "colorama", "maafw"} {
		if _, ok := names[required]; !ok {
			t.Errorf("%s is missing from the plan", required)
		}
	}
	if item := names["opencv-python"]; !strings.HasSuffix(item.Path, "win_amd64.whl") || item.Size < 30_000_000 {
		t.Errorf("opencv-python artifact = %+v, want the win_amd64 wheel", item)
	}
	if item := names["pywin32"]; !strings.Contains(item.Path, "cp312") || !strings.HasSuffix(item.Path, "win_amd64.whl") {
		t.Errorf("pywin32 artifact = %+v, want the cp312 win_amd64 wheel", item)
	}
	if plan.TotalBytes < 130_000_000 || plan.TotalBytes > 152_000_000 {
		t.Errorf("TotalBytes = %d, want within the measured 130~152 MB window", plan.TotalBytes)
	}
	if plan.Largest.Package != "opencv-python" {
		t.Errorf("Largest = %+v, want opencv-python", plan.Largest)
	}
	if plan.Skipped != 0 {
		t.Errorf("Skipped = %d, want 0 for the dev lock", plan.Skipped)
	}
}

// TestPlanLock_UnknownMarkerCountsAsReachable 锁定失败关闭方向：求值不了的 marker 按可达处理并计数，只会高估。
func TestPlanLock_UnknownMarkerCountsAsReachable(t *testing.T) {
	t.Parallel()

	lock := lockHeader() + `
[[package]]
name = "root"
version = "0.0.1"
source = { virtual = "." }
dependencies = [
    { name = "alpha", marker = "platform_flavor == 'exotic'" },
    { name = "beta", marker = "sys_platform == 'darwin'" },
]

[[package]]
name = "alpha"
version = "1.0.0"
source = { registry = "https://pypi.org/simple" }
wheels = [
    { url = "https://files.pythonhosted.org/packages/aa/alpha-1.0.0-py3-none-any.whl", hash = "sha256:` + strings.Repeat("a", 64) + `", size = 10 },
]

[[package]]
name = "beta"
version = "1.0.0"
source = { registry = "https://pypi.org/simple" }
wheels = [
    { url = "https://files.pythonhosted.org/packages/bb/beta-1.0.0-py3-none-any.whl", hash = "sha256:` + strings.Repeat("b", 64) + `", size = 20 },
]
`
	plan, err := windowsTestPlanLock(lock, PythonVersion{Major: 3, Minor: 12, Patch: 13})
	if err != nil {
		t.Fatalf("windowsTestPlanLock() error = %v", err)
	}
	if len(plan.Items) != 1 || plan.Items[0].Package != "alpha" {
		t.Fatalf("Items = %+v, want only alpha", plan.Items)
	}
	if plan.Skipped != 1 {
		t.Errorf("Skipped = %d, want 1", plan.Skipped)
	}
	if plan.TotalBytes != 10 {
		t.Errorf("TotalBytes = %d, want 10", plan.TotalBytes)
	}
	if plan.Items[0].Path != "aa/alpha-1.0.0-py3-none-any.whl" {
		t.Errorf("Path = %q, want PyPI relative path", plan.Items[0].Path)
	}
}

// TestPlanLock_ExtrasPullOptionalDependencies 锁定 extra 边会把目标包对应的 optional-dependencies 一并规划进来。
func TestPlanLock_ExtrasPullOptionalDependencies(t *testing.T) {
	t.Parallel()

	lock := lockHeader() + `
[[package]]
name = "root"
version = "0.0.1"
source = { virtual = "." }
dependencies = [
    { name = "client", extra = ["socks"] },
]

[[package]]
name = "client"
version = "1.0.0"
source = { registry = "https://pypi.org/simple" }
wheels = [
    { url = "https://files.pythonhosted.org/packages/cc/client-1.0.0-py3-none-any.whl", hash = "sha256:` + strings.Repeat("c", 64) + `", size = 30 },
]

[package.optional-dependencies]
socks = [
    { name = "socksio" },
]
http2 = [
    { name = "h2" },
]

[[package]]
name = "socksio"
version = "1.0.0"
source = { registry = "https://pypi.org/simple" }
wheels = [
    { url = "https://files.pythonhosted.org/packages/dd/socksio-1.0.0-py3-none-any.whl", hash = "sha256:` + strings.Repeat("d", 64) + `", size = 40 },
]

[[package]]
name = "h2"
version = "1.0.0"
source = { registry = "https://pypi.org/simple" }
wheels = [
    { url = "https://files.pythonhosted.org/packages/ee/h2-1.0.0-py3-none-any.whl", hash = "sha256:` + strings.Repeat("e", 64) + `", size = 50 },
]
`
	plan, err := windowsTestPlanLock(lock, PythonVersion{Major: 3, Minor: 12, Patch: 13})
	if err != nil {
		t.Fatalf("windowsTestPlanLock() error = %v", err)
	}
	got := make(map[string]bool, len(plan.Items))
	for _, item := range plan.Items {
		got[item.Package] = true
	}
	if !got["client"] || !got["socksio"] || got["h2"] {
		t.Errorf("planned packages = %v, want client + socksio without h2", got)
	}
	if plan.TotalBytes != 70 {
		t.Errorf("TotalBytes = %d, want 70", plan.TotalBytes)
	}
}

// TestPlanLock_WheelSelection 锁定本平台 wheel 的优先级：cp312 > abi3 > py3 win_amd64 > none-any > sdist。
func TestPlanLock_WheelSelection(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		files []string
		want  string
	}{
		{"cp312 beats abi3", []string{"x-1-cp37-abi3-win_amd64.whl", "x-1-cp312-cp312-win_amd64.whl", "x-1-py3-none-any.whl"}, "x-1-cp312-cp312-win_amd64.whl"},
		{"abi3 beats any", []string{"x-1-py3-none-any.whl", "x-1-cp37-abi3-win_amd64.whl"}, "x-1-cp37-abi3-win_amd64.whl"},
		{"compressed tags", []string{"x-1-py2.py3-none-any.whl"}, "x-1-py2.py3-none-any.whl"},
		{"ignore other platforms", []string{"x-1-cp312-cp312-manylinux_2_17_x86_64.whl", "x-1-cp312-cp312-macosx_11_0_arm64.whl", "x-1-py3-none-any.whl"}, "x-1-py3-none-any.whl"},
		{"ignore other pythons", []string{"x-1-cp311-cp311-win_amd64.whl", "x-1-cp313-cp313-win_amd64.whl", "x-1-py3-none-win_amd64.whl"}, "x-1-py3-none-win_amd64.whl"},
		{"ignore win32", []string{"x-1-cp312-cp312-win32.whl", "x-1-py3-none-any.whl"}, "x-1-py3-none-any.whl"},
		{"sdist fallback", []string{"x-1-cp311-cp311-win_amd64.whl"}, "x-1.tar.gz"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			var builder strings.Builder
			builder.WriteString(lockHeader())
			builder.WriteString("\n[[package]]\nname = \"root\"\nversion = \"0.0.1\"\nsource = { virtual = \".\" }\ndependencies = [\n    { name = \"x\" },\n]\n\n")
			builder.WriteString("[[package]]\nname = \"x\"\nversion = \"1\"\nsource = { registry = \"https://pypi.org/simple\" }\n")
			builder.WriteString("sdist = { url = \"https://files.pythonhosted.org/packages/sd/x-1.tar.gz\", hash = \"sha256:" + strings.Repeat("c", 64) + "\", size = 5 }\nwheels = [\n")
			for _, file := range test.files {
				builder.WriteString("    { url = \"https://files.pythonhosted.org/packages/wh/" + file + "\", hash = \"sha256:" + strings.Repeat("d", 64) + "\", size = 7 },\n")
			}
			builder.WriteString("]\n")
			plan, err := windowsTestPlanLock(builder.String(), PythonVersion{Major: 3, Minor: 12, Patch: 13})
			if err != nil {
				t.Fatalf("windowsTestPlanLock() error = %v", err)
			}
			if len(plan.Items) != 1 {
				t.Fatalf("Items = %+v, want one", plan.Items)
			}
			if got := filepath.Base(plan.Items[0].Path); got != test.want {
				t.Errorf("selected %q, want %q", got, test.want)
			}
		})
	}
}

// TestPlanLock_RejectsUnparsableLock 锁定解析失败返回 error，由调用方降级为无总量。
func TestPlanLock_RejectsUnparsableLock(t *testing.T) {
	t.Parallel()

	version := PythonVersion{Major: 3, Minor: 12, Patch: 13}
	if _, err := windowsTestPlanLock("this is not toml = = =", version); err == nil {
		t.Fatal("windowsTestPlanLock(garbage) error = nil, want error")
	}
	if _, err := windowsTestPlanLock("version = 1\n", version); err == nil {
		t.Fatal("windowsTestPlanLock(no root) error = nil, want error")
	}
}

func TestPlanLock_DarwinDeploymentTarget(t *testing.T) {
	lock := lockHeader() + `
[[package]]
name = "root"
source = { virtual = "." }
	dependencies = [
	    { name = "fixture", marker = "sys_platform == 'darwin' and platform_machine == 'arm64' and platform_release >= '24'" },
	    { name = "intel-only", marker = "platform_machine == 'x86_64'" },
	]

[[package]]
name = "fixture"
wheels = [
    { url = "https://files.pythonhosted.org/packages/fixture-1-cp312-cp312-macosx_99_0_arm64.whl", hash = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", size = 200 },
    { url = "https://files.pythonhosted.org/packages/fixture-1-cp312-cp312-macosx_11_0_universal2.whl", hash = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", size = 100 },
]

[[package]]
name = "intel-only"
wheels = [
    { url = "https://files.pythonhosted.org/packages/intel_only-1-py3-none-any.whl", hash = "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc", size = 300 },
]
`
	plan, err := planLockFor(lock, PythonVersion{Major: 3, Minor: 12, Patch: 13}, wheelTarget{
		goos: "darwin", goarch: "arm64", macOS: macOSVersion{major: 15}, kernelRelease: "24.6.0",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Items) != 1 || plan.Items[0].Path != "fixture-1-cp312-cp312-macosx_11_0_universal2.whl" || plan.TotalBytes != 100 {
		t.Fatalf("plan = %+v, want only the compatible universal2 wheel (100 bytes)", plan)
	}
}

func TestPlanLock_DarwinWheelCompatibility(t *testing.T) {
	for _, test := range []struct {
		name, arch, tag string
		version         macOSVersion
		want            bool
	}{
		{name: "arm64", arch: "arm64", tag: "macosx_15_0_arm64", version: macOSVersion{major: 15}, want: true},
		{name: "intel", arch: "amd64", tag: "macosx_15_0_x86_64", version: macOSVersion{major: 15}, want: true},
		{name: "intel excludes arm64", arch: "amd64", tag: "macosx_15_0_arm64", version: macOSVersion{major: 15}},
		{name: "arm64 excludes intel", arch: "arm64", tag: "macosx_15_0_x86_64", version: macOSVersion{major: 15}},
		{name: "arm64 universal2", arch: "arm64", tag: "macosx_10_9_universal2", version: macOSVersion{major: 15}, want: true},
		{name: "intel universal2", arch: "amd64", tag: "macosx_10_9_universal2", version: macOSVersion{major: 15}, want: true},
		{name: "future universal2", arch: "arm64", tag: "macosx_26_0_universal2", version: macOSVersion{major: 15}},
		{name: "macos 26", arch: "arm64", tag: "macosx_26_0_universal2", version: macOSVersion{major: 26}, want: true},
		{name: "malformed target", arch: "arm64", tag: "macosx_wrong_0_arm64", version: macOSVersion{major: 15}},
		{name: "noncanonical minor", arch: "arm64", tag: "macosx_15_1_arm64", version: macOSVersion{major: 15, minor: 7}},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := matchesMacOSWheel(test.tag, wheelTarget{goos: "darwin", goarch: test.arch, macOS: test.version}); got != test.want {
				t.Fatalf("targetWheelPlatform(%q, %s) = %v, want %v", test.tag, test.arch, got, test.want)
			}
		})
	}
}

func TestPlanLock_DarwinUnresolvedSelection(t *testing.T) {
	target := wheelTarget{goos: "darwin", goarch: "arm64", macOS: macOSVersion{major: 15}}
	version := PythonVersion{Major: 3, Minor: 12, Patch: 13}
	for _, test := range []struct {
		name, marker, wheels, extra string
	}{
		{name: "unknown marker", marker: `, marker = "platform_release >= '24'"`},
		{name: "missing exact revision", marker: `, version = "2"`},
		{name: "duplicate revision", extra: "[[package]]\nname = \"fixture\"\nversion = \"2\""},
		{name: "no matching artifact", wheels: `
    { url = "https://files.pythonhosted.org/packages/fixture-1-py3-none-macosx_26_0_arm64.whl", hash = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", size = 200 },
`},
		{name: "tied identical score wheels", wheels: `
    { url = "https://files.pythonhosted.org/packages/a/fixture-1-py3-none-macosx_11_0_arm64.whl", hash = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", size = 200 },
    { url = "https://files.pythonhosted.org/packages/b/fixture-1-py3-none-macosx_11_0_arm64.whl", hash = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", size = 100 },
`},
	} {
		t.Run(test.name, func(t *testing.T) {
			lock := lockHeader() + `
[[package]]
name = "root"
source = { virtual = "." }
dependencies = [{ name = "fixture"` + test.marker + ` }]

[[package]]
name = "fixture"
wheels = [` + test.wheels + `]
` + test.extra
			if plan, err := planLockFor(lock, version, target); err == nil || len(plan.Items) != 0 || plan.TotalBytes != 0 {
				t.Fatalf("plan = %+v, error = %v, want no estimate", plan, err)
			}
		})
	}
}

func TestPlanLock_DarwinPrefersNewerDeploymentTargetThenNativeArch(t *testing.T) {
	target := wheelTarget{goos: "darwin", goarch: "arm64", macOS: macOSVersion{major: 15}}
	version := PythonVersion{Major: 3, Minor: 12, Patch: 13}
	lock := lockHeader() + `
[[package]]
name = "root"
source = { virtual = "." }
dependencies = [{ name = "same-sdk-native" }, { name = "newer-universal" }, { name = "multi-sdk" }]

[[package]]
name = "same-sdk-native"
wheels = [
    { url = "https://files.pythonhosted.org/packages/same_sdk_native-1-cp312-cp312-macosx_11_0_universal2.whl", hash = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", size = 100 },
    { url = "https://files.pythonhosted.org/packages/same_sdk_native-1-cp312-cp312-macosx_11_0_arm64.whl", hash = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", size = 200 },
]

[[package]]
name = "newer-universal"
wheels = [
    { url = "https://files.pythonhosted.org/packages/newer_universal-1-cp312-cp312-macosx_11_0_arm64.whl", hash = "sha256:1111111111111111111111111111111111111111111111111111111111111111", size = 150 },
    { url = "https://files.pythonhosted.org/packages/newer_universal-1-cp312-cp312-macosx_14_0_universal2.whl", hash = "sha256:2222222222222222222222222222222222222222222222222222222222222222", size = 250 },
]

[[package]]
name = "multi-sdk"
wheels = [
    { url = "https://files.pythonhosted.org/packages/multi_sdk-1-cp312-cp312-macosx_11_0_arm64.whl", hash = "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc", size = 300 },
    { url = "https://files.pythonhosted.org/packages/multi_sdk-1-cp312-cp312-macosx_14_0_arm64.whl", hash = "sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd", size = 400 },
    { url = "https://files.pythonhosted.org/packages/multi_sdk-1-cp312-cp312-macosx_26_0_arm64.whl", hash = "sha256:eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee", size = 500 },
]
`
	plan, err := planLockFor(lock, version, target)
	if err != nil {
		t.Fatalf("planLockFor() error = %v", err)
	}
	if len(plan.Items) != 3 || plan.TotalBytes != 850 {
		t.Fatalf("plan = %+v, want 3 items totaling 850 bytes", plan)
	}
	if plan.Items[0].Path != "multi_sdk-1-cp312-cp312-macosx_14_0_arm64.whl" ||
		plan.Items[1].Path != "newer_universal-1-cp312-cp312-macosx_14_0_universal2.whl" ||
		plan.Items[2].Path != "same_sdk_native-1-cp312-cp312-macosx_11_0_arm64.whl" {
		t.Fatalf("selected items = %+v, want macosx_14_0_arm64, macosx_14_0_universal2, macosx_11_0_arm64", plan.Items)
	}
}

func lockHeader() string {
	return "version = 1\nrevision = 3\nrequires-python = \"==3.12.*\"\n"
}

func readLockFixture(t *testing.T, name string) string {
	t.Helper()

	content, err := os.ReadFile(filepath.Join("testdata", "uvlock", name))
	if err != nil {
		t.Fatalf("read lock fixture %s: %v", name, err)
	}
	return string(content)
}

func windowsTestPlanLock(lock string, version PythonVersion) (LockPlan, error) {
	return planLockFor(lock, version, wheelTarget{goos: "windows", goarch: "amd64"})
}

func TestLinuxPlanLock_GlibcAndPlatformPriority(t *testing.T) {
	for _, arch := range []string{"amd64", "arm64"} {
		t.Run(arch, func(t *testing.T) {
			machine := "x86_64"
			if arch == "arm64" {
				machine = "aarch64"
			}
			for _, tc := range []struct {
				name string
				tags []string
				want string
			}{
				{name: "reject newer glibc", tags: []string{"manylinux_2_40_", "manylinux_2_28_"}, want: "manylinux_2_28_"},
				{name: "prefer highest compatible glibc", tags: []string{"manylinux_2_17_", "linux_", "manylinux_2_39_", "manylinux_2_28_"}, want: "manylinux_2_39_"},
				{name: "legacy alias", tags: []string{"manylinux2014_", "manylinux_2_28_"}, want: "manylinux_2_28_"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					var lock strings.Builder
					lock.WriteString(lockHeader())
					lock.WriteString("\n[[package]]\nname=\"root\"\nversion=\"1\"\nsource={virtual=\".\"}\ndependencies=[{name=\"x\"}]\n\n[[package]]\nname=\"x\"\nversion=\"1\"\nsource={registry=\"https://pypi.org/simple\"}\nwheels=[\n")
					for _, tag := range tc.tags {
						fmt.Fprintf(&lock, "{url=\"https://files.pythonhosted.org/packages/x-1-cp312-cp312-%s%s.whl\",hash=\"sha256:%s\",size=7},\n", tag, machine, strings.Repeat("d", 64))
					}
					lock.WriteString("]\n")
					plan, err := planLockFor(lock.String(), PythonVersion{Major: 3, Minor: 12, Patch: 13}, wheelTarget{goos: "linux", goarch: arch})
					want := "x-1-cp312-cp312-" + tc.want + machine + ".whl"
					if err != nil || len(plan.Items) != 1 {
						t.Fatalf("got %+v, %v, want one wheel", plan, err)
					}
					if got := filepath.Base(plan.Items[0].Path); got != want {
						t.Fatalf("got %q, want %q", got, want)
					}
				})
			}
		})
	}
}

func TestPlanLock_BundledWheelPreservesRemoteProgress(t *testing.T) {
	// 真实回环用例的 HTML 索引没有大小，使用完整的 PyPI 元数据独立验证下载总量。
	prefix := "file:///C:/app/runtime/bootstrap-cache/wheels/"
	lock := lockHeader() + `
[[package]]
name = 'root'
version = '1'
source = { virtual = '.' }
dependencies = [{name = 'a'}, {name = 'b'}]

[[package]]
name = 'a'
version = '1'
source = {registry = 'https://pypi.org/simple'}
wheels = [{url = 'PREFIXa-1-py3-none-any.whl', hash = 'sha256:DIGEST', size = 15}]

[[package]]
name = 'b'
version = '1'
source = {registry = 'https://pypi.org/simple'}
wheels = [{url = 'https://files.pythonhosted.org/packages/b-1-py3-none-any.whl', hash = 'sha256:DIGEST', size = 9}]
`
	lock = strings.NewReplacer("PREFIX", prefix, "DIGEST", strings.Repeat("5", 64)).Replace(lock)
	version := PythonVersion{Major: 3, Minor: 12, Patch: 13}
	if _, err := PlanLock(lock, version); err == nil {
		t.Fatal("unrelated project accepted a local wheel")
	}
	plan, err := planLock(lock, version, prefix)
	if err != nil || len(plan.Items) != 1 || plan.Items[0].Package != "b" || plan.TotalBytes != 9 {
		t.Fatalf("unexpected relay plan: %+v, %v", plan, err)
	}
}
