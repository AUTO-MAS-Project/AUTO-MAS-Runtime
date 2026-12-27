package uv

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/mirror"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/relay"
)

func TestPython_ReadAndValidateSpec(t *testing.T) {
	projectDir := t.TempDir()
	writePythonProject(t, projectDir, "3.12.10\n", "[project]\nrequires-python = \">=3.12,<3.13\"\n")

	root := t.TempDir()
	layout, err := config.NewLayout(root, filepath.Dir(root))
	if err != nil {
		t.Fatalf("NewLayout() error = %v", err)
	}
	service, err := NewPythonService(layout, &fakePythonRunner{})
	if err != nil {
		t.Fatalf("NewPythonService() error = %v", err)
	}

	spec, err := service.ReadSpec(context.Background(), projectDir)
	if err != nil {
		t.Fatalf("ReadSpec() error = %v", err)
	}
	if got, want := spec.Version.String(), "3.12.10"; got != want {
		t.Fatalf("ReadSpec() version = %q, want %q", got, want)
	}
	if got, want := spec.RequiresPython, ">=3.12,<3.13"; got != want {
		t.Fatalf("ReadSpec() requires-python = %q, want %q", got, want)
	}

	writePythonProject(t, projectDir, "3.12\n", "[project]\nrequires-python = \">=3.12\"\n")
	_, err = service.ReadSpec(context.Background(), projectDir)
	assertPythonCode(t, err, protocol.CodePythonVersionInvalid)
}

func TestPython_RequiresPythonCompatibility(t *testing.T) {
	tests := []struct {
		name     string
		requires string
		wantCode protocol.Code
	}{
		{name: "compatible range", requires: ">=3.12,<3.13"},
		{name: "compatible wildcard", requires: "==3.12.*"},
		{name: "incompatible upper bound", requires: ">=3.13", wantCode: protocol.CodePythonVersionIncompatible},
		{name: "invalid requirement", requires: ">=3.12,", wantCode: protocol.CodePythonVersionIncompatible},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			projectDir := t.TempDir()
			writePythonProject(t, projectDir, "3.12.10", "[project]\nrequires-python = \""+test.requires+"\"\n")
			root := t.TempDir()
			layout, err := config.NewLayout(root, filepath.Dir(root))
			if err != nil {
				t.Fatalf("NewLayout() error = %v", err)
			}
			service, err := NewPythonService(layout, &fakePythonRunner{})
			if err != nil {
				t.Fatalf("NewPythonService() error = %v", err)
			}
			_, err = service.ReadSpec(context.Background(), projectDir)
			if test.wantCode == "" {
				if err != nil {
					t.Fatalf("ReadSpec() error = %v", err)
				}
				return
			}
			assertPythonCode(t, err, test.wantCode)
		})
	}
}

func TestPython_CompatibleReleaseSpecifiers(t *testing.T) {
	tests := []struct {
		name      string
		version   PythonVersion
		requires  string
		wantMatch bool
	}{
		{
			name:      "two components retain the major prefix",
			version:   PythonVersion{Major: 3, Minor: 99, Patch: 1},
			requires:  "~=3.12",
			wantMatch: true,
		},
		{
			name:     "two components reject the next major",
			version:  PythonVersion{Major: 4},
			requires: "~=3.12",
		},
		{
			name:      "three components retain the major minor prefix",
			version:   PythonVersion{Major: 3, Minor: 12, Patch: 99},
			requires:  "~=3.12.0",
			wantMatch: true,
		},
		{
			name:     "three components reject the next minor",
			version:  PythonVersion{Major: 3, Minor: 13},
			requires: "~=3.12.0",
		},
		{
			name:     "one component is invalid",
			version:  PythonVersion{Major: 3, Minor: 12, Patch: 10},
			requires: "~=3",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := requirementMatches(test.version, test.requires)
			if test.wantMatch && err != nil {
				t.Fatalf("requirementMatches(%s, %q) error = %v", test.version.String(), test.requires, err)
			}
			if !test.wantMatch && err == nil {
				t.Fatalf("requirementMatches(%s, %q) error = nil, want mismatch or invalid", test.version.String(), test.requires)
			}
		})
	}
}

