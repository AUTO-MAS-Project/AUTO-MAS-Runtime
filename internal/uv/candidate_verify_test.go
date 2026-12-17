package uv

import (
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestVerifyRecords_CrossPackageDigestAndDiagnostics(t *testing.T) {
	root := t.TempDir()
	site := filepath.Join(root, "site")
	if err := os.Mkdir(site, 0700); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte("a"))
	hash := base64.RawURLEncoding.EncodeToString(sum[:])
	var batches []recordBatch
	var want []string
	for i := range 12 {
		pkg := fmt.Sprintf("pkg%d", i)
		name := pkg + ".py"
		if err := os.WriteFile(filepath.Join(site, name), []byte("a"), 0600); err != nil {
			t.Fatal(err)
		}
		batches = append(batches, recordBatch{pkg: pkg, dir: pkg + ".dist-info", rows: [][]string{{name, "sha256=" + hash, "1"}}})
		want = append(want, pkg+"|site/"+name+"|"+hash+"|1")
	}
	lines, top, problems := verifyRecords(t.Context(), root, site, batches)
	if len(problems) != 0 || len(top) != len(want) || !slices.Equal(lines, want) {
		t.Fatalf("unexpected record verification: %v, %v, %v", lines, top, problems)
	}
	// 同大小内容漂移仍会失败，后续分片继续报告 RECORD 内的原始行号。
	if err := os.WriteFile(filepath.Join(site, "pkg1.py"), []byte("b"), 0600); err != nil {
		t.Fatal(err)
	}
	batches = append(batches, recordBatch{pkg: "pkg11", dir: "pkg11.dist-info", start: 32, rows: [][]string{{"", "", ""}}})
	_, _, problems = verifyRecords(t.Context(), root, site, batches)
	if !slices.Equal(problems, []string{`installed file "pkg1.py" integrity mismatch`, `pkg11.dist-info/RECORD row 33 invalid path ""`}) {
		t.Fatalf("unexpected diagnostic order: %v", problems)
	}
}
