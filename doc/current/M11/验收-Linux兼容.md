# Linux 双架构验收记录

本地代码提交为 `2a24181`。实施在 `feat/linux` 主工作区完成。支持目标为 Ubuntu 24.04 LTS amd64/arm64。

| 门禁 | 命令或用例 | 本地证据 |
| --- | --- | --- |
| 基础与并发 | `bash scripts/verify-linux.sh` | CachyOS amd64、Go 1.26.11。格式、vet、build、全仓测试、全仓 race、protocol/lock/state/process 重复 100 次均通过。最终脚本退出 0，包含真实二进制 NDJSON 冒烟与 diff 检查。 |
| Ubuntu 24.04 amd64 容器 | `bash scripts/verify-linux.sh` | 对 `2f95480` 使用只读工作区运行，容器退出 0。使用 CachyOS 宿主内核，单列为 Ubuntu 用户空间证据。 |
| 漏洞 | `go run golang.org/x/vuln/cmd/govulncheck@v1.9.0 ./...` | 单独重试退出 0，无可达漏洞。 |
| 状态与挂载 | `go test ./internal/filesystem -run 'TestLinuxState_ProcessCrash\|CrossDevice' -v -count=1` | 四个强杀断点和跨设备拒绝通过。 |
| 真实依赖和后端 | `bash scripts/verify-linux-integration.sh` | 等价 Go 命令退出 0。官方 Linux amd64 uv 资产、真实 Python/锁定依赖、同版本再次 bootstrap、重建、managed 就绪及 stdin EOF 后关闭、显式脱离夹具、doctor 通过。源快照为 AUTO-MAS `e57b90db1`。 |
| Ubuntu 24.04 amd64 真实后端 | `bash scripts/verify-linux-integration.sh` | 对 `c80946f` 使用补齐系统库的容器执行，退出 0。源快照 `e57b90db1`，后端 `v5.9.0-beta.1`。官方 uv、bootstrap、依赖重建、两次就绪与 EOF 关闭、显式脱离夹具、doctor 通过。 |
| 真实发布分支源码切换 | `workspace sync --version` | 在 CachyOS amd64 对 `e60abcf` 执行首次同步 `v5.7.0`、升级至 `v5.8.0-beta.1`、降级至 `v5.7.0`。三次均成功，激活提交依次为 `77ba7a2d5`、`b999b609d`、`77ba7a2d5`，与 GitHub 远端分支一致。环境同步与运行状态单列。 |
| 真实发布版环境切换 | `bootstrap --if-needed`、`dependencies check`、`backend supervise --mode managed` | CachyOS amd64 同一临时受管根完成 `v5.7.0 → v5.8.0-beta.1 → v5.7.0`。三次 bootstrap 均为 `ready_to_start`，依赖检查确认锁文件已校验且依赖同步，激活提交与远端一致。降级后的真实后端就绪并经 stdin EOF 正常关闭，退出 0。此次历史记录仅包含降级后的监督验收。 |
| 发行配置 | `TestReleaseAssets_CompleteMatrix`、Linux 二进制 smoke | 用临时 PowerShell 验证三资产集合，覆盖缺失、额外与摘要变更。已构建并运行本地 Linux 二进制，错误的提交标识被拒绝。工作流与脚本 PowerShell AST 检查通过。 |
| 交叉构建 | `GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -buildvcs=false ./...`、对应 Windows amd64 命令 | 两次退出 0，仅记录编译证据。 |

## Ubuntu 真实后端前置条件

精简容器需安装 `libgl1` 和 `libglib2.0-0t64`。AUTO-MAS 快照 `e57b90db1` 使用的 OpenCV 在缺少 `libGL.so.1` 时会在就绪前退出。此时官方 uv、bootstrap 和依赖检查仍可通过，后端启动需单独验证。

## 门禁入口

