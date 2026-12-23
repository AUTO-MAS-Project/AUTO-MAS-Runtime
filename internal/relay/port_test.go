package relay

import (
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
)

// occupyPort 占住一个回环端口直到测试结束。
func occupyPort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("occupy loopback port: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	return listenerPort(t, listener)
}

// freePort 返回一个当前可绑定的回环端口；取自各平台动态端口区之外，避免释放后被并行测试的 :0 抢走。
func freePort(t *testing.T) int {
	t.Helper()
	for port := 21000; port < 32000; port++ {
		listener, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
		if err != nil {
			continue
		}
		if err := listener.Close(); err != nil {
			t.Fatalf("release loopback port: %v", err)
		}
		return port
	}
	t.Fatal("no free loopback port between 21000 and 32000")
	return 0
}

func listenerPort(t *testing.T, listener net.Listener) int {
	t.Helper()
	address, ok := listener.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("listener addr = %v, want TCP", listener.Addr())
	}
	return address.Port
}

func TestStart_PreferredPorts(t *testing.T) {
	mirror := newFakeMirror(t, true)
	mirror.put("packages/"+cachedWheel, testContent(64, 1))
	tests := []struct {
		name  string
		ports func(t *testing.T) (ports []int, want int)
	}{
		{name: "first free", ports: func(t *testing.T) ([]int, int) {
			port := freePort(t)
			return []int{port, occupyPort(t)}, port
		}},
		{name: "first occupied", ports: func(t *testing.T) ([]int, int) {
			occupied, port := occupyPort(t), freePort(t)
			return []int{occupied, port}, port
		}},
		{name: "all occupied", ports: func(t *testing.T) ([]int, int) {
			return []int{occupyPort(t), occupyPort(t)}, 0
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ports, want := test.ports(t)
			cfg := loopbackConfig(mirror)
			cfg.Ports = ports
			fixture := startFixture(t, fixtureOptions{cfg: cfg}, mirror)
			got := listenerPort(t, fixture.server.listener)
			if want != 0 && got != want {
				t.Fatalf("port = %d, want %d from %v", got, want, ports)
			}
			if want == 0 && slices.Contains(ports, got) {
				t.Fatalf("port = %d, want one outside %v", got, ports)
			}
			if response, _ := fixture.get(t, "/packages/"+cachedWheel); response.StatusCode != http.StatusOK {
				t.Fatalf("status = %d, want 200", response.StatusCode)
			}
		})
	}
}

// TestStart_ReusesPortAfterClose 锁定服务过请求的中继关闭后，下一次会话能立刻绑回同一端口。
func TestStart_ReusesPortAfterClose(t *testing.T) {
	mirror := newFakeMirror(t, true)
	mirror.put("packages/"+cachedWheel, testContent(64, 1))
	port := freePort(t)
	for session := range 3 {
		cfg := loopbackConfig(mirror)
		cfg.Ports = []int{port}
		fixture := startFixture(t, fixtureOptions{cfg: cfg}, mirror)
		if got := listenerPort(t, fixture.server.listener); got != port {
			t.Fatalf("session %d port = %d, want %d", session, got, port)
		}
		fixture.get(t, "/packages/"+cachedWheel)
		if err := fixture.server.Close(); err != nil {
			t.Fatalf("Close() error = %v", err)
		}
	}
}

func TestStart_RejectsInvalidPort(t *testing.T) {
	mirror := newFakeMirror(t, true)
	for _, port := range []int{-1, 0, 65536} {
		cfg := loopbackConfig(mirror)
		cfg.StagingDir = filepath.Join(t.TempDir(), "relay")
		cfg.Ports = []int{port}
		server, err := Start(t.Context(), cfg, Deps{})
		if err == nil {
			_ = server.Close()
			t.Errorf("Start() with port %d succeeded, want an error", port)
		}
	}
}