func TestPython_ReadRequiresPythonAcceptsTomlKeyForms(t *testing.T) {
	tests := []struct {
		name    string
		content string
	}{
		{
			name:    "quoted table and multiline basic string",
			content: "[\"project\"]\n\"requires-python\" = \"\"\"\n>=3.12,<3.13\n\"\"\" # trailing comment\n",
		},
		{
			name:    "dotted quoted key and literal string",
			content: "project.\"requires-python\" = '>=3.12,<3.13'\n",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			projectDir := t.TempDir()
			writePythonProject(t, projectDir, "3.12.10", test.content)
			root := t.TempDir()
			layout, err := config.NewLayout(root, filepath.Dir(root))
			if err != nil {
				t.Fatalf("NewLayout() error = %v", err)
			}
			service, err := NewPythonService(layout, &fakePythonRunner{})
			if err != nil {
				t.Fatalf("NewPythonService() error = %v", err)
			}
			if _, err := service.ReadSpec(context.Background(), projectDir); err != nil {
				t.Fatalf("ReadSpec() error = %v", err)
			}
		})
	}
}

func TestPython_ReadRequiresPythonRejectsDuplicateTomlKeys(t *testing.T) {
	projectDir := t.TempDir()
	writePythonProject(t, projectDir, "3.12.10", "[project]\nrequires-python = \">=3.12\"\n\"requires-python\" = \">=3.12,<3.13\"\n")
	root := t.TempDir()
	layout, err := config.NewLayout(root, filepath.Dir(root))
	if err != nil {
		t.Fatalf("NewLayout() error = %v", err)
	}
	service, err := NewPythonService(layout, &fakePythonRunner{})
	if err != nil {
		t.Fatalf("NewPythonService() error = %v", err)
	}
	_, err = service.ReadSpec(context.Background(), projectDir)
	assertPythonCode(t, err, protocol.CodePythonVersionIncompatible)
}

