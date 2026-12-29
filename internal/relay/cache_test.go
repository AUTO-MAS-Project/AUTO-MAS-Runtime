package relay

import (
	"bytes"
	"net/http"
	"strings"
	"testing"
)

const cachedWheel = "ab/cd/0123/x-1.0-py3-none-any.whl"

// cacheFixture 起一次允许客户端缓存的中继会话；多次调用同一镜像即模拟 Runtime 重启。
func cacheFixture(t *testing.T, mirror *fakeMirror) *testFixture {
	t.Helper()
	cfg := loopbackConfig(mirror)
	cfg.ClientCache = true
	return startFixture(t, fixtureOptions{cfg: cfg}, mirror)
}

func TestServer_ClientCacheHeaders(t *testing.T) {
	mirror := newFakeMirror(t, true)
	mirror.put("packages/"+cachedWheel, testContent(4096, 1))
	mirror.put("simple/x/", []byte(`<a href="../../packages/`+cachedWheel+`">x</a>`))
	mirror.put("python/20260807/x.tar.gz", testContent(64, 2))
	tests := []struct {
		name        string
		clientCache bool
		method      string
		path        string
		headers     map[string]string
		status      int
		cached      bool
	}{
		{name: "get", clientCache: true, method: http.MethodGet, path: "/packages/" + cachedWheel, status: http.StatusOK, cached: true},
		{name: "head", clientCache: true, method: http.MethodHead, path: "/packages/" + cachedWheel, status: http.StatusOK, cached: true},
		{name: "range", clientCache: true, method: http.MethodGet, path: "/packages/" + cachedWheel, headers: map[string]string{"Range": "bytes=0-9"}, status: http.StatusPartialContent, cached: true},
		{name: "missing file", clientCache: true, method: http.MethodGet, path: "/packages/ab/cd/0123/missing.whl", status: http.StatusBadGateway},
		{name: "index page", clientCache: true, method: http.MethodGet, path: "/simple/x/", status: http.StatusOK},
		{name: "python", clientCache: true, method: http.MethodGet, path: "/python/20260807/x.tar.gz", status: http.StatusOK},
		{name: "operation relay", method: http.MethodGet, path: "/packages/" + cachedWheel, status: http.StatusOK},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cfg := loopbackConfig(mirror)
			cfg.ClientCache = test.clientCache
			fixture := startFixture(t, fixtureOptions{cfg: cfg}, mirror)
			response, _ := fixture.do(t, test.method, test.path, test.headers)
			if response.StatusCode != test.status {
				t.Fatalf("status = %d, want %d", response.StatusCode, test.status)
			}
			cacheControl, etag := response.Header.Get("Cache-Control"), response.Header.Get("ETag")
			if !test.cached {
				if cacheControl != "" || etag != "" {
					t.Fatalf("cache headers = %q / %q, want none", cacheControl, etag)
				}
				return
			}
			if !strings.Contains(cacheControl, "max-age=") || etag == "" {
				t.Fatalf("cache headers = %q / %q, want max-age and an ETag", cacheControl, etag)
			}
			// uv 见到 immutable 连 --refresh 都不再请求，写坏的缓存就无法恢复。
			if strings.Contains(cacheControl, "immutable") {
				t.Fatalf("Cache-Control = %q, must not be immutable", cacheControl)
			}
		})
	}
}

// TestServer_ClientCacheRevalidation 锁定重启后的条件请求：每个制品第一次不访问上游，同一会话内再次整份请求照常回整份。
func TestServer_ClientCacheRevalidation(t *testing.T) {
	mirror := newFakeMirror(t, true)
	const otherWheel = "ab/cd/0123/y-1.0-py3-none-any.whl"
	content := testContent(4096, 1)
	mirror.put("packages/"+cachedWheel, content)
	mirror.put("packages/"+otherWheel, testContent(4096, 2))
	path := "/packages/" + cachedWheel
	installed := cacheFixture(t, mirror)
	first, _ := installed.get(t, path)
	other, _ := installed.get(t, "/packages/"+otherWheel)
	conditional := map[string]string{"If-None-Match": first.Header.Get("ETag")}
	if first.Header.Get("ETag") == other.Header.Get("ETag") {
		t.Fatalf("two artifacts share ETag %q", first.Header.Get("ETag"))
	}
	before := mirror.countAll()

	restarted := cacheFixture(t, mirror)
	for _, method := range []string{http.MethodHead, http.MethodGet, http.MethodHead} {
		response, body := restarted.do(t, method, path, conditional)
		if response.StatusCode != http.StatusNotModified || len(body) != 0 {
			t.Fatalf("conditional %s = %d with %d bytes, want empty 304", method, response.StatusCode, len(body))
		}
		if got := response.Header.Get("ETag"); got != conditional["If-None-Match"] {
			t.Fatalf("304 ETag = %q, want %q", got, conditional["If-None-Match"])
		}
	}
	ranged := map[string]string{"If-None-Match": conditional["If-None-Match"], "Range": "bytes=0-9"}
	if response, _ := restarted.do(t, http.MethodGet, path, ranged); response.StatusCode != http.StatusNotModified {
		t.Fatalf("conditional range GET = %d, want 304", response.StatusCode)
	}
	response, _ := restarted.do(t, http.MethodGet, "/packages/"+otherWheel, map[string]string{"If-None-Match": other.Header.Get("ETag")})
	if response.StatusCode != http.StatusNotModified {
		t.Fatalf("first conditional GET of another artifact = %d, want 304", response.StatusCode)
	}
	if got := mirror.countAll(); got != before {
		t.Fatalf("upstream requests after revalidation = %d, want %d", got, before)
	}

	response, body := restarted.do(t, http.MethodGet, path, conditional)
	if response.StatusCode != http.StatusOK || !bytes.Equal(body, content) {
		t.Fatalf("repeated conditional GET = %d with %d bytes, want the full file", response.StatusCode, len(body))
	}
}

func TestServer_ConditionalRequestNeedsMatch(t *testing.T) {
	mirror := newFakeMirror(t, true)
	content := testContent(4096, 1)
	mirror.put("packages/"+cachedWheel, content)
	path := "/packages/" + cachedWheel

	response, body := cacheFixture(t, mirror).do(t, http.MethodGet, path, map[string]string{"If-None-Match": `"other"`})
	if response.StatusCode != http.StatusOK || !bytes.Equal(body, content) {
		t.Fatalf("unmatched conditional GET = %d with %d bytes, want the full file", response.StatusCode, len(body))
	}
	etag := response.Header.Get("ETag")
	operation := startFixture(t, fixtureOptions{cfg: loopbackConfig(mirror)}, mirror)
	response, body = operation.do(t, http.MethodGet, path, map[string]string{"If-None-Match": etag})
	if response.StatusCode != http.StatusOK || !bytes.Equal(body, content) {
		t.Fatalf("operation relay conditional GET = %d with %d bytes, want the full file", response.StatusCode, len(body))
	}
}
