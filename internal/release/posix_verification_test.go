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
	common, _, found := strings.Cut(source, "if [[ \"$(go env GOOS)\"")
	if !found || !strings.Contains(common, "-run '^TestIntegration_OfficialUVArtifact$'") {
		t.Fatal("official uv fixture must run before the Darwin/Linux test split")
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
