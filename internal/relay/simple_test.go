package relay

import (
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/mirror"
)

const simplePath = "simple/six/"

func simpleHTML(prefix string) []byte {
	return []byte(`<!DOCTYPE html><html><body><h1>Links for six</h1>` +
		`<a href="` + prefix + `b7/ce/six-1.16.0-py2.py3-none-any.whl#sha256=abc">six-1.16.0-py2.py3-none-any.whl</a><br/>` +
		`<a href="` + prefix + `71/39/six-1.16.0.tar.gz#sha256=def">six-1.16.0.tar.gz</a><br/>` +
		`</body></html>`)
}

func simpleJSON(prefix string) []byte {
	return []byte(`{"meta":{"api-version":"1.1"},"name":"six","files":[` +
		`{"filename":"six-1.16.0-py2.py3-none-any.whl","url":"` + prefix + `b7/ce/six-1.16.0-py2.py3-none-any.whl","hashes":{"sha256":"abc"}},` +
		`{"filename":"six-1.16.0.tar.gz","url":"` + prefix + `71/39/six-1.16.0.tar.gz","hashes":{"sha256":"def"}}]}`)
}

func simpleConfig(mirrors ...*fakeMirror) Config {
	upstreams := make([]Upstream, 0, len(mirrors))
	for i, mirror := range mirrors {
		upstreams = append(upstreams, simpleUpstream(mirror, string(rune('a'+i))))
	}
	return Config{Upstreams: map[Route][]Upstream{RouteSimple: upstreams}}
}

func TestSimple_RewritesPackagesPrefix(t *testing.T) {
	mirror := newFakeMirror(t, false)
	prefix := mirror.url() + "/packages/"
	mirror.put(simplePath, simpleHTML(prefix))
	mirror.behave(simplePath, mirrorBehavior{
		contentType: "text/html; charset=utf-8",
		jsonBody:    simpleJSON(prefix),
	})
	fixture := startFixture(t, fixtureOptions{cfg: simpleConfig(mirror)}, mirror)
	relayPrefix := fixture.server.BaseURL() + "/packages/"

	tests := []struct {
		name        string
		accept      string
		requestPath string
		wantType    string
		wantBody    []byte
	}{
		{
			name:        "html",
			accept:      "text/html",
			requestPath: "/simple/six/",
			wantType:    "text/html; charset=utf-8",
			wantBody:    simpleHTML(relayPrefix),
		},
		{
			name:        "json",
			accept:      "application/vnd.pypi.simple.v1+json",
			requestPath: "/simple/six/",
			wantType:    "application/vnd.pypi.simple.v1+json",
			wantBody:    simpleJSON(relayPrefix),
		},
		{
			name:        "html without trailing slash",
			accept:      "text/html",
			requestPath: "/simple/six",
			wantType:    "text/html; charset=utf-8",
			wantBody:    simpleHTML(relayPrefix),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			before := mirror.countAll()
			response, body := fixture.do(t, http.MethodGet, test.requestPath, map[string]string{"Accept": test.accept})
			if response.StatusCode != http.StatusOK {
				t.Fatalf("status = %d, want 200", response.StatusCode)
			}
			if got := response.Header.Get("Content-Type"); got != test.wantType {
				t.Errorf("Content-Type = %q, want %q", got, test.wantType)
			}
			if got := response.Header.Get("Content-Length"); got != strconv.Itoa(len(test.wantBody)) {
				t.Errorf("Content-Length = %q, want %d", got, len(test.wantBody))
			}
			if string(body) != string(test.wantBody) {
				t.Errorf("body = %q\nwant %q", body, test.wantBody)
			}
			if strings.Contains(string(body), mirror.url()) {
				t.Errorf("body still references upstream %s", mirror.url())
			}
			recorded := mirror.recorded()
			if len(recorded) != before+1 {
				t.Fatalf("upstream requests = %d, want %d", len(recorded), before+1)
			}
			last := recorded[len(recorded)-1]
			if last.path != simplePath || last.accept != test.accept || last.method != http.MethodGet {
				t.Errorf("upstream request = %+v, want GET %s with Accept %q", last, simplePath, test.accept)
			}
		})
	}
}

