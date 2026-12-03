package release

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestVerifyPOSIXScript_VerifiesOfficialUVBeforePlatformSplit(t *testing.T) {
	path := filepath.Join(repositoryRoot(t), "scripts", "verify-posix.sh")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	source := string(data)
	common, full, found := strings.Cut(source, `if [[ "$(go env GOOS)/$(go env GOARCH)" == "darwin/amd64" ]]; then`)
	if !found || !strings.Contains(common, "-run '^TestIntegration_OfficialUVArtifact$'") {
		t.Fatal("official uv fixture must run before the Intel macOS test split")
	}
	_, full, found = strings.Cut(full, "\nelse\n")
	if !found || !strings.Contains(full, "go test ./... -count=1") || !strings.Contains(full, "go test -race ./... -count=1") {
		t.Fatal("Apple Silicon and Linux must run full tests and race checks")
	}
}

// TestVerifyPOSIXScript_RepeatsStateConcurrencyTests 锁定状态事务的并发重复验证。
func TestVerifyPOSIXScript_RepeatsStateConcurrencyTests(t *testing.T) {
	path := filepath.Join(repositoryRoot(t), "scripts", "verify-posix.sh")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile(%q) error = %v", path, err)
	}
	const command = "go test ./internal/protocol ./internal/lock ./internal/state ./internal/process -count=100"
	if !strings.Contains(string(data), command) {
		t.Fatalf("verify-posix.sh missing repeated concurrency command %q", command)
	}
}
