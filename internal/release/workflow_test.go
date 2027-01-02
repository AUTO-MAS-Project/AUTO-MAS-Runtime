// Package release 包含 GitHub Release workflow 的静态契约测试。
package release

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestReleaseWorkflow_PackageAndPublishContract(t *testing.T) {
	source := releaseWorkflowSource(t)
	required := []struct {
		name    string
		snippet string
	}{
		{name: "tag trigger", snippet: "on:\n  push:\n    tags:\n      - \"v*\""},
		{name: "Windows runner", snippet: "runs-on: windows-latest"},
		{name: "checkout", snippet: "uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1"},
		{name: "telemetry disabled during release tests", snippet: "AUTO_MAS_TELEMETRY: disabled"},
		{name: "peeled source commit", snippet: "git rev-parse --verify \"HEAD^{commit}\""},
		{name: "source commit output", snippet: "source_commit=$sourceCommit"},
		{name: "versioned executable name", snippet: "$binaryName = \"auto-mas-runtime-$($env:RELEASE_TAG).exe\""},
		{name: "direct executable checksum", snippet: "Get-FileHash -LiteralPath $binary -Algorithm SHA256"},
		{name: "direct executable upload", snippet: "dist/${{ steps.metadata.outputs.binary_name }}"},
		{name: "direct executable release", snippet: "release-assets/${{ needs.package.outputs.binary_name }}"},
		{name: "release action", snippet: "uses: softprops/action-gh-release@efb35369e0ad2afab669f228072c1b0d510eae64"},
		{name: "unmatched asset guard", snippet: "fail_on_unmatched_files: true"},
		{name: "generated notes", snippet: "generate_release_notes: true"},
		{name: "signed policy", snippet: "The executable is Authenticode signed"},
	}
	for _, test := range required {
		t.Run(test.name, func(t *testing.T) {
			if !strings.Contains(source, test.snippet) {
				t.Fatalf("release workflow missing %s snippet %q", test.name, test.snippet)
			}
		})
	}
	if got := strings.Count(source, "contents: write"); got != 1 {
		t.Fatalf("contents: write count = %d, want 1 publish-only permission", got)
	}
	if !strings.Contains(source, "permissions:\n  contents: read") {
		t.Fatal("release workflow missing global read-only permission")
	}
	if strings.Contains(source, "overwrite_files:") {
		t.Fatal("release workflow relies on an undeclared action input for immutability")
	}
	for _, forbidden := range []string{"AUTO_MAS_POSTHOG", "AUTO_MAS_UMAMI", "SENTRY_AUTH_TOKEN"} {
		if strings.Contains(source, forbidden) {
			t.Fatalf("release workflow contains cancelled or unnecessary secret %q", forbidden)
		}
	}
	for _, archiveSnippet := range []string{"Compress-Archive", "Expand-Archive", "*.zip", ".zip\""} {
		if strings.Contains(source, archiveSnippet) {
			t.Fatalf("release workflow still packages a zip via %q", archiveSnippet)
		}
	}
	for _, legacy := range []string{
		"uses: actions/upload-artifact@v4",
		"uses: actions/download-artifact@v4",
		"uses: softprops/action-gh-release@v2",
	} {
		if strings.Contains(source, legacy) {
			t.Errorf("release workflow still uses legacy action %q", legacy)
		}
	}
}