func TestSimple_FallsBackToNextUpstream(t *testing.T) {
	failing := newFakeMirror(t, false)
	failing.put(simplePath, simpleHTML(failing.url()+"/packages/"))
	failing.behave(simplePath, mirrorBehavior{status: http.StatusInternalServerError, contentType: "text/html"})
	missing := newFakeMirror(t, false)
	healthy := newFakeMirror(t, false)
	healthy.put(simplePath, simpleHTML(healthy.url()+"/packages/"))
	healthy.behave(simplePath, mirrorBehavior{contentType: "text/html"})
	fixture := startFixture(t, fixtureOptions{cfg: simpleConfig(failing, missing, healthy)}, failing, missing, healthy)

	response, body := fixture.do(t, http.MethodGet, "/simple/six/", map[string]string{"Accept": "text/html"})
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", response.StatusCode)
	}
	want := string(simpleHTML(fixture.server.BaseURL() + "/packages/"))
	if string(body) != want {
		t.Errorf("body = %q\nwant %q", body, want)
	}
	for _, mirror := range []*fakeMirror{failing, missing, healthy} {
		if got := mirror.count(simplePath); got != 1 {
			t.Errorf("mirror %s requests = %d, want 1", mirror.url(), got)
		}
	}

	response, _ = fixture.do(t, http.MethodGet, "/simple/absent/", map[string]string{"Accept": "text/html"})
	if response.StatusCode != http.StatusBadGateway {
		t.Errorf("status for index missing everywhere = %d, want 502", response.StatusCode)
	}
}

func TestSimple_HealthAndFirstByteBudget(t *testing.T) {
	for _, tc := range []struct {
		name     string
		behavior mirrorBehavior
		expire   int
		want     string
	}{
		{"headers", mirrorBehavior{gate: make(chan struct{})}, 1, "timeout"},
		{"first byte", mirrorBehavior{hang: true}, 2, "timeout"},
		{"request timeout", mirrorBehavior{status: 408}, 0, "timeout"},
		{"rate limited", mirrorBehavior{status: 429}, 0, "http_429"},
		{"unavailable", mirrorBehavior{status: 503}, 0, "http_5xx"},
		{"missing", mirrorBehavior{status: 404}, 0, ""},
		{"invalid index", mirrorBehavior{}, 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad, good := newFakeMirror(t, true), newFakeMirror(t, true)
			bad.put(simplePath, []byte("<html>proxy error</html>"))
			bad.behave(simplePath, tc.behavior)
			good.put(simplePath, simpleHTML(good.url()+"/packages/"))
			cfg := simpleConfig(bad, good)
			cfg.PackageHistory = relayPackageHistory(t)
			cfg.Upstreams[RouteSimple][0].Key = "pypi"
			cfg.Upstreams[RouteSimple][1].Key = "aliyun"
			// 同一请求按响应头、首字节顺序创建定时器，直接触发指定的一只。
			n := 0
			timers := func(delay time.Duration) timer {
				n++
				if n != tc.expire {
					return newRuntimeTimer(delay)
				}
				if delay != 3*time.Second {
					t.Errorf("budget = %v, want 3s", delay)
				}
				fired := &fakeTimer{c: make(chan time.Time, 1)}
				fired.fire()
				return fired
			}
			f := startFixture(t, fixtureOptions{cfg: cfg, internals: internals{timers: timers}}, bad, good)
			response, body := f.do(t, http.MethodGet, relayPath(simplePath), nil)
			if response.StatusCode != http.StatusOK || !validProjectIndex(body) || good.countAll() != 1 {
				t.Fatalf("index response = %d, backup calls = %d", response.StatusCode, good.countAll())
			}
			for _, m := range []*fakeMirror{bad, good} {
				for _, req := range m.recorded() {
					if req.rangeSpec != "" || req.method != http.MethodGet {
						t.Fatalf("index used %+v", req)
					}
				}
			}
			state := cfg.PackageHistory.Snapshot(t.Context())
			if got := state.Sources["pypi"].LastFailureKind; got != tc.want || state.LastSuccessfulSource != "" {
				t.Fatalf("state = %+v, want failure %q without artifact preference", state, tc.want)
			}
		})
	}
}

