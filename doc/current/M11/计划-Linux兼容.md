# Linux 兼容逐 commit 实施计划

日期：2026-12-02；用户授权直接在 feat/linux 主工作区开发并本地提交。

| 顺序 | 提交 | 文件边界 | 红灯测试 / 绿灯能力 |
| --- | --- | --- | --- |
| 1 | docs: 明确 Linux 双架构适配与提交计划 (T11.1) | 架构、任务、current/M11 与导航 | 文档先行、矩阵完整 |
| 2 | feat: 实现 Linux 文件系统与状态事务 (T11.2) | filesystem、config 平台路径、state PID 平台入口 | TestPOSIXDirectory_RejectSymlink、TestPOSIXDelete_ProtectUserData、TestPOSIXState_AtomicRoundTrip、TestPOSIXState_ConcurrentWriters；逐段链接拒绝、原子发布 |
| 3 | feat: 实现 Linux 租约与进程树监督 (T11.3) | lock、process、state PID、cmd guardian 入口 | TestPOSIXLock_Conflict、TestPOSIXLock_ProcessDeathRecoversLease、TestPOSIXProcess_HostDeath、TestPOSIXProcess_DetachedSession、TestPOSIXProcess_GuardianDeathFailsClosed；内核租约与 session 回收 |
| 4 | feat: 接通 Linux 部署与后端应用服务 (T11.4) | uv、backend、doctor、cleanup、config、gitrepo 平台测试 | TestPOSIXBootstrap_RoundTrip、TestPOSIXRunner_DrainsBeforeClose、TestPOSIXBackend_RealRuntimeLifecycle；全命令接线并保留主线 |
| 5 | test: 补齐 Linux 故障恢复与真实链路验收 (T11.6) | filesystem 崩溃测试、集成测试夹具与验证入口 | TestLinuxState_ProcessCrash、TestLinuxFilesystem_CrossDevice、TestIntegration_LinuxRuntimeLifecycle；断点恢复与真实部署 |
| 6 | ci: 建立 Windows 与 Linux 全量验证门禁 (T11.7) | ci.yml、验证脚本、release 验证测试 | TestLinuxVerification_FailurePropagation、TestLinuxVerification_Matrix；三平台原生门禁、只读格式检查 |
| 7 | ci: 接通 Linux 双架构发行与资产验收 (T11.5) | release.yml、发行脚本与 release 测试 | TestReleaseAssets_CompleteMatrix；三目标完整集合/摘要/签名/下载冒烟 |
| 8 | docs: 记录 Linux 全部门禁与验收结果 | 任务、验收记录、归档与导航 | 最终提交证据完整，缺证据不勾选 |

每个切片先移植一个行为测试，确认预期能力缺失红灯，再实现并逐个补齐测试。
红灯日志中允许本平台尚缺基础实现导致的构建失败，必须明确缺失符号且不是拼写错误。
定向使用 -v，检查退出 0、出现 --- PASS: 且没有 [no tests to run]。
每个 Task 代码提交后独立审查；Critical/Important 单独 fix 提交，未修复不进入下一 Task。
只 git add 该 Task 明确文件；提交签名，不 --no-verify，不混入其他 worktree 内容。

## 验证命令

Linux 命令统一 GOTOOLCHAIN=go1.26.11、GOCACHE=/tmp/auto-mas-linux-verify、
AUTO_MAS_TELEMETRY=disabled。构建基础尚未齐全时记录已知阻塞，不能声称全仓绿灯。

```bash
go vet ./...
go build -buildvcs=false ./...
go test ./... -count=1
go test -race ./... -count=1
go test ./internal/protocol ./internal/lock ./internal/state ./internal/process -count=100
go run golang.org/x/vuln/cmd/govulncheck@v1.9.0 ./...
git diff --check
```

最终脚本以 git ls-files 限定格式检查和扫描，不递归其他 worktree。Windows 原生命令逐条
检查 LASTEXITCODE，CGO 前提升 GCC PATH；只读检查格式。发布/签名/CNB 外发逐次授权，
授权前给出 tip 和实际全部待推送祖先数量；交叉编译只作为编译证据。

## 当前分支提交与待验收项

- T11.2 崩溃断点为 `4847da0`，接续跨设备拒绝 `09ff23c`。
- T11.6 测试及可重复入口为 `52b0e61`、`8ca78ea`。
- T11.7 基础矩阵及官方资产、自托管入口为 `6af1642`、`b6a6161`。
- T11.5 发行集合及下载资产身份校验为 `1aa42fc`、`2a24181`。
- 实际证据与待验收项见 [Linux 双架构验收记录](./验收-Linux兼容.md)。
