package release

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestVerifyPOSIXScript_VerifiesOfficialUVBeforeFullTests(t *testing.T) {
	path := filepath.Join(repositoryRoot(t), "scripts", "verify-posix.sh")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	source := strings.ReplaceAll(string(data), "\r\n", "\n")
	official, ordinary, race := strings.Index(source, "-run '^TestIntegration_OfficialUVArtifact$'"),
		strings.Index(source, "\ngo test ./... -count=1\n"), strings.Index(source, "\ngo test -race ./... -count=1\n")
	if official < 0 || ordinary <= official || race <= ordinary {
		t.Fatal("all POSIX runners must verify the official uv fixture before full tests and race checks")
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