func TestSimple_ArtifactRefreshPreservesIndexQueue(t *testing.T) {
	h := relayPackageHistory(t)
	catalog, err := mirror.DefaultCatalog()
	if err != nil {
		t.Fatal(err)
	}
	base, err := mirror.BuildPlan(catalog, h.Policy, mirror.KindPackageIndex)
	if err != nil {
		t.Fatal(err)
	}
	e := &engine{cfg: Config{PackageHistory: h}, upstreams: PackageUpstreams(h.Plans(t.Context(), base)), strikes: make(map[Route]map[string]int)}
	before := e.routeUpstreams(t.Context(), RouteSimple)
	order := e.routeUpstreams(t.Context(), RoutePackages)
	order[0], order[1] = order[1], order[0]
	e.setUpstreams(RoutePackages, order)
	fast, ok := catalog.Source(mirror.KindPackageIndex, "tencent")
	if !ok {
		t.Fatal("missing built-in source")
	}
	h.RecordProbe(t.Context(), []mirror.ProbeResult{{Source: fast, OK: true, BytesPerSecond: 8 << 20, TTFB: time.Millisecond}})
	// 另一个进程刚写入的测量不能推翻当前中继已经收到的实测顺序。
	if got := e.routeUpstreams(t.Context(), RoutePackages); got[0].Key != order[0].Key {
		t.Fatalf("disk snapshot overrode active artifact order: %v", got)
	}
	// 制品探测结果可以为下一次启动预排序，但当前回环索引应继续跟随后端已拿到的 HTTPS 列表。
	after := e.routeUpstreams(t.Context(), RouteSimple)
	for i, src := range before {
		if after[i].Key != src.Key {
			t.Fatalf("live index changed at position %d from %q to %q", i, src.Key, after[i].Key)
		}
	}
	h.RecordFailure(t.Context(), "pypi", "", "timeout")
	if got := e.routeUpstreams(t.Context(), RouteSimple); got[0].Key != before[1].Key {
		t.Fatalf("cooled official must fall back to original next index: %+v", got)
	}
}

func TestSimple_OfficialReturnsAfterCooldown(t *testing.T) {
	h := relayPackageHistory(t)
	now := time.Now()
	h.Clock = func() time.Time { return now }
	h.RecordFailure(t.Context(), "pypi", "", "timeout")
	catalog, err := mirror.DefaultCatalog()
	if err != nil {
		t.Fatal(err)
	}
	base, err := mirror.BuildPlan(catalog, h.Policy, mirror.KindPackageIndex)
	if err != nil {
		t.Fatal(err)
	}
	// 启动时官方在冷却组。常驻中继不能等下次重启才恢复撤包核验优先级。
	e := &engine{cfg: Config{PackageHistory: h}, upstreams: PackageUpstreams(h.Plans(t.Context(), base))}
	if got := e.routeUpstreams(t.Context(), RouteSimple); got[0].Key == "pypi" {
		t.Fatalf("cooled source first: %+v", got)
	}
	now = now.Add(2 * time.Minute)
	if got := e.routeUpstreams(t.Context(), RouteSimple); got[0].Key != "pypi" {
		t.Fatalf("official did not recover: %+v", got)
	}
}

func TestSimple_PreservesArtifactPreferenceAndRereadsHistory(t *testing.T) {
	root := t.TempDir()
	layout, err := config.NewLayout(root, root)
	if err != nil {
		t.Fatal(err)
	}
	official, first, next := newFakeMirror(t, false), newFakeMirror(t, false), newFakeMirror(t, false)
	official.put(simplePath, []byte("<html>proxy error</html>"))
	first.put(simplePath, simpleHTML(first.url()+"/packages/"))
	next.put(simplePath, simpleHTML(next.url()+"/packages/"))
	cfg := simpleConfig(official, first, next)
	for i, key := range []string{"pypi", "aliyun", "tencent"} {
		cfg.Upstreams[RouteSimple][i].Key = key
	}
	history := &mirror.PackageHistory{Layout: layout}
	cfg.PackageHistory = history
	fixture := startFixture(t, fixtureOptions{cfg: cfg}, official, first, next)
	get := func() {
		response, _ := fixture.do(t, http.MethodGet, "/simple/six/", nil)
		if response.StatusCode != http.StatusOK {
			t.Fatalf("status = %d", response.StatusCode)
		}
	}
	get()
	if first.countAll() != 1 || next.countAll() != 0 {
		t.Fatal("did not stop at the first valid index")
	}
	// 制品或求解刚成功也不能跳过未冷却的官方索引，只有短期故障才下调。
	get()
	history.Remember(t.Context(), "tencent", "")
	official.put(simplePath, simpleHTML(official.url()+"/packages/"))
	get()
	if key := history.Snapshot(t.Context()).LastSuccessfulSource; key != "tencent" {
		t.Fatalf("official index replaced artifact preference with %q", key)
	}
	if official.countAll() != 3 || first.countAll() != 2 || next.countAll() != 0 {
		t.Fatalf("history displaced official metadata: %d/%d/%d", official.countAll(), first.countAll(), next.countAll())
	}
	history.RecordFailure(t.Context(), "pypi", "", "timeout")
	history.RecordFailure(t.Context(), "aliyun", "", "slow")
	get()
	if official.countAll() != 3 || first.countAll() != 2 || next.countAll() != 1 {
		t.Fatalf("request counts = %d/%d/%d", official.countAll(), first.countAll(), next.countAll())
	}
}