func TestReleaseWorkflow_ArtifactHandoffContract(t *testing.T) {
	const uploadAction = "uses: actions/upload-artifact@cf430e030ddbb5b0abf93d22962f4752f3646cd9"
	const downloadAction = "uses: actions/download-artifact@9000827ccba6bdab643e8b6fd33ac0654aef8333"
	source := releaseWorkflowSource(t)
	for _, test := range []struct {
		name      string
		end       string
		required  []string
		forbidden []string
	}{
		{
			name: "Upload release assets for publishing", end: "  publish:",
			required: []string{uploadAction, "name: runtime-release-assets", "path: |\n            dist/${{ steps.metadata.outputs.binary_name }}\n            dist/SHA256SUMS.txt\n          if-no-files-found: error", "retention-days: 7"},
		},
		{
			name: "Download exact signed artifact", end: "      - name: Verify returned signed executable",
			required:  []string{downloadAction, "github-token: ${{ secrets.AUTO_MAS_SIGNING_TOKEN }}", "repository: AUTO-MAS-Project/AUTO-MAS", "run-id: ${{ steps.signing.outputs.run_id }}", "artifact-ids: ${{ steps.signing.outputs.artifact_id }}", "path: dist", "merge-multiple: true"},
			forbidden: []string{"\n          name:", "pattern:"},
		},
		{
			name: "Download release assets", end: "      - name: Verify signed release assets before publication",
			required:  []string{downloadAction, "pattern: runtime-release-assets*", "merge-multiple: true", "path: release-assets"},
			forbidden: []string{"github-token:", "repository:", "run-id:", "artifact-ids:"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, rest, ok := strings.Cut(source, "      - name: "+test.name+"\n")
			if !ok {
				t.Fatalf("got no %q step, want artifact handoff", test.name)
			}
			step, _, ok := strings.Cut(rest, test.end)
			if !ok {
				t.Fatalf("got no boundary %q, want scoped handoff assertion", test.end)
			}
			for _, want := range test.required {
				if !strings.Contains(step, want) {
					t.Errorf("got step without %q, want artifact contract", want)
				}
			}
			for _, forbidden := range test.forbidden {
				if strings.Contains(step, forbidden) {
					t.Errorf("got step with %q, want exact artifact scope", forbidden)
				}
			}
		})
	}
}

func TestReleaseWorkflow_SmokeAndImmutabilityContract(t *testing.T) {
	source := releaseWorkflowSource(t)
	required := []struct {
		name    string
		snippet string
	}{
		{name: "forced tag guard", snippet: "FORCED_PUSH: ${{ github.event.forced }}"},
		{name: "runtime version validation", snippet: "^v[A-Za-z0-9._-]+$"},
		{name: "dot dot guard", snippet: "$env:RELEASE_TAG.Contains(\"..\")"},
		{name: "reflog guard", snippet: "$env:RELEASE_TAG.Contains(\"@{\")"},
		{name: "lock suffix guard", snippet: "$env:RELEASE_TAG.EndsWith(\".lock\")"},
		{name: "prerelease substring", snippet: "$env:RELEASE_TAG -imatch '-(?:beta|rc|alpha)'"},
		{name: "remote tag endpoint", snippet: "/git/ref/tags/$tagPath"},
		{name: "annotated tag endpoint", snippet: "/git/tags/$objectSHA"},
		{name: "tag type dispatch", snippet: "switch ($objectType)"},
		{name: "commit identity check", snippet: "$resolvedCommit -cne $env:SOURCE_COMMIT"},
		{name: "existing release endpoint", snippet: "/releases/tags/$tagPath"},
		{name: "existing release rejection", snippet: "already exists; refusing to overwrite it"},
		{name: "release executable download", snippet: "gh release download $env:RELEASE_TAG"},
		{name: "published executable path", snippet: "BINARY_PATH=$($binaries[0].FullName)"},
		{name: "version NDJSON", snippet: "version --output ndjson"},
		{name: "version empty line rejection", snippet: "version emitted an empty NDJSON line"},
		{name: "version object rejection", snippet: "version emitted a JSON value that is not an object"},
		{name: "version tag identity", snippet: "runtimeVersion -ne $env:RELEASE_TAG"},
		{name: "doctor NDJSON", snippet: "doctor --output ndjson --app-root $smokeRoot"},
		{name: "doctor empty line rejection", snippet: "doctor emitted an empty NDJSON line"},
		{name: "doctor object rejection", snippet: "doctor emitted a JSON value that is not an object"},
		{name: "hello assertion", snippet: "did not start with a hello event"},
		{name: "terminal result assertion", snippet: "did not emit exactly one final result event"},
	}
	for _, test := range required {
		t.Run(test.name, func(t *testing.T) {
			if !strings.Contains(source, test.snippet) {
				t.Fatalf("release workflow missing %s snippet %q", test.name, test.snippet)
			}
		})
	}
	if got := strings.Count(source, "ConvertFrom-Json -ErrorAction Stop -NoEnumerate"); got != 2 {
		t.Fatalf("strict NDJSON parser count = %d, want 2", got)
	}
	if got := strings.Count(source, "[System.Text.Json.JsonDocument]::Parse($line)"); got != 2 {
		t.Fatalf("RFC JSON parser count = %d, want 2", got)
	}
	if got := strings.Count(source, "[System.Text.Json.JsonValueKind]::Object"); got != 2 {
		t.Fatalf("JSON object kind guard count = %d, want 2", got)
	}
	if got := strings.Count(source, "$document.Dispose()"); got != 2 {
		t.Fatalf("JSON document disposal count = %d, want 2", got)
	}
	if got := strings.Count(source, "$event.GetType() -ne [System.Management.Automation.PSCustomObject]"); got != 2 {
		t.Fatalf("NDJSON object guard count = %d, want 2", got)
	}
}