- `bash scripts/verify-official-linux-uv.sh` 根据本机架构下载并验收固定版本的官方 uv。
- `bash scripts/verify-linux-integration.sh snapshot` 使用权威 AUTO-MAS 工作区的 HEAD 快照，保留原有同版本 bootstrap、依赖重建、监督与脱离测试。
- `bash scripts/verify-linux-integration.sh release-round-trip` 使用 `AUTO_MAS_LINUX_BASE_VERSION`、`AUTO_MAS_LINUX_BASE_SHA`、`AUTO_MAS_LINUX_UPGRADE_VERSION` 和 `AUTO_MAS_LINUX_UPGRADE_SHA`。SHA 必须是完整的发布分支提交 ID。同一个临时受管根依次完成首装、升级、降级，三轮都校验 SHA、依赖状态、managed 就绪和 stdin EOF 后正常停止。
- `bash scripts/verify-linux-integration.sh package-layouts` 在各自的临时受管根验证 Lite、预置正确工具链的 Full、预置错版工具链的 Full。错版 uv 使用可执行测试替身，错版 Python 由真实 uv 安装。正确工具链复用时核对可执行文件身份和元数据。
- 集成脚本要求 `AUTO_MAS_UV_INTEGRATION_ARCHIVE` 指向本架构官方归档。快照和布局模式还要求 `AUTO_MAS_LINUX_BACKEND_SOURCE`。JSON 日志路径由脚本打印，官方 uv、入口用例及其必跑子用例都须有独立的 `pass` 记录。

## 候选 `d517eac` 本地复核（2026-12-03）

以下执行于 CachyOS amd64，Go 1.26.11。日志保留在本地 `.worktrees/linux-gate-scratch/tmp/`。

| 门禁 | 结果 | 日志或命令 |
| --- | --- | --- |
| CI 表达式 | `actionlint` 1.7.12 拒绝原双引号表达式，修正后校验退出 0。 | `actionlint -shellcheck= -pyflakes= .github/workflows/ci.yml` |
| 基础与并发 | 候选的格式、vet、build、全仓测试、全仓 race 及四包重复 100 轮均通过。全量脚本在请求漏洞库时遇到 EOF，退出 1。相同固定版漏洞扫描和脚本末尾的 NDJSON 冒烟分别重跑，退出 0，扫描发现 0 个可达漏洞。 | `candidate-d517eac-full-gates.log`、`candidate-vuln-retry.log`、`candidate-release-smoke.log` |
| 状态与监督 | 四个状态强杀断点、跨设备拒绝、Runtime 真实二进制监督夹具通过，含 EOF、控制关停、关停超时与单次重启。 | `native-targets.log` |
| 官方 uv | 独立官方资产入口下载并校验 Linux amd64 资产，退出 0。 | `official-uv.log` |
| 真后端快照 | 候选对 AUTO-MAS `e57b90db1cdc23836c98b0ebfabc5dfec82fb951` 的独立导出通过。包含依赖重建、两次后端正常关闭、Python 脱离夹具和 doctor。 | `candidate-d517eac-snapshot.log` |
| 发布版往返 | Linux 运行时代码与候选一致。首装及降级为 `v5.7.0` / `77ba7a2d599ab83bdf24fdbacf6d0d235ccecf5f`，升级为 `v5.8.0-beta.1` / `b999b609d6cc90948ab14d09cc9bb706cb2d5ca9`。三轮均通过 SHA、依赖、managed 就绪和 EOF 正常退出断言。 | `roundtrip-strict.log` |
| Lite / Full 布局 | 三个子用例和官方 uv 均有独立 `pass`，脚本退出 0。测试使用 Runtime CLI 和真实后端快照构造临时布局。 | `package-layouts-final.log` |
| 本地发行资产脚本 | 缺失、额外资产用例通过。CachyOS 上 PowerShell 7.5.2 在完整集合及错误摘要用例的写入阶段报 SIGBUS，复跑仍出现，当前候选缺少该项通过证据。 | `release-assets-final.log` |

## 未验收

- Ubuntu 24.04 amd64/arm64 原生全量门禁及双架构真实 AUTO-MAS 来回升级、降级和真实游戏/模拟器脱离。原生 Ubuntu 双架构须针对同一候选提交复跑。
- Windows hosted 与项目自托管原生回归待推送和分别授权触发。桌面验收缺实际 Linux Lite/Full 安装包和 AUTO-MAS 侧更新入口交接，真实游戏或模拟器的显式脱离待设备联调。
- 同一候选的原生三目标发行资产、Windows Authenticode、GitHub 下载冒烟、CNB 双端哈希及历史对账仍待验收。远端操作按仓库规则分别授权。T11.5、T11.6 和 T11.7 保留未完成状态。
