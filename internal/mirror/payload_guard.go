package mirror

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

var htmlPayloadPrefixes = [][]byte{
	[]byte("<!doctype html"),
	[]byte("<html"),
	[]byte("<head"),
	[]byte("<body"),
	[]byte("<script"),
	[]byte("<title"),
}

// IsHTMLOrErrorPayload 识别镜像站返回的 HTTP 200 伪装网页 / JSON 或 XML 报错页，
// 防止脏数据污染测速排名与下载产物。
func IsHTMLOrErrorPayload(contentType string, prefix []byte, expectBinary bool) bool {
	ct := strings.ToLower(strings.TrimSpace(contentType))
	if strings.Contains(ct, "text/html") || strings.Contains(ct, "application/xhtml") {
		return true
	}
	trimmed := bytes.TrimPrefix(prefix, []byte{0xEF, 0xBB, 0xBF})
	trimmed = bytes.TrimLeft(trimmed, " \t\r\n")
	sampleLen := len(trimmed)
	if sampleLen > 64 {
		sampleLen = 64
	}
	lowered := bytes.ToLower(trimmed[:sampleLen])
	for _, tag := range htmlPayloadPrefixes {
		if bytes.HasPrefix(lowered, tag) {
			return true
		}
	}
	if expectBinary && len(prefix) <= 64*1024 {
		if bytes.HasPrefix(lowered, []byte("<?xml")) {
			if strings.Contains(ct, "application/json") ||
				strings.Contains(ct, "text/xml") ||
				strings.Contains(ct, "application/xml") ||
				strings.Contains(ct, "text/plain") {
				return true
			}
		}
		if len(trimmed) > 2 && trimmed[0] == '{' {
			rest := bytes.TrimLeft(trimmed[1:], " \t\r\n")
			if len(rest) > 0 && (rest[0] == '"' || rest[0] == '}') {
				if strings.Contains(ct, "application/json") ||
					strings.Contains(ct, "text/xml") ||
					strings.Contains(ct, "text/plain") {
					return true
				}
			}
		}
	}
	return false
}

// HasNonIdentityEncoding 检查响应是否携带非 identity 的 Content-Encoding（如 gzip/br/zstd）。
// Range 响应若被压缩，字节偏移会错位，不能认定为支持字节 Range。
func HasNonIdentityEncoding(headers http.Header) bool {
	if headers == nil {
		return false
	}
	raw := strings.ToLower(strings.TrimSpace(headers.Get("Content-Encoding")))
	if raw == "" || raw == "identity" {
		return false
	}
	for _, token := range strings.Split(raw, ",") {
		cleaned := strings.TrimSpace(token)
		if cleaned != "" && cleaned != "identity" {
			return true
		}
	}
	return false
}

// ParseContentRange 严格解析 RFC 9110 `Content-Range: bytes <start>-<end>/<total|*>`。
func ParseContentRange(headerValue string) (start, end, total int64, ok bool) {
	trimmed := strings.TrimSpace(headerValue)
	if len(trimmed) < len("bytes ") || !strings.EqualFold(trimmed[:6], "bytes ") {
		return 0, 0, 0, false
	}
	spec := strings.TrimSpace(trimmed[6:])
	rangePart, totalPart, found := strings.Cut(spec, "/")
	if !found {
		return 0, 0, 0, false
	}
	startText, endText, found := strings.Cut(strings.TrimSpace(rangePart), "-")
	if !found {
		return 0, 0, 0, false
	}
	s, err1 := strconv.ParseInt(strings.TrimSpace(startText), 10, 64)
	e, err2 := strconv.ParseInt(strings.TrimSpace(endText), 10, 64)
	if err1 != nil || err2 != nil || s < 0 || e < s {
		return 0, 0, 0, false
	}
	totalPart = strings.TrimSpace(totalPart)
	if totalPart == "*" {
		return s, e, -1, true
	}
	t, err3 := strconv.ParseInt(totalPart, 10, 64)
	if err3 != nil || t <= 0 || e >= t {
		return 0, 0, 0, false
	}
	return s, e, t, true
}

// StrictSupportsRange 严格判断响应是否真实支持无压缩字节 Range：
// 必须同时满足 HTTP 206 + 非压缩编码 + 合法 Content-Range。
func StrictSupportsRange(response *http.Response) bool {
	if response == nil {
		return false
	}
	if response.StatusCode != http.StatusPartialContent {
		return false
	}
	if HasNonIdentityEncoding(response.Header) {
		return false
	}
	_, _, _, ok := ParseContentRange(response.Header.Get("Content-Range"))
	return ok
}

// ProxyFingerprint 按代理模式与代理主机生成网络指纹（严格不含认证凭据）。
// 直连返回 "direct"，代理返回 "proxy:<sha256前12位>"，与 MAS 后端保持 1:1 一致。
func ProxyFingerprint(rawProxy string) string {
	cleaned := strings.TrimSpace(rawProxy)
	if cleaned == "" {
		return "direct"
	}
	canonical := "proxy-custom"
	if parsed, err := url.Parse(cleaned); err == nil && parsed.Scheme != "" {
		host := strings.ToLower(parsed.Hostname())
		port := parsed.Port()
		if port != "" {
			canonical = strings.ToLower(parsed.Scheme) + "://" + host + ":" + port
		} else {
			canonical = strings.ToLower(parsed.Scheme) + "://" + host
		}
	}
	sum := sha256.Sum256([]byte(canonical))
	return "proxy:" + hex.EncodeToString(sum[:])[:12]
}