func TestReleaseWorkflow_DirectExecutableContract(t *testing.T) {
	source := releaseWorkflowSource(t)
	for _, want := range []string{
		"$binaryName = \"auto-mas-runtime-$($env:RELEASE_TAG).exe\"",
		"$hash  $($env:BINARY_NAME)",
		"--pattern $env:BINARY_NAME",
		"& $env:BINARY_PATH version --output ndjson",
		"& $env:BINARY_PATH doctor --output ndjson --app-root $smokeRoot",
	} {
		if !strings.Contains(source, want) {
			t.Fatalf("release workflow missing direct executable behavior %q", want)
		}
	}
}

func TestReleaseWorkflow_VersionedExecutableName(t *testing.T) {
	source := releaseWorkflowSource(t)
	required := []struct {
		name    string
		snippet string
	}{
		{name: "versioned executable name", snippet: "$binaryName = \"auto-mas-runtime-$($env:RELEASE_TAG).exe\""},
		{name: "dynamic executable upload", snippet: "dist/${{ steps.metadata.outputs.binary_name }}"},
		{name: "dynamic executable release", snippet: "release-assets/${{ needs.package.outputs.binary_name }}"},
		{name: "checksum dynamic executable", snippet: "$hash  $($env:BINARY_NAME)"},
		{name: "smoke exact executable", snippet: "--pattern $env:BINARY_NAME"},
	}
	for _, test := range required {
		t.Run(test.name, func(t *testing.T) {
			if !strings.Contains(source, test.snippet) {
				t.Fatalf("release workflow missing %s snippet %q", test.name, test.snippet)
			}
		})
	}
	if got := strings.Count(source, "$binary = Join-Path $dist $env:BINARY_NAME"); got != 1 {
		t.Fatalf("dynamic signed checksum path count = %d, want 1", got)
	}
	for _, fixed := range []string{
		"$binaryName = \"auto-mas-runtime.exe\"",
		"dist/auto-mas-runtime.exe",
		"release-assets/auto-mas-runtime.exe",
	} {
		if strings.Contains(source, fixed) {
			t.Errorf("release workflow still contains fixed executable path %q", fixed)
		}
	}
}

func TestSyncCnbWorkflow_MirrorContract(t *testing.T) {
	source := readWorkflowSource(t, "sync-cnb.yml")
	required := []struct {
		name    string
		snippet string
	}{
		{name: "push trigger", snippet: "on:\n  push:\n  workflow_dispatch:"},
		{name: "formal repository guard", snippet: "if: github.repository == 'AUTO-MAS-Project/AUTO-MAS-Runtime'"},
		{name: "read-only permission", snippet: "permissions:\n  contents: read"},
		{name: "full history checkout", snippet: "fetch-depth: 0"},
		{name: "no persisted credentials", snippet: "persist-credentials: false"},
		{name: "pinned git-sync digest", snippet: "uses: docker://tencentcom/git-sync@sha256:b7c4672616ddea5b89948dcd034610b29d37d8430e74b4bc83b421c963c25f77"},
		{name: "CNB target repository", snippet: "PLUGIN_TARGET_URL: \"https://cnb.cool/AUTO-MAS-Project/AUTO-MAS-Runtime.git\""},
		{name: "https auth", snippet: "PLUGIN_AUTH_TYPE: \"https\""},
		{name: "fixed username", snippet: "PLUGIN_USERNAME: \"cnb\""},
		{name: "git password secret", snippet: "PLUGIN_PASSWORD: ${{ secrets.GIT_PASSWORD }}"},
		{name: "push tags", snippet: "PLUGIN_PUSH_TAGS: \"true\""},
		{name: "forced mirror", snippet: "PLUGIN_FORCE: \"true\""},
		{name: "per-ref concurrency", snippet: "group: sync-cnb-${{ github.ref }}"},
	}
	for _, test := range required {
		t.Run(test.name, func(t *testing.T) {
			if !strings.Contains(source, test.snippet) {
				t.Fatalf("sync-cnb workflow missing %s snippet %q", test.name, test.snippet)
			}
		})
	}
	if strings.Contains(source, "create:") {
		t.Fatal("sync-cnb workflow must not double-trigger on tag creation")
	}
	if strings.Contains(source, "cnb.cool/AUTO-MAS-Project/AUTO-MAS.git") {
		t.Fatal("sync-cnb workflow targets the AUTO-MAS repository instead of the runtime repository")
	}
}