func TestPython_ArrayTableIsNotProject(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    string
		wantErr bool
	}{
		{
			name:    "dotted key belongs to array table",
			content: "[[tool.entries]]\nproject.requires-python = \">=3.12,<3.13\"\n",
			wantErr: true,
		},
		{
			name: "ordinary project table after array table",
			content: "[[tool.entries]]\nname = \"example\"\n" +
				"[project]\nrequires-python = \">=3.12,<3.13\"\n",
			want: ">=3.12,<3.13",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := parseProjectRequiresPythonTOML(test.content)
			if test.wantErr {
				if err == nil {
					t.Fatalf("parseProjectRequiresPythonTOML() = %q, nil, want error", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseProjectRequiresPythonTOML() error = %v", err)
			}
			if got != test.want {
				t.Fatalf("parseProjectRequiresPythonTOML() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestPython_SupportCheckScopesUVInventory(t *testing.T) {
	projectDir := t.TempDir()
	writePythonProject(t, projectDir, "3.12.10", "[project]\nrequires-python = \">=3.12,<3.13\"\n")
	root := t.TempDir()
	layout, err := config.NewLayout(root, filepath.Dir(root))
	if err != nil {
		t.Fatalf("NewLayout() error = %v", err)
	}
	runner := &fakePythonRunner{
		listOutput: `[{"version":"3.12.10"}]`,
		findOutput: "C:/runtime/python/3.12.10/python.exe\n",
	}
	service, err := NewPythonService(layout, runner)
	if err != nil {
		t.Fatalf("NewPythonService() error = %v", err)
	}
	if _, err := service.Prepare(t.Context(), PythonRequest{ProjectDir: projectDir}); err != nil {
		t.Fatalf("Prepare() error = %v", err)
	}
	want := []string{
		"python", "list", "3.12.10", "--only-downloads", "--managed-python", "--output-format", "json",
	}
	if got := runner.calls[0].args; !reflect.DeepEqual(got, want) {
		t.Fatalf("support check args = %#v, want %#v", got, want)
	}
	if got := runner.calls[0].options.Environment[uvOfflineEnv]; got != "1" {
		t.Fatalf("support check UV_OFFLINE = %q, want 1", got)
	}
}

func TestPython_SupportCheckPreservesUVExecutionFailure(t *testing.T) {
	projectDir := t.TempDir()
	writePythonProject(t, projectDir, "3.12.10", "[project]\nrequires-python = \">=3.12,<3.13\"\n")
	root := t.TempDir()
	layout, err := config.NewLayout(root, filepath.Dir(root))
	if err != nil {
		t.Fatalf("NewLayout() error = %v", err)
	}
	runner := &fakePythonRunner{
		listResult: UVResult{ExitCode: 2},
		listErr: newError(
			protocol.CodeUVExecFailed,
			protocol.StagePythonCheck,
			"uv 执行失败",
			map[string]any{"exitCode": 2},
			errors.New("python search path inspection failed"),
		),
	}
	service, err := NewPythonService(layout, runner)
	if err != nil {
		t.Fatalf("NewPythonService() error = %v", err)
	}
	_, err = service.Prepare(t.Context(), PythonRequest{ProjectDir: projectDir})
	assertPythonCode(t, err, protocol.CodeUVExecFailed)
}

func TestPython_SupportCheckRejectsMalformedInventory(t *testing.T) {
	projectDir := t.TempDir()
	writePythonProject(t, projectDir, "3.12.10", "[project]\nrequires-python = \">=3.12,<3.13\"\n")
	root := t.TempDir()
	layout, err := config.NewLayout(root, filepath.Dir(root))
	if err != nil {
		t.Fatalf("NewLayout() error = %v", err)
	}
	service, err := NewPythonService(layout, &fakePythonRunner{listOutput: "not-json"})
	if err != nil {
		t.Fatalf("NewPythonService() error = %v", err)
	}
	_, err = service.Prepare(t.Context(), PythonRequest{ProjectDir: projectDir})
	assertPythonCode(t, err, protocol.CodeUVExecFailed)
}

func TestPython_SupportCheckReportsAbsentVersion(t *testing.T) {
	projectDir := t.TempDir()
	writePythonProject(t, projectDir, "3.12.10", "[project]\nrequires-python = \">=3.12,<3.13\"\n")
	root := t.TempDir()
	layout, err := config.NewLayout(root, filepath.Dir(root))
	if err != nil {
		t.Fatalf("NewLayout() error = %v", err)
	}
	service, err := NewPythonService(layout, &fakePythonRunner{listOutput: `[]`})
	if err != nil {
		t.Fatalf("NewPythonService() error = %v", err)
	}
	_, err = service.Prepare(t.Context(), PythonRequest{ProjectDir: projectDir})
	assertPythonCode(t, err, protocol.CodePythonVersionUnsupported)
}

func TestPython_PrepareReusesInstalledInterpreter(t *testing.T) {
	layout := newUVTestLayout(t)
	projectDir := t.TempDir()
	writePythonProject(t, projectDir, "3.12.13", "[project]\nrequires-python = \">=3.12,<3.13\"\n")
	policy, err := mirror.NewPolicy(mirror.PolicySpec{Offline: true})
	if err != nil {
		t.Fatal(err)
	}
	runner := &fakePythonRunner{
		listOutput: `[{"version":"3.12.13"}]`,
		reuseProbe: &fakeRunnerResponse{result: UVResult{Stdout: filepath.Join(layout.PythonDir(), "cpython-3.12.13", "python.exe")}},
		installResults: []fakeRunnerResponse{{
			result: UVResult{ExitCode: 2},
			err:    errors.New("failed to create Python minor version link directory: os error 145"),
		}},
	}
	service, err := NewPythonService(layout, runner)
	if err != nil {
		t.Fatal(err)
	}
	result, err := service.Prepare(t.Context(), PythonRequest{ProjectDir: projectDir, MirrorPolicy: policy})
	if err != nil {
		t.Fatalf("Prepare() error = %v, want success with the installed interpreter", err)
	}
	if got := result.Spec.Version.String(); got != "3.12.13" {
		t.Fatalf("Prepare() version = %q, want 3.12.13", got)
	}
	for _, call := range runner.calls {
		if call.args[1] == "install" {
			t.Fatalf("Prepare() invoked the installer for a usable interpreter: %v", call.args)
		}
	}
}

func TestPython_SolvedLockProbesOnceAndChecksSupportWhenMissing(t *testing.T) {
	layout := newUVTestLayout(t)
	project := t.TempDir()
	writePythonProject(t, project, "3.12.13", "[project]\nrequires-python = \">=3.12,<3.13\"\n")
	runner := &fakePythonRunner{reuseProbe: &fakeRunnerResponse{}, listOutput: "[]"}
	service, err := NewPythonService(layout, runner)
	if err != nil {
		t.Fatal(err)
	}
	req := PythonRequest{ProjectDir: project, fromSolvedLock: true}
	if _, err := service.Prepare(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if len(runner.calls) != 1 || runner.calls[0].args[1] != "find" {
		t.Fatalf("expected just one probe, got %v", runner.calls)
	}
	runner.reuseProbe = nil
	_, err = service.Prepare(t.Context(), req)
	assertPythonCode(t, err, protocol.CodePythonVersionUnsupported)
}

func TestPython_PreparePreservesProbeFailure(t *testing.T) {
	for _, test := range []struct {
		name string
		err  error
	}{
		{name: "canceled", err: context.Canceled},
		{name: "execution failure", err: errors.New("could not start uv")},
	} {
		t.Run(test.name, func(t *testing.T) {
			layout := newUVTestLayout(t)
			projectDir := t.TempDir()
			writePythonProject(t, projectDir, "3.12.13", "[project]\nrequires-python = \">=3.12,<3.13\"\n")
			runner := &fakePythonRunner{
				listOutput: `[{"version":"3.12.13"}]`,
				reuseProbe: &fakeRunnerResponse{err: test.err},
			}
			service, err := NewPythonService(layout, runner)
			if err != nil {
				t.Fatal(err)
			}
			_, err = service.Prepare(t.Context(), PythonRequest{ProjectDir: projectDir})
			if !errors.Is(err, test.err) {
				t.Fatalf("Prepare() error = %v, want %v", err, test.err)
			}
			for _, call := range runner.calls {
				if call.args[1] == "install" {
					t.Fatalf("Prepare() invoked the installer after the probe failed: %v", call.args)
				}
			}
		})
	}
}

func TestPython_InstallArguments(t *testing.T) {
	projectDir := t.TempDir()
	writePythonProject(t, projectDir, "3.12.10", "[project]\nrequires-python = \">=3.12,<3.13\"\n")
	root := t.TempDir()
	layout, err := config.NewLayout(root, filepath.Dir(root))
	if err != nil {
		t.Fatalf("NewLayout() error = %v", err)
	}
	runner := &fakePythonRunner{
		listOutput: `[{"version":"3.12.10"}]`,
		findOutput: "C:/runtime/python/3.12.10/python.exe\n",
	}
	service, err := NewPythonService(layout, runner)
	if err != nil {
		t.Fatalf("NewPythonService() error = %v", err)
	}
	result, err := service.Prepare(context.Background(), PythonRequest{ProjectDir: projectDir})
	if err != nil {
		t.Fatalf("Prepare() error = %v", err)
	}
	if got, want := result.Spec.Version.String(), "3.12.10"; got != want {
		t.Fatalf("Prepare() version = %q, want %q", got, want)
	}
	if got, want := len(runner.calls), 4; got != want {
		t.Fatalf("runner call count = %d, want %d", got, want)
	}
	wantInstall := []string{
		"python", "install", "3.12.10",
		"--managed-python", "--install-dir", layout.PythonDir(), "--no-bin", "--no-registry",
	}
	if !reflect.DeepEqual(runner.calls[2].args, wantInstall) {
		t.Fatalf("install args = %#v, want %#v", runner.calls[2].args, wantInstall)
	}
	if got, want := runner.calls[2].options.PythonInstallDir, layout.PythonDir(); got != want {
		t.Fatalf("install PythonInstallDir = %q, want %q", got, want)
	}
	if got, want := runner.calls[2].options.ProjectEnvDir, layout.VenvDir(); got != want {
		t.Fatalf("install ProjectEnvDir = %q, want %q", got, want)
	}
	if got, want := runner.calls[3].args, []string{
		"python", "find", "3.12.10", "--managed-python", "--no-python-downloads",
	}; !reflect.DeepEqual(got, want) {
		t.Fatalf("find args = %#v, want %#v", got, want)
	}
}

func TestPython_ReinstallArguments(t *testing.T) {
	projectDir := t.TempDir()
	writePythonProject(t, projectDir, "3.12.10", "[project]\nrequires-python = \">=3.12,<3.13\"\n")
	root := t.TempDir()
	layout, err := config.NewLayout(root, filepath.Dir(root))
	if err != nil {
		t.Fatalf("NewLayout() error = %v", err)
	}
	runner := &fakePythonRunner{
		listOutput: `[{"version":"3.12.10"}]`,
		findOutput: "C:/runtime/python/3.12.10/python.exe\n",
		reuseProbe: &fakeRunnerResponse{result: UVResult{Stdout: "C:/runtime/python/3.12.10/python.exe\n"}},
	}
	service, err := NewPythonService(layout, runner)
	if err != nil {
		t.Fatalf("NewPythonService() error = %v", err)
	}
	if _, err := service.Prepare(t.Context(), PythonRequest{ProjectDir: projectDir, Reinstall: true}); err != nil {
		t.Fatalf("Prepare() error = %v", err)
	}
	want := []string{
		"python", "install", "3.12.10",
		"--managed-python", "--install-dir", layout.PythonDir(), "--no-bin", "--no-registry", "--reinstall",
	}
	if got := runner.calls[1].args; !reflect.DeepEqual(got, want) {
		t.Fatalf("reinstall args = %#v, want %#v", got, want)
	}
}

func TestPython_MirrorPolicyRotatesSources(t *testing.T) {
	projectDir := t.TempDir()
	writePythonProject(t, projectDir, "3.12.10", "[project]\nrequires-python = \">=3.12,<3.13\"\n")
	root := t.TempDir()
	layout, err := config.NewLayout(root, filepath.Dir(root))
	if err != nil {
		t.Fatalf("NewLayout() error = %v", err)
	}
	runner := &fakePythonRunner{
		listOutput:     `[{"version":"3.12.10"}]`,
		findOutput:     "C:/runtime/python/3.12.10/python.exe\n",
		installResults: []fakeRunnerResponse{{err: errors.New("first source failed")}, {}},
	}
	service, err := NewPythonService(layout, runner)
	if err != nil {
		t.Fatalf("NewPythonService() error = %v", err)
	}
	service.network = newTestNetworkExecutor(t)
	policy, err := mirror.NewPolicy(mirror.PolicySpec{Preferred: map[mirror.Kind]string{}})
	if err != nil {
		t.Fatalf("NewPolicy() error = %v", err)
	}
	if _, err := service.Prepare(t.Context(), PythonRequest{ProjectDir: projectDir, MirrorPolicy: policy}); err != nil {
		t.Fatalf("Prepare() error = %v", err)
	}
	if got, want := len(runner.calls), 5; got != want {
		t.Fatalf("runner calls = %d, want %d", got, want)
	}
	if got, want := runner.calls[2].options.Environment[uvPythonInstallMirrorEnv],
		"https://releases.astral.sh/github/python-build-standalone/releases/download"; got != want {
		t.Fatalf("first Python mirror = %q, want %q", got, want)
	}
	if got, want := runner.calls[3].options.Environment[uvPythonInstallMirrorEnv],
		"https://gh-proxy.com/https://github.com/astral-sh/python-build-standalone/releases/download"; got != want {
		t.Fatalf("second Python mirror = %q, want %q", got, want)
	}
}

func TestPython_OfflineFailureMapsToNetworkUnavailable(t *testing.T) {
	projectDir := t.TempDir()
	writePythonProject(t, projectDir, "3.12.10", "[project]\nrequires-python = \">=3.12,<3.13\"\n")
	root := t.TempDir()
	layout, err := config.NewLayout(root, filepath.Dir(root))
	if err != nil {
		t.Fatalf("NewLayout() error = %v", err)
	}
	runner := &fakePythonRunner{
		listOutput:     `[{"version":"3.12.10"}]`,
		installResults: []fakeRunnerResponse{{err: errors.New("cache miss")}},
	}
	service, err := NewPythonService(layout, runner)
	if err != nil {
		t.Fatalf("NewPythonService() error = %v", err)
	}
	service.network = newTestNetworkExecutor(t)
	policy, err := mirror.NewPolicy(mirror.PolicySpec{Preferred: map[mirror.Kind]string{}, Offline: true})
	if err != nil {
		t.Fatalf("NewPolicy() error = %v", err)
	}
	_, err = service.Prepare(t.Context(), PythonRequest{ProjectDir: projectDir, MirrorPolicy: policy})
	assertPythonCode(t, err, protocol.CodeNetworkUnavailable)
	if got := runner.calls[2].options.Environment[uvOfflineEnv]; got != "1" {
		t.Fatalf("offline environment = %q, want 1", got)
	}
	if got := runner.calls[2].options.Environment[uvPythonInstallMirrorEnv]; got != "" {
		t.Fatalf("offline Python mirror = %q, want empty", got)
	}
}

type fakePythonCall struct {
	args    []string
	options RunOptions
}

type fakePythonRunner struct {
	listOutput     string
	listResult     UVResult
	listErr        error
	findOutput     string
	reuseProbe     *fakeRunnerResponse
	installResults []fakeRunnerResponse
	calls          []fakePythonCall
}

func (r *fakePythonRunner) Run(_ context.Context, args []string, options RunOptions) (UVResult, error) {
	r.calls = append(r.calls, fakePythonCall{args: append([]string(nil), args...), options: options})
	switch args[1] {
	case "list":
		result := r.listResult
		result.Stdout = r.listOutput
		return result, r.listErr
	case "install":
		if len(r.installResults) == 0 {
			return UVResult{}, nil
		}
		response := r.installResults[0]
		r.installResults = r.installResults[1:]
		return response.result, response.err
	case "find":
		if slices.Contains(args, "--system") {
			if r.reuseProbe != nil {
				return r.reuseProbe.result, r.reuseProbe.err
			}
			return UVResult{ExitCode: 2}, newError(protocol.CodeUVExecFailed, protocol.StagePythonCheck,
				"uv 执行失败", map[string]any{"failureKind": "nonzero_exit"}, errors.New("interpreter unavailable"))
		}
		return UVResult{Stdout: r.findOutput}, nil
	default:
		return UVResult{}, errors.New("unexpected fake uv command")
	}
}

func writePythonProject(t *testing.T, projectDir, version, pyproject string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(projectDir, ".python-version"), []byte(version), 0o600); err != nil {
		t.Fatalf("write .python-version: %v", err)
	}
	if err := os.WriteFile(filepath.Join(projectDir, "pyproject.toml"), []byte(pyproject), 0o600); err != nil {
		t.Fatalf("write pyproject.toml: %v", err)
	}
}

func assertPythonCode(t *testing.T, err error, want protocol.Code) {
	t.Helper()
	if err == nil {
		t.Fatalf("error = nil, want %s", want)
	}
	var structured *Error
	if !errors.As(err, &structured) {
		t.Fatalf("error = %T %v, want *uv.Error", err, err)
	}
	if got := structured.Code(); got != want {
		t.Fatalf("error code = %q, want %q", got, want)
	}
}

// TestPython_ProbePathFromUVJSON 锁定增补 2 C16 的 python 探针路径来源：从 uv 的 JSON 清单里取
// Windows x86_64 该版本的下载 URL，去掉官方 base（github 或 releases.astral.sh）得到相对路径。
func TestPython_ProbePathFromUVJSON(t *testing.T) {
	t.Parallel()

	version := PythonVersion{Major: 3, Minor: 12, Patch: 13}
	tests := []struct {
		name    string
		output  string
		want    string
		wantErr bool
	}{
		{
			name:   "astral default url",
			output: `[{"key":"cpython-3.12.13-windows-x86_64-none","version":"3.12.13","url":"https://releases.astral.sh/github/python-build-standalone/releases/download/20260807/cpython-3.12.13%2B20260807-x86_64-pc-windows-msvc-install_only_stripped.tar.gz","os":"windows","arch":"x86_64"}]`,
			want:   "20260807/cpython-3.12.13%2B20260807-x86_64-pc-windows-msvc-install_only_stripped.tar.gz",
		},
		{
			name:   "github url and other platforms first",
			output: `[{"version":"3.12.13","url":"https://github.com/astral-sh/python-build-standalone/releases/download/20260807/cpython-3.12.13%2B20260807-aarch64-apple-darwin-install_only_stripped.tar.gz","os":"macos","arch":"aarch64"},{"version":"3.12.13","url":"https://github.com/astral-sh/python-build-standalone/releases/download/20260807/cpython-3.12.13%2B20260807-x86_64-pc-windows-msvc-install_only_stripped.tar.gz","os":"windows","arch":"x86_64"}]`,
			want:   "20260807/cpython-3.12.13%2B20260807-x86_64-pc-windows-msvc-install_only_stripped.tar.gz",
		},
		{
			name:    "version missing",
			output:  `[{"version":"3.12.12","url":"https://github.com/astral-sh/python-build-standalone/releases/download/x/y.tar.gz","os":"windows","arch":"x86_64"}]`,
			wantErr: true,
		},
		{
			name:    "foreign base",
			output:  `[{"version":"3.12.13","url":"https://mirror.example/python/20260807/y.tar.gz","os":"windows","arch":"x86_64"}]`,
			wantErr: true,
		},
		{
			name:    "not json",
			output:  `Downloading nothing`,
			wantErr: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			runner := &fakePythonRunner{listOutput: test.output}
			got, err := pythonDownloadPathFor(context.Background(), runner, RunOptions{Stage: protocol.StagePythonInstall}, version, "windows", "amd64")
			if test.wantErr {
				if err == nil {
					t.Fatalf("pythonDownloadPath() = %q, want error", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("pythonDownloadPath() error = %v", err)
			}
			if got != test.want {
				t.Errorf("pythonDownloadPath() = %q, want %q", got, test.want)
			}
			if len(runner.calls) != 1 || runner.calls[0].args[1] != "list" || runner.calls[0].options.Environment[uvOfflineEnv] != "1" {
				t.Errorf("calls = %+v, want one offline python list", runner.calls)
			}
		})
	}
}

// pythonRelayFixture 用假中继工厂与假 runner 搭起 Prepare 的中继路径。
func pythonRelayFixture(t *testing.T, factory *fakeRelayFactory, listOutput string, installResults []fakeRunnerResponse) (*PythonService, *fakePythonRunner, string) {
	t.Helper()
	layout := newUVTestLayout(t)
	projectDir := t.TempDir()
	writePythonProject(t, projectDir, "3.12.13", "[project]\nname = \"auto-mas\"\nrequires-python = \">=3.12,<3.13\"\n")
	runner := &fakePythonRunner{
		listOutput:     listOutput,
		findOutput:     "C:/runtime/python/3.12.13/python.exe",
		installResults: installResults,
	}
	service, err := NewPythonService(layout, runner, WithPythonRelay(factory.start))
	if err != nil {
		t.Fatalf("NewPythonService() error = %v", err)
	}
	return service, runner, projectDir
}

var pythonRelayListOutput = nativePythonListFixture(`[{"version":"3.12.13","url":"https://releases.astral.sh/github/python-build-standalone/releases/download/20260807/cpython-3.12.13%2B20260807-x86_64-pc-windows-msvc-install_only_stripped.tar.gz","os":"windows","arch":"x86_64"}]`)

// TestPython_InstallUsesRelayMirror 锁定增补 2 C17 第 3 条：uv python install 的镜像指向回环中继，
// 只跑一次，环境带 UV_HTTP_TIMEOUT，上游是 python 源的实测顺序，探针目标登记到测速器。
func TestPython_InstallUsesRelayMirror(t *testing.T) {
	t.Parallel()

	session := &fakeRelaySession{baseURL: "http://127.0.0.1:39170", summary: relay.Summary{Files: 1, Bytes: 30, BySource: map[string]int64{"astral": 30}}}
	factory := &fakeRelayFactory{session: session}
	intel := &fakeSourceIntel{}
	layout := newUVTestLayout(t)
	projectDir := t.TempDir()
	writePythonProject(t, projectDir, "3.12.13", "[project]\nname = \"auto-mas\"\nrequires-python = \">=3.12,<3.13\"\n")
	runner := &fakePythonRunner{listOutput: pythonRelayListOutput, findOutput: "C:/runtime/python/3.12.13/python.exe", installResults: []fakeRunnerResponse{{}}}
	service, err := NewPythonService(layout, runner, WithPythonRelay(factory.start), WithPythonIntel(intel))
	if err != nil {
		t.Fatalf("NewPythonService() error = %v", err)
	}
	var seen []relay.Progress
	result, err := service.Prepare(t.Context(), PythonRequest{ProjectDir: projectDir, MirrorPolicy: testMirrorPolicy(t), Progress: func(progress relay.Progress) error {
		seen = append(seen, progress)
		return nil
	}})
	if err != nil {
		t.Fatalf("Prepare() error = %v", err)
	}
	if factory.starts != 1 || session.closed != 1 {
		t.Fatalf("relay starts = %d, closes = %d", factory.starts, session.closed)
	}
	installs := 0
	for _, call := range runner.calls {
		if call.args[1] != "install" {
			continue
		}
		installs++
		if got := call.options.Environment[uvPythonInstallMirrorEnv]; got != "http://127.0.0.1:39170/python" {
			t.Errorf("install mirror = %q, want relay python route", got)
		}
		if got := call.options.Environment[uvHTTPTimeoutEnv]; got != relayUVHTTPTimeoutSeconds {
			t.Errorf("UV_HTTP_TIMEOUT = %q", got)
		}
	}
	if installs != 1 {
		t.Fatalf("installs = %d, want exactly one relayed install", installs)
	}
	python := session.config.Upstreams[relay.RoutePython]
	if len(python) != 3 || python[0].Key != "astral" || python[2].Key != "github" || !strings.HasSuffix(python[2].Base, "/releases/download/") {
		t.Fatalf("python upstreams = %+v", python)
	}
	if target, ok := intel.targets[mirror.KindPython]; !ok || target.Path != "20260807/cpython-3.12.13%2B20260807-x86_64-pc-windows-msvc-install_only_stripped.tar.gz" {
		t.Fatalf("python probe target = %+v", intel.targets)
	}
	if result.Relay == nil || result.Relay.Files != 1 || result.Source != "astral" {
		t.Fatalf("result = %+v, want relay summary attributed to astral", result)
	}
	if session.progress == nil {
		t.Fatal("relay progress callback not wired")
	}
	_ = seen
}

// TestPython_RelayStartFailureFallsBackToRotation 锁定中继起不来时退回既有的逐源环境变量轮换。
func TestPython_RelayStartFailureFallsBackToRotation(t *testing.T) {
	t.Parallel()

	factory := &fakeRelayFactory{err: errors.New("bind failed")}
	service, runner, projectDir := pythonRelayFixture(t, factory, `[{"version":"3.12.13"}]`, []fakeRunnerResponse{{}})
	result, err := service.Prepare(t.Context(), PythonRequest{ProjectDir: projectDir, MirrorPolicy: testMirrorPolicy(t)})
	if err != nil {
		t.Fatalf("Prepare() error = %v", err)
	}
	if factory.starts != 1 || result.Relay != nil {
		t.Fatalf("starts = %d, result = %+v; want legacy rotation without relay summary", factory.starts, result)
	}
	for _, call := range runner.calls {
		if call.args[1] == "install" && strings.HasPrefix(call.options.Environment[uvPythonInstallMirrorEnv], "http://127.0.0.1") {
			t.Fatalf("legacy rotation used the relay mirror: %+v", call.options.Environment)
		}
	}
}

// TestPython_RelayFailuresMapToMirrorExhausted 锁定中继报告文件失败时安装失败映射为 MIRROR_EXHAUSTED。
func TestPython_RelayFailuresMapToMirrorExhausted(t *testing.T) {
	t.Parallel()

	session := &fakeRelaySession{baseURL: "http://127.0.0.1:39170", summary: relay.Summary{Failures: []relay.FileFailure{{Item: "cpython.tar.gz", Attempts: []relay.AttemptOutcome{{Source: "github", Outcome: relay.OutcomeReadTimeout}}}}}}
	service, _, projectDir := pythonRelayFixture(t, &fakeRelayFactory{session: session}, `[{"version":"3.12.13"}]`, []fakeRunnerResponse{{result: UVResult{ExitCode: 1}, err: errors.New("download failed")}})
	_, err := service.Prepare(t.Context(), PythonRequest{ProjectDir: projectDir, MirrorPolicy: testMirrorPolicy(t)})
	var structured *Error
	if !errors.As(err, &structured) || structured.Code() != protocol.CodeMirrorExhausted {
		t.Fatalf("Prepare() error = %v, want MIRROR_EXHAUSTED", err)
	}
	if _, ok := structured.Details()["relay"]; !ok {
		t.Fatalf("details = %#v, want relay summary", structured.Details())
	}
	if session.closed != 1 {
		t.Fatalf("relay closes = %d", session.closed)
	}
}

// fakeSourceIntel 记录登记的探针目标，并返回空的实测结果。
type fakeSourceIntel struct {
	targets map[mirror.Kind]mirror.ProbeTarget
}

func (f *fakeSourceIntel) SetTarget(kind mirror.Kind, target mirror.ProbeTarget) {
	if f.targets == nil {
		f.targets = make(map[mirror.Kind]mirror.ProbeTarget)
	}
	f.targets[kind] = target
}

func (f *fakeSourceIntel) Results(mirror.Kind) []mirror.ProbeResult { return nil }

func nativePythonListFixture(input string) string {
	goos := runtime.GOOS
	if goos == "darwin" {
		goos = "macos"
	}
	input = strings.ReplaceAll(input, `"os":"windows"`, `"os":"`+goos+`"`)
	if runtime.GOARCH == "arm64" {
		input = strings.ReplaceAll(input, `"arch":"x86_64"`, `"arch":"aarch64"`)
	}
	return input
}

func TestPython_BundledMirror(t *testing.T) {
	for _, tc := range []struct {
		name        string
		results     []fakeRunnerResponse
		relayStarts int
	}{
		{"available", []fakeRunnerResponse{{}}, 0},
		{"uv rejected archive", []fakeRunnerResponse{{result: UVResult{ExitCode: 1}}, {}}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			factory := &fakeRelayFactory{session: &fakeRelaySession{baseURL: "http://127.0.0.1:39170"}}
			s, runner, project := pythonRelayFixture(t, factory, pythonRelayListOutput, tc.results)
			root := s.layout.BootstrapCacheDir()
			path := filepath.Join(root, "python", "20260807", "cpython-3.12.13+20260807-x86_64-pc-windows-msvc-install_only_stripped.tar.gz")
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte("archive"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, ".ready"), nil, 0600); err != nil {
				t.Fatal(err)
			}
			_, err := s.Prepare(t.Context(), PythonRequest{ProjectDir: project, MirrorPolicy: testMirrorPolicy(t)})
			if err != nil || factory.starts != tc.relayStarts {
				t.Fatalf("prepare: error = %v, relay starts = %d", err, factory.starts)
			}
			var installs []map[string]string
			for _, call := range runner.calls {
				if call.args[1] == "install" {
					installs = append(installs, call.options.Environment)
				}
			}
			if len(installs) != len(tc.results) || !strings.HasPrefix(installs[0][uvPythonInstallMirrorEnv], "file:///") || installs[0][uvOfflineEnv] != "1" {
				t.Fatalf("unexpected first install: %v", installs)
			}
			if tc.relayStarts > 0 && (installs[1][uvPythonInstallMirrorEnv] != "http://127.0.0.1:39170/python" || installs[1][uvOfflineEnv] != "") {
				t.Fatalf("unexpected fallback install: %v", installs)
			}
			if got, err := os.ReadFile(path); err != nil || string(got) != "archive" {
				t.Fatalf("modified bootstrap archive: %v", err)
			}
		})
	}
}
