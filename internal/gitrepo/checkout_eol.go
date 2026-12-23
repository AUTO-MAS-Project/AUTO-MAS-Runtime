package gitrepo

import (
	"bytes"
	"context"
	"errors"
	"path"
	"strings"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/format/gitattributes"
	"github.com/go-git/go-git/v5/plumbing/object"
)

func isCheckoutScript(name string) bool {
	switch path.Ext(name) {
	case ".ps1", ".bat", ".cmd":
		return true
	}
	return false
}

type sourceReader func(context.Context, string, int64) (sourceFileSnapshot, error)

// scriptCheckoutReader 只在交接复核时识别 Git 检出产生的完整 CRLF 转换。
// 保留原有读取上限，转换后仍由 trackedSourceMatches 核对提交中的长度和对象哈希。
func scriptCheckoutReader(tree *object.Tree, file *object.File, read sourceReader) sourceReader {
	return func(ctx context.Context, name string, limit int64) (sourceFileSnapshot, error) {
		actual, err := read(ctx, name, min(2*file.Size+1, maxRestoredSourceBytes+1))
		if err != nil || int64(len(actual.data)) < limit {
			return actual, err
		}
		normalized := bytes.ReplaceAll(actual.data, []byte("\r\n"), []byte("\n"))
		if int64(len(normalized)) != file.Size || bytes.ContainsAny(normalized, "\r\x00") ||
			bytes.Count(normalized, []byte("\n")) != len(actual.data)-len(normalized) {
			return actual, nil
		}
		allowed, err := checkoutUsesCRLF(tree, file.Name)
		if allowed {
			actual.data = normalized
		}
		return actual, err
	}
}

// checkoutUsesCRLF 按提交树中从根到子目录的规则逐项覆盖，不读取用户本机的 Git 设置。
func checkoutUsesCRLF(tree *object.Tree, name string) (bool, error) {
	parts := strings.Split(name, "/")
	var text, crlf bool
	for i := range parts {
		dir := parts[:i]
		file, err := tree.File(path.Join(strings.Join(dir, "/"), ".gitattributes"))
		if errors.Is(err, object.ErrFileNotFound) {
			continue
		}
		if err != nil {
			return false, err
		}
		if file.Size < 0 || file.Size > maxRestoredSourceBytes {
			return false, errors.New("invalid checkout attributes size")
		}
		content, err := file.Contents()
		if err != nil {
			return false, err
		}
		if plumbing.ComputeHash(plumbing.BlobObject, []byte(content)) != file.Hash {
			return false, errors.New("checkout attributes do not match commit")
		}
		rules, err := gitattributes.ReadAttributes(strings.NewReader(content), dir, i == 0)
		if err != nil {
			return false, err
		}
		for _, rule := range rules {
			if rule.Pattern == nil || !rule.Pattern.Match(parts) {
				continue
			}
			for _, attr := range rule.Attributes {
				switch attr.Name() {
				case "text":
					text = attr.IsSet()
				case "eol":
					crlf = attr.Value() == "crlf"
				}
			}
		}
	}
	return text && crlf, nil
}