func TestReleaseWorkflow_PublishCnbJobContract(t *testing.T) {
	source := releaseWorkflowSource(t)
	required := []struct {
		name    string
		snippet string
	}{
		{name: "job id", snippet: "publish-cnb:"},
		{name: "after smoke", snippet: "needs:\n      - published\n      - smoke\n      - smoke-linux\n      - smoke-posix"},
		{name: "windows runner", snippet: "runs-on: windows-latest"},
		{name: "read-only permission", snippet: "permissions:\n      contents: read"},
		{name: "repository checkout", snippet: "persist-credentials: false"},
		{name: "publisher script", snippet: "scripts/publish-cnb-release.ps1"},
		{name: "CNB token secret", snippet: "CNB_TOKEN: ${{ secrets.CNB_TOKEN }}"},
		{name: "download from published release", snippet: "gh release download $env:RELEASE_TAG"},
	}
	for _, test := range required {
		t.Run(test.name, func(t *testing.T) {
			if !strings.Contains(source, test.snippet) {
				t.Fatalf("release workflow missing %s snippet %q", test.name, test.snippet)
			}
		})
	}
	if got := strings.Count(source, "contents: write"); got != 1 {
		t.Fatalf("contents: write count = %d, want 1 publish-only permission", got)
	}
	if !strings.Contains(source, "name: Publish CNB release") {
		t.Fatal("release workflow missing the CNB publish job display name")
	}
}

func TestBackfillWorkflow_ManualOnlyContract(t *testing.T) {
	source := readWorkflowSource(t, "cnb-release-backfill.yml")
	required := []struct {
		name    string
		snippet string
	}{
		{name: "dispatch only trigger", snippet: "on:\n  workflow_dispatch:"},
		{name: "tag input", snippet: "tag:"},
		{name: "formal repository guard", snippet: "if: github.repository == 'AUTO-MAS-Project/AUTO-MAS-Runtime'"},
		{name: "read-only permission", snippet: "permissions:\n  contents: read"},
		{name: "publisher script", snippet: "scripts/publish-cnb-release.ps1"},
		{name: "CNB token secret", snippet: "CNB_TOKEN: ${{ secrets.CNB_TOKEN }}"},
		{name: "single-flight concurrency", snippet: "group: cnb-release-backfill"},
	}
	for _, test := range required {
		t.Run(test.name, func(t *testing.T) {
			if !strings.Contains(source, test.snippet) {
				t.Fatalf("backfill workflow missing %s snippet %q", test.name, test.snippet)
			}
		})
	}
	if strings.Contains(source, "push:") || strings.Contains(source, "schedule:") {
		t.Fatal("backfill workflow must only run via workflow_dispatch")
	}
}

func TestPublishCnbScript_SafetyContract(t *testing.T) {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller() did not return the test file")
	}
	path := filepath.Join(filepath.Dir(file), "..", "..", "scripts", "publish-cnb-release.ps1")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile(%q) error = %v", path, err)
	}
	source := strings.ReplaceAll(string(data), "\r\n", "\n")
	required := []struct {
		name    string
		snippet string
	}{
		{name: "no asset overwrite", snippet: "overwrite  = $false"},
		{name: "commit inequality check", snippet: "-cne"},
		{name: "refuse draft release", snippet: "draft"},
		{name: "upload without auth header", snippet: "upload_url"},
		{name: "sha256 verification", snippet: "SHA256"},
		{name: "bearer prefix", snippet: "Bearer"},
	}
	for _, test := range required {
		t.Run(test.name, func(t *testing.T) {
			if !strings.Contains(source, test.snippet) {
				t.Fatalf("publish script missing %s snippet %q", test.name, test.snippet)
			}
		})
	}
	for _, forbidden := range []string{"overwrite = $true", "--insecure", "-SkipCertificateCheck"} {
		if strings.Contains(source, forbidden) {
			t.Fatalf("publish script contains forbidden snippet %q", forbidden)
		}
	}
}

