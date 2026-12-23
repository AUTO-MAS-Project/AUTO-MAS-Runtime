package release

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestVerificationScripts_CheckFormattingPortably 锁定跨平台且会真实返回失败的格式门禁。
func TestVerificationScripts_CheckFormattingPortably(t *testing.T) {
	root := repositoryRoot(t)
	sources := []struct {
		name     string
		path     string
		required []string
	}{
		{name: "ci.yml", path: filepath.Join(root, ".github", "workflows", "ci.yml"),
			required: []string{`git ls-files -- "*.go" | ForEach-Object`, "gofmt -l -- $_", "if ($formatDiff)"}},
		{name: "verify-posix.sh", path: filepath.Join(root, "scripts", "verify-posix.sh"),
			required: []string{`gofmt -l "${go_files[@]}"`, `if [[ -n "$unformatted" ]]`}},
	}
	for _, script := range sources {
		data, err := os.ReadFile(script.path)
		if err != nil {
			t.Fatalf("ReadFile(%q) error = %v", script.path, err)
		}
		source := string(data)
		for _, required := range script.required {
			if !strings.Contains(source, required) {
				t.Errorf("%s missing portable formatting gate %q", script.name, required)
			}
		}
		for _, forbidden := range []string{"gofmt -l .", "$formatDiff = gofmt"} {
			if strings.Contains(source, forbidden) {
				t.Errorf("%s contains non-portable formatting check %q", script.name, forbidden)
			}
		}
	}
}
