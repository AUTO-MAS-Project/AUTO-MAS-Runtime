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
| 真实发布版环境切换 | `bootstrap --if-needed`、`dependencies check`、`backend supervise --mode managed` | CachyOS amd64 同一临时受管根完成 `v5.7.0 → v5.8.0-beta.1 → v5.7.0`。三次 bootstrap 均为 `ready_to_start`，依赖检查确认锁文件已校验且依赖同步，激活提交与远端一致。降级后的真实后端就绪并经 stdin EOF 正常关闭，退出 0。 |
| 发行配置 | `TestReleaseAssets_CompleteMatrix`、Linux 二进制 smoke | 用临时 PowerShell 验证三资产集合，覆盖缺失、额外与摘要变更。已构建并运行本地 Linux 二进制，错误的提交标识被拒绝。工作流与脚本 PowerShell AST 检查通过。 |
| 交叉构建 | `GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -buildvcs=false ./...`、对应 Windows amd64 命令 | 两次退出 0，仅记录编译证据。 |

## Ubuntu 真实后端前置条件

精简容器需安装 `libgl1` 和 `libglib2.0-0t64`。AUTO-MAS 快照 `e57b90db1` 使用的 OpenCV 在缺少 `libGL.so.1` 时会在就绪前退出。此时官方 uv、bootstrap 和依赖检查仍可通过，后端启动需单独验证。

## 未验收

- Ubuntu 24.04 amd64/arm64 原生全量门禁及双架构真实 AUTO-MAS 来回升级、降级和真实游戏/模拟器脱离。现有 Git 组件测试覆盖版本切换和恢复，真实后端用例运行单个源快照。
- Windows 托管/项目自托管原生回归，真实 Lite/Full 与 Electron 验收，以及 AUTO-MAS 侧发布和更新入口交接。
- 关联同一个最终提交的 Windows Authenticode、GitHub 下载冒烟、CNB 同步和历史回填。各远端操作按仓库规则分别授权。