func releaseWorkflowSource(t *testing.T) string {
	t.Helper()
	return readWorkflowSource(t, "release.yml")
}

// readWorkflowSource 读取 .github/workflows 下的工作流源码并统一换行符，便于子串断言。
func readWorkflowSource(t *testing.T, name string) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller() did not return the test file")
	}
	path := filepath.Join(filepath.Dir(file), "..", "..", ".github", "workflows", name)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile(%q) error = %v", path, err)
	}
	return strings.ReplaceAll(string(data), "\r\n", "\n")
}
func TestWorkflows_ImmutableActionReferences(t *testing.T) {
	_, sourceFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("caller unavailable")
	}
	root := filepath.Dir(filepath.Dir(filepath.Dir(sourceFile)))
	paths, err := filepath.Glob(filepath.Join(root, ".github", "workflows", "*.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) == 0 {
		t.Fatal("got no workflows")
	}
	for _, path := range paths {
		content, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(string(content), "\n") {
			trimmed := strings.TrimSpace(line)
			if !strings.HasPrefix(trimmed, "uses:") {
				continue
			}
			ref := strings.Fields(strings.TrimPrefix(trimmed, "uses:"))[0]
			if strings.HasPrefix(ref, "./") {
				continue
			}
			if strings.HasPrefix(ref, "docker://") {
				if !strings.Contains(ref, "@sha256:") {
					t.Errorf("%s: mutable container %s", path, ref)
				}
				continue
			}
			_, revision, ok := strings.Cut(ref, "@")
			if !ok || len(revision) != 40 || strings.Trim(revision, "0123456789abcdef") != "" {
				t.Errorf("%s: mutable action %s", path, ref)
			}
		}
	}
}

func TestReleaseWorkflow_ResumePublished(t *testing.T) {
	source := releaseWorkflowSource(t)
	build, remainder, ok := strings.Cut(source, "\n  published:\n")
	if !ok || !strings.Contains(build, "github.event_name == 'push'") {
		t.Fatal("manual recovery must not build or publish GitHub assets")
	}
	metadata, smoke, ok := strings.Cut(remainder, "\n  smoke:\n")
	if !ok {
		t.Fatal("missing download verification after release selection")
	}
	for _, check := range []string{"needs.publish.result == 'success'", "github.ref == 'refs/heads/main'",
		".immutable == true", ".draft == false", ".prerelease == false", "git/ref/tags/"} {
		if !strings.Contains(metadata, check) {
			t.Errorf("missing release recovery check %q", check)
		}
	}
	if strings.Count(smoke, "needs: published\n") != 3 || !strings.Contains(smoke, "needs: [published, smoke, smoke-linux, smoke-posix, smoke-cnb-macos]") {
		t.Error("both routes must run download checks before updating the host")
	}
}

// 恢复时构建任务被跳过，默认的 success() 会沿依赖链跳过所有下载验收。
func TestReleaseWorkflow_ResumeJobGates(t *testing.T) {
	source := releaseWorkflowSource(t)
	for _, tc := range []struct {
		job   string
		needs []string
	}{
		{"smoke", []string{"published"}},
		{"smoke-linux", []string{"published"}},
		{"smoke-posix", []string{"published"}},
		{"publish-cnb", []string{"published", "smoke", "smoke-linux", "smoke-posix"}},
		{"smoke-cnb-macos", []string{"published", "publish-cnb"}},
		{"host-runtime-pr", []string{"published", "smoke", "smoke-linux", "smoke-posix", "smoke-cnb-macos"}},
	} {
		t.Run(tc.job, func(t *testing.T) {
			_, job, found := strings.Cut(source, "\n  "+tc.job+":\n")
			header, _, _ := strings.Cut(job, "\n    runs-on:")
			if !found || !strings.Contains(header, "!cancelled()") {
				t.Fatal("missing explicit status check for recovery with skipped ancestors")
			}
			for _, dep := range tc.needs {
				if !strings.Contains(header, "needs."+dep+".result == 'success'") {
					t.Errorf("must require successful %s before %s", dep, tc.job)
				}
			}
		})
	}
}
