package backend

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io"
	"sync"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/filesystem"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/mirror"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/process"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/relay"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/uv"
)

// RelaySession 是监督器消费的最小中继能力；生产实现是 *relay.Server。
type RelaySession interface {
	BaseURL() string
	SetUpstreams(route relay.Route, upstreams []relay.Upstream) error
	Close() error
}

// RelayStarter 启动一次受监督期间常驻的中继会话（增补 2 C17 第 8 条）。
type RelayStarter func(ctx context.Context, cfg relay.Config, deps relay.Deps) (RelaySession, error)

// productionRelayStarter 包装 relay.Start。
func productionRelayStarter(ctx context.Context, cfg relay.Config, deps relay.Deps) (RelaySession, error) {
	return relay.Start(ctx, cfg, deps)
}

// relayDiagnostics 把中继与后台测速的诊断送进监督日志。
//
// 中继在后端 Logger 建立之前就要起来（spawn 之前），因此诊断先缓冲，Logger 一旦建立（每次监督尝试各建一个）
// 就 attach 过来并冲刷；缓冲有上限，超出丢最旧的一条。
type relayDiagnostics struct {
	mu      sync.Mutex // 保护 logger 与 pending
	logger  Logger
	pending []string
}

const relayDiagnosticsBacklog = 64

func (d *relayDiagnostics) record(ctx context.Context, message string) {
	if d == nil {
		return
	}
	d.mu.Lock()
	logger := d.logger
	if logger == nil {
		if len(d.pending) >= relayDiagnosticsBacklog {
			d.pending = d.pending[1:]
		}
		d.pending = append(d.pending, message)
		d.mu.Unlock()
		return
	}
	d.mu.Unlock()
	_ = logger.Record(ctx, process.StreamRecord{Stream: "relay", Fragment: message, EndOfLine: true})
}

// attach 绑定当前监督尝试的 Logger 并冲刷缓冲；nil 表示解绑（尝试结束、Logger 已关闭）。
func (d *relayDiagnostics) attach(ctx context.Context, logger Logger) {
	if d == nil {
		return
	}
	d.mu.Lock()
	d.logger = logger
	pending := d.pending
	d.pending = nil
	d.mu.Unlock()
	if logger == nil {
		return
	}
	for _, message := range pending {
		_ = logger.Record(ctx, process.StreamRecord{Stream: "relay", Fragment: message, EndOfLine: true})
	}
}

// supervisedRelay 是一次监督期间的中继状态。
type supervisedRelay struct {
	session RelaySession
	cancel  context.CancelFunc
	workers sync.WaitGroup
}

// startSupervisedRelay 按本地快照启动中继，后台只刷新制品上游。中继无法启动时保留直连列表。
func (s *ManagedSupervisor) startSupervisedRelay(
	ctx context.Context,
	backendPort int,
	diagnostics *relayDiagnostics,
) (*supervisedRelay, uv.SupervisionInfrastructure, error) {
	history := mirror.PackageHistory{Layout: s.layout, Policy: s.deps.MirrorPolicy}
	plans, err := planSupervision(ctx, history, s.planFunc())
	if err != nil {
		return nil, uv.SupervisionInfrastructure{}, err
	}
	infrastructure := plans.infrastructure(s.layout)
	if s.deps.Relay == nil || s.deps.MirrorPolicy.Offline() {
		return nil, infrastructure, nil
	}
	upstreams := relay.PackageUpstreams(plans.packages, nil)
	for _, source := range plans.python.Sources() {
		upstreams[relay.RoutePython] = append(upstreams[relay.RoutePython], relay.Upstream{Key: source.Key(), Base: source.BaseURL() + "/"})
	}
	session, err := s.deps.Relay(ctx, relay.Config{
		PackageHistory: &history,
		StagingDir:     s.layout.RelayStagingDir(),
		Upstreams:      upstreams,
		Ports:          supervisedRelayPorts(s.layout.IdentityKey(), backendPort),
		ClientCache:    true,
	}, relay.Deps{PinStaging: func(ctx context.Context, dir string) (io.Closer, error) {
		return filesystem.EnsureManagedDirectory(ctx, s.layout, dir)
	}, Logger: relayLogger(diagnostics)})
	if err != nil {
		diagnostics.record(ctx, "relay start failed, backend keeps direct mirror lists: "+err.Error())
		return nil, infrastructure, nil
	}
	diagnostics.record(ctx, "relay listening at "+session.BaseURL())
	infrastructure.RelayBaseURL = session.BaseURL()
	r := &supervisedRelay{session: session}
	if ranker := s.deps.Ranker; ranker != nil && !plans.packages.HasRecentProbe {
		probeCtx, cancel := context.WithCancel(ctx)
		r.cancel = cancel
		// 探测器自身统一限制所有上游共用 3 秒，不能在主线程等待读锁或取样。
		r.workers.Go(func() {
			path := uv.ManagedPackageProbePath(probeCtx, history.Layout)
			ranked, err := ranker.ProbePackages(probeCtx, history, path)
			if probeCtx.Err() != nil {
				return
			}
			if err != nil {
				diagnostics.record(probeCtx, "package artifact probe failed, keeping initial order")
				return
			}
			updates := relay.PackageUpstreams(ranked, ranker.Results(mirror.KindPackageIndex))
			if err := session.SetUpstreams(relay.RoutePackages, updates[relay.RoutePackages]); err != nil {
				diagnostics.record(probeCtx, "package upstream refresh failed, keeping initial order")
			}
		})
	}
	return r, infrastructure, nil
}

// close 先取消并等待探测，保证中继关闭后不再有上游更新。
func (r *supervisedRelay) close() error {
	if r == nil {
		return nil
	}
	if r.cancel != nil {
		r.cancel()
	}
	r.workers.Wait()
	return r.session.Close()
}

// relayLogger 把中继引擎的日志转成监督日志里的 relay 流记录（经缓冲 sink）。
func relayLogger(diagnostics *relayDiagnostics) func(level, message string, fields map[string]any) {
	if diagnostics == nil {
		return nil
	}
	return func(level, message string, fields map[string]any) {
		diagnostics.record(context.Background(), fmt.Sprintf("[%s] %s %v", level, message, fields))
	}
}

// planFunc 返回监督器使用的尝试顺序来源：有测速器用它，否则目录顺序。
func (s *ManagedSupervisor) planFunc() mirror.PlanFunc {
	if s.deps.Ranker != nil {
		return s.deps.Ranker.PlanFunc()
	}
	return nil
}

const (
	// 首选端口避开 Windows 默认动态端口区（49152 起）：Hyper-V 每次开机都会在其中划走不同的保留段。
	supervisedRelayPortBase  = 40000
	supervisedRelayPortCount = 7000
	supervisedRelayPortTries = 4
)

// supervisedRelayPorts 由 app root 的词法身份推出常驻中继的首选端口，并去掉受监督后端自己的端口。
//
// uv 按索引地址给缓存分目录，端口固定后运行池重建才能找到上次的缓存（增补 2 C17 第 10 条）。
func supervisedRelayPorts(identityKey string, backendPort int) []int {
	digest := sha256.Sum256([]byte(identityKey))
	ports := make([]int, 0, supervisedRelayPortTries)
	for i := range supervisedRelayPortTries {
		port := supervisedRelayPortBase + int(binary.BigEndian.Uint16(digest[2*i:]))%supervisedRelayPortCount
		if port != backendPort {
			ports = append(ports, port)
		}
	}
	return ports
}
