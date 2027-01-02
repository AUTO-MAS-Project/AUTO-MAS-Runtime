# macOS 双架构逐提交门禁

从当前分支 `fix/macos-arm64-native-followup` 继续。PR #54 来源分支推进至 `47480f9`，
合入 #53 的两笔监督提交。本分支从共同基线 `e6fc0e5` 继续，已通过 `e8b42ed` 和
`f84f775` 继承同两笔改动。编号 C01～C25 是实施顺序，任务名称用于区分历史上重号的 POSIX 主线与 macOS 子线。
新增行为先跑正常入口红灯，每项绿灯记录候选 SHA、命令、退出码、系统/架构、卷模式和 CI job。
架构测试矩阵复用共用用例，Windows 专属系统 API 用例在 Windows 执行，Darwin 用对应原生用例验收。

## 生产 guard 布局

生产监督接入继承 PR #53 两笔提交。每个操作在 `/private/tmp` 下获取唯一的
`auto-mas-guard-*` 临时目录（0700），使用 `owner.sock` 和 `job.plist`（0600）。
临时 job 按会话选择 `gui/<uid>`（Aqua）或 `user/<uid>`（Background），以独占标签标识。
启动确认须校验对端 UID/PID、代次和所有者关联。先建立回收边界再运行 uv。
关闭和握手失败按该次标签撤销 job，清理本次 socket/plist/目录并验证受管组退出。
恢复流程不得扫描或删除其他会话的临时文件。

## 提交与验收矩阵

| 提交 | 门禁与证据 |
| --- | --- |
| C01 基线 | 快进包含原提交和 #54；检查 Windows 复用参数及已有 Darwin 测试。 |
| C02 契约 | macOS 15 及以上双架构，ARM64 增测 macOS 26；登记生产 IPC 和门禁归属。 |
| C03 CLI 边界 | `TestPlatformCommandError`、`TestPlatformCommandRegistry`、`TestExecute_PlatformBoundary`；覆盖注册命令、未开放命令的零副作用及 NDJSON 契约。 |
| C04 文件系统 | 双 APFS、别名与 Unicode、拒绝根/链接/未知卷、跨设备、下载发布、受控删除、根外哨兵。 |
| C05 锁/PID | 双实例、别名同锁、异根、staging、holder 退出及 PID 复用与未知身份。 |
| C06 状态 | 逐阶段强杀、旧/新/未知对象、并发、条件删除与恢复标志；断电耐久性单列证据。 |
| C07/C08 监督 | 继承 `c80066c` 与 `b6d6d69`，复验真实域、启动、断连、强杀、脱离与资源收口。 |
| C09 源码桌面 | Apple Silicon 两种开发环境、动态端口、健康、控制与真 Electron 退出。 |
| C10 日志遥测 | 双流、UTF-8、截断、分卷、sink 故障、离线和禁用零外发。真实 Darwin Runtime 验收同一长行跨 128 MiB 分卷及 NDJSON 独立截断。 |
| C11 官方 uv | Intel/ARM64 制品、固定哈希、解包、真实版本与负例。受管 uv 的 Mach-O 架构必须与 Runtime 一致。 |
| C12 环境 | environment check/ensure/repair、精确 Python、链接身份、离线与取消。受管 venv 的解释器复用前校验 Mach-O 架构。 |
| C13 网络规划 | marker/wheel、镜像、测速、中继、回退、TLS 和字节进度。 |
| C14 诊断 | doctor 与远端 workspace check；只读目录树对比和真实二进制冒烟。Darwin 诊断区分工具和 venv 的架构错误。 |
| C15 Git | stage/sync、HTTPS 浅克隆、alpha/正式、升降级与中断恢复。 |
| C16 依赖 | check/sync/rebuild、真实锁、重建、取消与失败状态。macOS 同步前校验已有解释器，同步成功后复验解释器再标记就绪。 |
| C17 初始化 | bootstrap、按需复用、环境破损、阶段顺序和重试。 |
| C18 维护 | repair/cleanup，协作锁、叶链接和用户/插件/诊断数据保护。 |
| C19 监督 | Intel development 和双架构 managed，健康身份、重启、超时、脱离。原生 launchd 黑盒覆盖连续两次意外退出、两代持有输出管道的后代回收及无第三次启动。 |
| C20 CI | 三个 macOS 原生 runner 的全仓格式、vet、build、test、race、并发 100 轮。 |
| C21 原生故障 | ARM64 两系统双 APFS 100 轮，launchd 与实际崩溃恢复。状态强杀、Git 交换恢复、锁竞争、cleanup 和生产 launchd 的指定顶层用例必须各有 100 条 PASS。 |
| C22 全命令 | 同候选 Windows/Linux/macOS CI、协议矩阵及 Windows Electron 复用环境。 |
| C23 发布 | 最终 Mach-O 架构/部署目标、五资产清单、Windows 签名、下载后的 NDJSON。发布前比对 macOS 打包冒烟后保存的摘要，GitHub 的同一 ARM64 制品在 macOS 15 和 26 上验收。 |
| C24 桌面 | 两架构安装包、固定资产和 SHA-256、用户可写位置、Gatekeeper 及升级。 |
| C25 回写 | 授权后的 GitHub/CNB 下载、冒烟与双端摘要，同候选逐项登记。CNB 对应覆盖 macOS 15 Intel、macOS 15 ARM64 和 macOS 26 ARM64。 |

## 2026-12-02 本机实施记录

- C06（`5d18f4b`）：macOS 15.7.7 ARM64、Go 1.26.11。临时文件创建、文件同步、rename、目录同步、unlink、删除目录同步六个断点均由子进程确认后强杀。默认 APFS 与已挂载的大小写敏感 APFS 上，`TestPOSIXState_WriterKilledAtCutpoints` 各通过 20 轮 race，证明重新打开后的权威状态与后续写入。整机断电耐久性待单独验证。
- C07/C08（`e8b42ed`、`f84f775`）：继承 #53 两笔提交，并保留命令注册表、双架构能力断言及 NDJSON 零副作用检查。真实 launchd 测试覆盖 Runtime/guard 强杀、显式脱离与普通终止，退出码均为 0。
- C09（`6b4f00b`）：真实 Runtime 配合假 uv 与后端，通过 development 的 stdin EOF、显式 shutdown、超时强杀、单次重启及复用受管环境。复用用例匹配 uv 的受管解释器参数并检查源码目录未创建 `.venv`。真实 Python 后端及 Electron 握手待验。
- C10（`8f108ba`）：断 stdout 后再关 stdin 的黑盒先以 SIGPIPE 终止，修复后三轮 race 均保留后端优雅关闭并按 C13 报告退出码 20。复验 Darwin 日志文件、双流、UTF-8、关闭及离线遥测隔离、uv 子进程环境隔离。Windows 和 Linux amd64 入口交叉构建通过。
- C11（`cfd52fc`）：Darwin 与 Linux 共用官方 uv 制品验证步骤，托管 CI 缺少归档路径时失败。原生 ARM64 归档通过固定 SHA-256、解包、Mach-O 架构和 uv 版本实测。Intel 制品原生结果待托管 CI。
- C12（`c613d97`）：ARM64 分项开放只读 `environment check`，缺失根测试先以 `UNSUPPORTED_MODE` 红灯，放行后契约测试与真实离线二进制通过，根目录保持不存在。Intel 放行、真实受管 Python 安装和 `environment repair` 待验。
- 汇总：在 `c613d97` 上设置 `GITHUB_ACTIONS=true` 和本机官方 ARM64 归档路径，执行 `bash scripts/verify-posix.sh`，退出码 0。该脚本仍使用现阶段 Darwin 定向测试范围。双架构全仓、macOS 26、Windows 桌面回归及发行门禁继续待验。

## 2026-12-03 受管 Python 实机补证

- C12（`b168886`）：macOS 15.7.7 ARM64、Go 1.26.11。使用临时浅克隆和真实 Runtime，指定 `--mirror uv=github --mirror python=github environment repair`，从空受管环境安装官方 uv 0.12.3 和精确 CPython 3.12.13。退出码 0，NDJSON 最终结果为 `OK`，解释器为 ARM64 Mach-O。仓库与用户数据哨兵保留，未创建项目 venv，mutation 事务已清理。
- 同一环境中 `--offline environment check` 返回就绪 uv 与 Python 3.12.13，目录清单及普通文件的 SHA-256 前后一致。`--offline environment ensure` 保留 uv inode，无网络测速和下载字节事件，两条命令均退出 0。
- `TestEnvironmentRepair_PreservesStableState` 先因平台门返回 2，开放 ARM64 后通过。环境修复契约、stdin 取消和平台边界均通过定向 race，`go vet ./internal/cli` 与 `darwin/amd64` Runtime 交叉构建通过。Intel 二进制经 Rosetta 验证 `version`，Intel 原生修复和链接专项矩阵仍待验收。
- 独立临时根复跑真实修复，在收到首条带下载字节数的 `uv.download` 事件后发送 stdin `cancel`。Runtime 退出 130，NDJSON 序列连续且唯一末尾 `result` 为 `OPERATION_CANCELLED`，无 `.part` 或 mutation 事务残留，源码树及用户数据、项目 venv 哨兵保持完好。

## 2026-12-03 依赖规划与中继

- C13（`42561d2`）：macOS 使用当前系统的产品版本、Darwin 内核信息、目标架构及精确 CPython 版本规划依赖制品。先证明原实现选中要求 macOS 99 的 wheel，再验证修复后 macOS 15 只登记可用的 universal2 制品及准确字节数。新增 Intel、ARM64、macOS 26 和旧版 universal2 标签矩阵。
- 未知 marker、同名多版本、无兼容候选及并列候选标记为不可估算。真实同步入口回归验证此时不创建中继，改走既有逐源轮换，原锁及暂存边界保持正确。可估算锁仍通过回环 TLS 中继组件，覆盖错误制品校验、换源和取消。
- 本机 Go 1.26.11 的 UV、Relay、Mirror 定向 race、全仓 vet/build、Windows/Intel 交叉构建均退出 0。带官方 ARM64 uv 归档执行 `bash scripts/verify-posix.sh` 退出 0，脚本实际运行新增 Darwin 用例。Intel 和 macOS 26 托管运行及真正主项目依赖全部下载仍待验收。

## 2026-12-03 只读诊断与远端检查

- C14（`5918b98`）：Apple Silicon 的 `doctor` 和 `workspace check --remote` 契约测试先因平台门失败，放行后通过。远端 HTTPS 组件通过测试 CA 完成一次引用发现、零次 pack 请求。离线零请求；同提交、新提交、失败分类和取消均有定向用例。
- 在 macOS 15.7.7 ARM64 上，真实 Runtime 对已安装 uv/Python 的根执行 `doctor --offline`，正常完成 9 项检查，前后目录清单和普通文件 SHA-256 完全一致。真实 `workspace check --remote` 查询 GitHub 的 `release/v5.5.0-beta.3`，返回远端提交 `bd87438ba3caa9da5c3f1e3bef4b528f725146a9`、`updateAvailable=true`，目录与摘要完全一致。离线请求返回 `NETWORK_UNAVAILABLE`、退出 30；按既有失败诊断契约，仅新增 workspace check 日志。
- 带官方 ARM64 uv 归档的 `verify-posix.sh` 退出 0，已实际执行 doctor 二进制冒烟、CLI/诊断/远端组件定向 race。全仓 vet/build、Windows/Intel 交叉构建及 diff 检查通过。Intel 原生诊断和 macOS 26 仍待验证；Darwin 当前的遥测禁用策略保持原样。
- C15 基线：Darwin 原生 race 的浅克隆、Git 原子替换、Git 恢复组件矩阵和离线暂存激活用例通过，生产命令门待后续验收。

## 2026-12-03 暂存、同步和恢复

- C15（`1f22fc3`）：Apple Silicon 放行 `workspace stage / sync`，Intel 保留原门禁。CLI 契约先因 `UNSUPPORTED_MODE` 失败，放行后通过。Darwin 验证脚本纳入 Git HTTPS 组件、alpha 绑定、离线暂存激活及重命名中断恢复。
- 真实 ARM64 Runtime 在临时根从 GitHub 浅克隆 `release/v5.5.0-beta.2`。暂存后原 HEAD 不变，离线 `workspace sync` 激活 `5ce950909c5e68cb16fc2764fe60e91d71ff983b`，随后升级至 beta.3 的 `bd87438ba3caa9da5c3f1e3bef4b528f725146a9` 并降回 beta.2。四次退出 0，使用者数据与 venv 哨兵保留，三次激活均无临时 Git 目录或 mutation/update 事务残留。
- 独立临时根在真实 clone 阶段发送 stdin `cancel`，退出 130，唯一末尾 result 为 `OPERATION_CANCELLED`；原仓库、用户数据及无遗留事务检查通过。正式与 alpha 的两次重命名前后恢复用例在默认 APFS 各通过 10 轮 race，大小写敏感 APFS 上 Git 组件与恢复矩阵复验通过。
- `verify-posix.sh`、全仓 vet/build、Windows 与 Intel 交叉构建均退出 0。Intel/macOS 26 原生运行与实际 alpha 远端仍待验。用于 C15 的 beta.2 发布分支缺少依赖验收所需的 `.python-version` 和 `uv.lock`，C16 可使用含这两项的实际 AUTO-MAS 修订。

## 2026-12-03 依赖检查、同步和重建

- C16（`09f2932`、`d5d85aa`）：Apple Silicon 放行 `dependencies check / sync / rebuild`。真实 uv 创建的 `bin/python`、`python3`、`python3.12` 曾使重建以 `UNSAFE_REPARSE_POINT` 拒绝。修复仅识别受管 venv 的标准别名和位于已验证受管 Python 中的普通解释器，删除时复核链接身份及内容后只 unlink 条目。目录、未知链接、根外和悬空目标仍失败关闭。
- `dependencies check` 在启动 uv 锁校验前验证受管解释器。实机对根外链接返回 `DEPENDENCY_SYNC_FAILED`、退出 50；替代文件保持原样。真实 uv venv 正向检查通过，源码和 venv 的目录清单、文件摘要不变。
- 真实 ARM64 Runtime 从 `release/v5.8.0-beta.1` 的 `b999b609d6cc90948ab14d09cc9bb706cb2d5ca9` 建立工作区，以 uv 0.12.3 和 Python 3.12.13 同步完整原锁依赖。随后用已有缓存离线重建并删除 venv 哨兵。移走锁文件返回 `LOCKFILE_MISSING`，持久化 `environment_broken`；恢复原锁后离线重试成功到 `ready_to_start`。锁文件、项目文件、用户数据哨兵保留，mutation 事务收口。
- Darwin `verify-posix.sh`、三包定向 race、全仓 vet/build、Windows uv 测试交叉编译和 Intel Runtime 交叉构建均退出 0。大小写敏感 APFS 的标准链接与拒绝矩阵通过 20 轮 race。Intel/macOS 26 原生、真实锁过期及 C17 初始化编排待验。

## 2026-12-03 初始化与按需复用

- C17（`9af1e5e`）：Apple Silicon 放行 `bootstrap`。`TestBootstrapCommand_OrderAndStates` 先因平台门返回 2，放行后通过。Darwin 验证脚本覆盖初始化契约、alpha、按需复用、故障状态、镜像回退和依赖同步取消时的暂存清理。
- macOS 15.7.7 ARM64、Go 1.26.11，在独立临时根用真实二进制执行 `bootstrap --version v5.8.0-beta.1`，安装 uv 0.12.3、浅克隆 `b999b609d6cc90948ab14d09cc9bb706cb2d5ca9`、安装 Python 3.12.13、同步完整原锁，按此顺序到达 `ready_to_start`。
- 通过 `--offline bootstrap --version v5.8.0-beta.1 --if-needed` 复用健康环境，venv inode 不变且无依赖同步、Python 安装和网络测速事件。移走 `aiofiles` 的安装元数据后，重复命令从缓存恢复元数据，结果报告 `synchronized=true`。三次均退出 0，`hello` 在首行，`result` 唯一且位于末行，操作标识一致、序号连续。原锁、项目文件和用户数据哨兵的 SHA-256 一致，无 mutation/update 或临时仓库残留。
- 本机带官方 ARM64 uv 归档的 `verify-posix.sh`、CLI 定向 race、全仓 vet/build、Windows 与 Intel 交叉构建均退出 0。Intel 和 macOS 26 原生执行待验。

## 2026-12-03 修复与清理

- C18 repair（`c387a1c`）：Apple Silicon 开放 `repair`。契约先因能力门返回 2，放行后通过；CLI 定向 race 通过 repair 契约、阶段顺序、保护目录和九个阶段的失败重试用例。全仓 vet/build、Windows 与 Intel 交叉构建退出 0。
- macOS 15.7.7 ARM64 在临时受管根执行真实 `repair`。离线缺少可用 uv 下载缓存时返回 `NETWORK_UNAVAILABLE`、退出 30，进入 `environment_broken`。随后联网重试，重新取得固定 uv 0.12.3 和 Python 3.12.13，重建 venv 并同步完整原锁。退出 0，唯一末行 `result` 为 `OK` 和 `ready_to_start`。原锁、项目文件与用户数据的 SHA-256 一致，无 mutation 事务残留。
- C18 cleanup 红灯为 `TestCleanup_NoTransactionDoesNotCreateRuntimeState`。首次取得 Darwin mutation 租约会创建稳定锁目录，因此需要在只报告无事务遗留目录且没有可删除目标时走只读路径。扫描前后都须确认状态目录缺失。存在任何可删除目标、状态目录出现或无法验证时走原持锁路径，并在锁内重新枚举。见 [T11.5 验证记录](验证-T11.5-macOS锁状态与恢复.md)。
- C18 cleanup（`4f92b4c`、`ed3b6ec`）：同时修复 Darwin uv 缓存中 archive 叶链接的清理。扫描与删除复核链接身份及内容，仅 unlink 条目。普通缓存、未知链接和外部目标保留原安全判断。清理服务与文件系统全包 race、CLI 契约和锁冲突定向 race 均退出 0。默认 APFS 与大小写敏感 APFS 上，无事务、部分失败、缓存叶链接和两类锁冲突用例各通过 100 轮 race。
- 真实 ARM64 二进制清除四类缓存并退出 0，用户数据、池目录、插件、新旧诊断日志及缓存链接指向的根外哨兵 SHA-256 一致。独立无事务遗留目录返回 `GIT_REPO_CLEANUP_FAILED`、退出 40，完整保留原目录且没有创建 `runtime-state`。两个场景均返回唯一末行 `result`。Intel/macOS 26 原生待验。

## 2026-12-03 受管监督

- C19（`e8e1bcc`）：Apple Silicon 放行 managed `backend supervise`。正常 CLI 契约先因平台门返回 2，放行后通过。真实二进制通过 launchd 启动受管进程，在动态端口覆盖健康身份校验、stdin EOF、显式 shutdown 超时强制回收、单次重启和错误提交拒绝。错误提交返回 `BACKEND_IDENTITY_MISMATCH`、退出 60，未进入 `running`。
- 原生 process race 覆盖 Runtime/guard 被终止后的回收及显式脱离，CLI race 覆盖控制契约和无遥测行为，health race 覆盖版本、提交与协议身份错误。全仓 vet/build 和 Windows、Linux、Intel 交叉构建均退出 0。Intel development/managed 原生执行及 macOS 26 托管结果待验。
- 从 `e8e1bcc` 启动的稳定门禁复跑使用官方 ARM64 uv 归档，`verify-posix.sh` 退出 0。日志实证 cleanup 契约和真实受管监督用例通过，无语法错误或空定向测试。

## 2026-12-03 原生全仓门禁

- C20（`bae3f72`）：macOS 15/26 ARM64 的 CI 执行全仓格式、vet、build、普通测试、race 及四包 100 轮并发检查。workflow 校验实际系统大版本和架构。Intel runner 仍执行已有能力的定向验证与官方 Intel uv 制品校验，待 Intel 原生功能门补齐后切全仓。
- 在 macOS 15.7.7 ARM64、Go 1.26.11 上，全仓 `go test ./... -count=1`、`go test -race ./... -count=1` 和 `go test ./internal/protocol ./internal/lock ./internal/state ./internal/process -count=100` 均退出 0。诊断测试显式注入 Sentry 观察器测试平台，生产 Darwin 入口的禁用行为继续由实际平台用例覆盖。托管 macOS 15/26、Intel 原生及同候选 Windows/Linux 的 Actions 结果待验。

## 2026-12-03 故障恢复、全命令与发行

- C21（`e5812db`）：两档 macOS ARM64 的 APFS 工作流加入生产 guard 强杀、Git 两种暂存仓形态的交换恢复和 cleanup 安全回归。macOS 15.7.7 上，默认及大小写敏感卷的状态事务断点强杀、Git 恢复、锁冲突、cleanup 和 Runtime/guard 强杀均取得对应的 100 轮 race 证据。大小写敏感卷的 Git 测试首次达到 5 分钟预算，改用工作流的 10 分钟预算后两组各 100 轮通过。macOS 26 托管证据待验。
- C22：本机 Linux ARM64 容器在 `e5812db` 发现日志原 inode 同时间戳重写和同时间戳 inode 重用能消费旧删除令牌。`48d76e6` 增加有界内容摘要，在删除前重验打开文件及其路径身份。两个原失败用例在 Linux ARM64 各通过 100 轮。候选 `c76b90a` 的 Linux ARM64 容器使用 Go 1.26.11，vet、build、全仓 test 与全仓 race 均退出 0。Windows 原生及 Electron 复用、同 SHA 托管矩阵待验。
- C23（`704d784`）：构建后和 GitHub 下载后均校验单一 Mach-O 执行架构、部署版本及系统动态库路径。两个本机构建通过，实际 Mach-O 声明为 macOS 12.0，满足 15.0 上限；错架构和把测试副本改为 16.0 的负例均被拒绝。ARM64 通过 `version` 和 `doctor` NDJSON，Intel 通过 Rosetta 的 `version` NDJSON。五资产和 Windows 签名的静态发行契约通过，真实签名和下载待授权跑发行。
- C24：AUTO-MAS 桌面仓 `df5b65412` 的构建仍为 Windows，Electron 的运行时资产名与启动路径仍固定为 `.exe`。macOS 资产选择、可写运行目录、双架构安装包、Gatekeeper 与升级验收依赖桌面仓接入和实际安装包。
- C25（`c76b90a`）：新增 macOS 双架构 CNB 下载冒烟，逐字节比对 GitHub/CNB 的摘要清单，再校验 CNB 下载制品的 SHA-256、Mach-O 与 NDJSON。本地摘要与冒烟正例通过，改动一个字节的副本被拒绝。真实 GitHub/CNB 下载和双端摘要回写仍待发布授权。

## 2026-12-03 Intel 命令与锁文件

- C19/C20（`05649d9`）：Intel 候选开放与 ARM64 相同的命令，POSIX 脚本统一执行全仓普通测试、race 和四包 100 轮并发门禁；Intel Release 冒烟加入只读 `doctor`。Rosetta 下全仓 test/race、真实 Runtime 监督生命周期、官方 Intel uv 归档和 NDJSON smoke 均通过。真实 Intel 硬件、托管 macOS 15/26 及 Windows/Linux 的同候选结果待验。
- 用 Intel 候选对 `release/v5.8.0-beta.1`（`b999b609`）做真实冷启动。Runtime 安装了 x86-64 的 uv 0.12.3 与 CPython 3.12.13，原锁中的 `onnxruntime==1.29.0` 无 macOS x86-64 制品，依赖同步退出 50。临时副本限定 Intel 使用 `onnxruntime==1.23.2` 后，又发现 `cryptography==50.0.1` 回退 Rust 源码构建；在临时副本再限定该平台使用有 universal2 wheel 的 `cryptography==48.0.1` 后，完整锁同步与两个模块的导入通过。正式依赖版本、锁与对应发布分支须由 AUTO-MAS 侧评审及验收。

## 2026-12-03 同候选触发与制品身份

- C21（`e77549b`）：在现有 `fix/macos-arm64-native-followup` 上进行普通推送，CI 和双 APFS 工作流会使用同一 SHA，分别覆盖全仓及故障恢复。工作流本地契约和 actionlint 已通过，远端取证待授权。
- C23/C25（`256d48d`）：POSIX 打包、GitHub 下载与 CNB 下载均用 `version` 的 `result.details.commit` 对照本次发行的完整源码 SHA。在本机构建的同版本二进制上，匹配、错误及空 SHA 分别验证通过、拒绝及拒绝。普通 CI 的开发版本冒烟通过。

## 2026-12-03 Intel 兼容锁闭环补证

- C16/C17（候选 `54b8292`）：macOS 15.7.7 ARM64 宿主上以 Rosetta 运行真实 Intel 二进制。将兼容锁写入独立的 `release/v5.8.0-beta.1` 浅克隆夹具，源提交为 `22ba6622ad4cc7fdea26f560d6c5f691b9bd59a6`，沿用官方 Intel uv 0.12.3、CPython 3.12.13 和预热缓存。离线 `bootstrap`、`bootstrap --if-needed`、`dependencies check`、`dependencies rebuild` 均退出 0。按需复用保留 venv inode，未进入 Python 安装、依赖同步和网络探测。重建移除 venv 内哨兵，项目文件、兼容锁与用户数据哨兵 SHA-256 一致，无遗留 mutation。
- C19（同候选与夹具）：通过 launchd 启动真实 AUTO-MAS v5.8.0-beta.1 受管后端。测试配置经旧 JSON 正常迁移并关闭遥测。动态回环端口的 HTTP 健康响应确认 `ready`、版本和夹具提交后，发送 stdin `shutdown`。Runtime 退出 0，唯一末行 `result` 为 `OK/stopped`，对应后端 PID 已退出，端口可重新绑定。
- 上述软件闭环使用 Rosetta 和本地兼容锁夹具。真实 Intel runner、正式 AUTO-MAS 发布分支锁、桌面安装与同候选托管结果仍待取证。

## 2026-12-03 五资产发行清单补证

- C23（`238fcec`）：PowerShell 组装脚本按区分大小写的固定名称校验五个制品。回归测试先复现大小写错误的 macOS 资产在默认 APFS 上被接受，修复后验证完整集合、错大小写、缺项、多项和空文件。拒绝场景保留原有摘要清单。官方 PowerShell 7.5.4 下的组装回归、发行契约和工作流 AST 检查均退出 0。
- 本地交叉构建五个平台制品后实际运行组装脚本，清单中的五项 SHA-256 均与文件一致，两款 Mach-O 均通过架构、部署目标、NDJSON 终态与源码提交检查。本地 Windows 文件用于组装验证，其 Authenticode 签名与远端下载验收仍待发行流程。

## 2026-12-03 同候选 macOS 双架构全仓复验

- C20（候选 `c97723c323a54d0f26e597103ee02efb4985feea`）：在 macOS 15.7.7 ARM64 宿主分别执行官方 ARM64 uv 的原生 `bash scripts/verify-posix.sh`，以及设定 `GOOS=darwin GOARCH=amd64 CGO_ENABLED=1`、使用官方 Intel uv 归档的 Rosetta 复跑。两次脚本均退出 0，覆盖格式、vet、build、NDJSON 冒烟、官方 uv 制品、全仓 test/race 及四包 100 轮并发。两个架构的 Go 测试都实际执行了 PowerShell 组装用例。Intel 原生 runner 与 macOS 26 仍需托管取证。
- 本地工作按用户要求限定 macOS。Linux 和 Windows 验证由同候选 CI 执行。

## 2026-12-03 双架构实际跨卷拒绝

- C04（候选 `9469749`）：在 macOS 15.7.7 ARM64 上挂载独立大小写敏感 APFS 测试卷。父目录和测试卷设备号不同，`CaseProbe` 和 `caseprobe` 可作为不同文件同时存在。设置 `AUTO_MAS_TEST_APFS_MOUNT` 后，ARM64 原生及 Intel Rosetta 分别执行 `go test -race ./internal/filesystem -run '^TestDarwinDirectory_RejectsMountedVolumeBeforeCreate$' -v -count=20`，两次均退出 0，各出现 20 条明确 PASS。跨卷路径在创建目录前返回 `ErrIdentityChanged`，目标父目录在验证后仍不存在。

## 2026-12-03 ARM64 真实 Electron 开发监督

- C09（`0ae28e2`）：真实 Electron 握手发现 Darwin 复用受管环境会把 uv 标准 Python 符号链接拒为 `ENVIRONMENT_BROKEN`（`managed_venv/reparse_point`）。正常入口构造标准链接复现红灯。修复在监督锁内复用依赖检查的 Darwin 受管解释器验证，仍要求普通 `pyvenv.cfg`。监督生命周期与受管解释器链接定向 race 均退出 0，根外目标、异常链接及悬空目标继续被拒绝。
- 在 macOS 15.7.7 ARM64 上，以校验官方摘要的 Electron 43.8.2 启动临时主进程，加载 AUTO-MAS 桌面仓 `df5b65412` 未改动的 `RuntimeClient`，使用真实 ARM64 Runtime、uv 0.12.3 和 v5.8.0-beta.1 Python 后端。源码 `.venv` 场景通过动态端口健康检查、`shutdown` 控制和唯一 `OK/stopped` 终态，随后 Electron 正常退出。受管环境复用场景在健康后直接退出 Electron，Runtime 与后端 PID 均回收、端口可重新绑定，源码未创建 `.venv`。复用参数通过客户端通用命令接口传递，桌面仓的模式选择和打包仍属 C24。

## 2026-12-03 真实 alpha 暂存与激活

- C15（候选 `3361244`）：macOS 15.7.7 ARM64、Go 1.26.11，以真实 AUTO-MAS `dev` 提交 `a8905c08a47a86355b6c232e89aca5fb9c663191` 建立隔离基线，请求版本使用测试值 `v5.6.0-alpha.123`。`--mirror git=github workspace stage` 从 GitHub 浅克隆 `dev` 的 `e10101f46db84edb70bacc73e23d42221a96d659`，返回 `staged=true`，活跃 HEAD 保持在旧提交。
- 首次离线激活因复制来的正式版状态引用原应用根的日志路径而返回 `UPDATE_STATE_AMBIGUOUS`，活跃 HEAD 和暂存事务保留。移出临时根中这份状态后，复用同一暂存事务运行 `--offline workspace sync` 和 `--offline workspace check`，均退出 0，返回同一 alpha 版本、分支及新提交。三条成功命令均以 `hello` 开始、序号连续且只有一个末行 `OK` 结果。
- 激活后仓库仍为浅克隆，来源版本保留为 `v5.10.0-beta.1`，环境按换仓语义记录 `environment_broken/repository_changed`。用户数据哨兵 SHA-256 一致，无 update、mutation 事务或临时 Git 目录残留。

## 2026-12-03 真实 uv 过期锁检查与恢复

- C16（候选 `120127d`）：macOS 15.7.7 ARM64、Go 1.26.11、受管 uv 0.12.3 和 CPython 3.12.13。在隔离的 AUTO-MAS `v5.8.0-beta.1` 受管根内临时放入无外部依赖的项目和对应锁，随后只升高项目版本。实际 uv 离线完成解析并报告锁需更新。Runtime 的 `--offline dependencies check` 和 `--offline dependencies sync` 均在 `dependencies.check` 输出 `LOCKFILE_CHECK_FAILED` 和 `lock_check_nonzero`，各退出 50。uv 的原始退出码 1 保留在诊断细目中，NDJSON 序号连续且仅有一个末行结果。
- 只读检查保留原状态文件。同步持久化 `environment_broken`，过期锁校验和与 venv inode 均保持一致，无 mutation 事务残留。恢复真实发布分支的项目文件及原锁后，离线同步和检查均退出 0，环境回到 `ready_to_start`；项目、原锁、venv 配置及用户数据哨兵的 SHA-256 均与基线一致。

## 2026-12-03 macOS 26 下载冒烟门禁

- C23/C25：`TestReleaseAssets_MacOSDownloadRunners` 先确认 GitHub 和 CNB 均缺 macOS 26 矩阵及原生检查。两端的下载 job 加入 macOS 26 ARM64，复用同一个带 SHA-256 和源码提交身份的 `darwin_arm64` 制品。三个 macOS 目标在下载前校验实际系统大版本、机器架构及 Rosetta 状态。
- macOS 15.7.7 ARM64 本机的原生检查通过，错版本、错架构及 Rosetta 冒充 Intel 均被拒绝。`go test -race ./internal/release -v -count=1` 和 `actionlint .github/workflows/release.yml` 退出 0，五制品组装及 PowerShell AST 用例实际执行。GitHub/CNB 的实发下载及 macOS 26 原生结果待取证。
- 本机 `bash scripts/verify-posix.sh` 退出 0，覆盖全仓格式、vet、build、NDJSON 冒烟、test、race 和四包 100 轮重复测试。这次命令未配置官方 uv 归档，官方制品门仍以先前记录和托管流水线为证。

## 2026-12-03 双 APFS 故障执行次数门禁

- C21：`TestMacOSWorkflow_RequiresFaultPassCounts` 先证明十组关键日志都缺每项执行次数检查。两档 ARM64 Runner 的默认及大小写敏感 APFS 各验收状态强杀、Git 暂存交换恢复、锁竞争与 holder 崩溃、cleanup 安全性和生产 launchd 回收。除 Go 进程退出码外，要求指定的 14 个顶层测试在每种卷上各有 100 条 PASS；仅有子测试、同名前缀、SKIP、空选择或重复次数不符均无法通过。
- macOS 15.7.7 ARM64、Go 1.26.11 上，两种卷的五包定向 race 和 PASS 计数检查均退出 0。删去默认卷日志中的一条 Git 恢复 PASS 后，检查准确报告 99 并拒绝。大小写敏感卷上的两项 Git 恢复耗时约 309 秒，使用工作流既定的 10 分钟预算。工作流契约测试、`actionlint` 及 Bash 语法检查通过，macOS 26 托管结果待验。

## 2026-12-03 两次意外退出与持管道后代回收

- C19：扩展 `TestPOSIXBackend_RealRuntimeLifecycle` 的 managed 和 development 场景。真实 Runtime 在本机 Aqua 会话经 launchd 启动假 uv 与假后端。两代后端先通过健康检查并进入 running，再由测试触发意外退出。夹具让两代后代在父进程退出后继续持有 stdout、stderr；Runtime 最终返回 `BACKEND_EXITED_UNEXPECTEDLY`，进程退出码 60，uv 调用记录恰好两次 `run`。
- macOS 15.7.7、Go 1.26.11 下，ARM64 原生和 Intel Rosetta 各执行两个场景的三轮 race，均退出 0。每轮确认两代后代均已退出、动态端口可重新绑定且后端事务已移除。macOS ARM64 全仓格式、vet、build 和普通测试通过。Intel 硬件与 macOS 26 托管执行仍待验。

## 2026-12-03 生产监督的 Background 会话

- C07/C08/C19（候选 `b23f66d`）：在 macOS 15.7.7 ARM64 上，把测试驱动注册到本机 `user/<uid>` 的独占 Background LaunchAgent。驱动内 `launchctl managername` 实际返回 `Background`。ARM64 原生和 Intel Rosetta 各以 race 实际通过四项真实 Runtime 验收：development 显式关停、managed stdin EOF、managed 二次意外退出及 development 二次意外退出。测试使用假 uv 和假后端，启动与回收走生产 launchd 路径。
- 独立 Background 驱动复跑 `TestPOSIXProcess_HostDeath`、`TestPOSIXProcess_GuardianDeathFailsClosed` 和 `TestPOSIXProcess_DetachedSession`。ARM64 原生与 Intel Rosetta 的三项用例各通过 10 轮 race，日志按测试逐项核验通过次数。两个测试驱动均按各自的标签撤销，退出后查无对应作业。
- 分支核对：远端 `fix/macos-arm64-native-followup` 仍在 `eac5652`，候选 `b23f66d` 尚无 push 触发的 Actions 运行。PR #54 仍使用 `codex/macos-arm64`，推送当前分支可触发当前候选 CI，但不会更新 PR #54。

## 2026-12-03 受管 uv 架构混装拒绝

- C11：真实 ARM64 Runtime 原先会执行同版本 Intel uv，并继续到 `python.check`。`TestDarwinUVRunner_RejectsOtherArchitectureBeforeVersion` 以异架构夹具复现版本探针成功并写出调用记录。修复在执行版本探针前有界读取 Mach-O 文件头，复用既有固定 uv 不匹配的退出语义，拒绝后没有 uv 调用记录。
- 在 macOS 15.7.7 ARM64 上，两架构真实 Runtime 分别装入另一架构的官方 uv 0.12.3。ARM64 原生及 Intel Rosetta 的离线 `environment check` 均返回 `uvReady=false`，树清单与错架构文件摘要一致；离线 `environment ensure` 从各自已缓存的官方归档恢复，均退出 0。恢复后的 Mach-O 架构、二进制原始字节、缓存及用户数据摘要通过核对，无 mutation 残留。两份官方归档的固定 SHA-256、解包和版本集成用例均通过。
- ARM64 全仓格式、vet、build、普通测试和 uv 全包 race 通过；Intel Rosetta 的异架构拒绝及安装回归定向 race 通过。

## 2026-12-04 受管 venv 解释器架构复核

- C12/C19：Darwin 复用受管 venv 时校验普通解释器及标准链接目标的实际 Mach-O。依赖检查与两种监督模式复用安全读取和架构检查。managed 监督红灯曾启动错架构夹具，修复后 managed 及 development 复用均在启动 uv 前返回 `ENVIRONMENT_BROKEN` 和 `reason=executable_arch`。重建删除只沿用已验证的链接归属，错架构 venv 可重建且基解释器内容保留。
- macOS 15.7.7 ARM64 原生及 Intel Rosetta 各通过三轮受管链接定向 race、两轮真实 Runtime 的四个监督正负场景及 uv 回归。隔离浅克隆以真实 ARM64 Runtime 和假 uv 执行离线 `dependencies check`，返回 `DEPENDENCY_SYNC_FAILED`、退出 50，调用记录中没有 `uv lock` 或解释器探针，符号链接、解释器和锁文件均保留。macOS 全仓格式、vet、build 及普通测试退出 0。

## 2026-12-04 依赖同步的解释器就绪门禁

- C16/C17：真实 Runtime 配合假 uv 和错架构解释器夹具，复现离线同步退出 0 并错误写入 `ready_to_start`。同步入口现在先在 uv 锁检查前验证已有解释器，允许缺失的解释器进入安装。所有同步路径退出 0 后共用同一复验，再返回可发布的就绪结果。
- macOS ARM64 黑盒中，离线 `dependencies sync` 与 `bootstrap --if-needed` 均在 `dependencies.check` 退出 50，没有请求 `uv lock` 或 `uv sync`，受管状态为 `environment_broken`。显式 rebuild 删除旧链接后，uv 夹具退出 0 但产出错架构解释器时在 `dependencies.sync` 退出 50。让夹具产出同架构解释器后重跑，退出 0 并恢复 `ready_to_start`。锁、旧链接目标及用户数据摘要一致，无 mutation 残留。
- macOS ARM64 全仓格式、vet、build 和普通测试退出 0。ARM64 原生与 Intel Rosetta 分别通过三轮 uv 定向 race，覆盖同步前混装、离线产物混装、在线产物缺失和正常创建。

## 2026-12-04 真实 CPython 与按需初始化失效

- C12/C16/C17：在 macOS 15.7.7 ARM64 上分别以原生 ARM64 和 Intel Rosetta 运行候选 `0ac138a`，使用官方 uv 0.12.3 置备各自的 CPython 3.12.13。用无外部依赖的隔离浅克隆、实际生成的锁和从空 venv 开始的 Runtime 离线 `bootstrap` 验收。两种架构均通过按需复用、依赖检查、显式重建和环境检查；复用保留 inode，重建后解释器架构与 Runtime 一致。
- 真实且结构完整的 venv 指向另一架构 CPython 时，修复前 `bootstrap --if-needed` 返回失败却回滚到旧 `ready_to_start`。修复后，`--if-needed` 和 `--reuse-ready-environment` 在确认架构不符时直接持久化 `environment_broken`，保留上次成功版本。两架构的离线依赖检查、同步与两种按需入口均退出 50，显式重建和后续依赖检查均退出 0。两侧基解释器、锁、项目和用户数据摘要一致，无遗留 mutation/update 事务。
- macOS 全仓格式、vet、build 和普通测试退出 0。ARM64 原生和 Intel Rosetta 的按需初始化契约各通过三轮 race，包含两种错架构失效、取消和输出故障用例。

## 2026-12-04 真实 Runtime 日志分卷与 NDJSON 截断

- C10：`TestPOSIXBackend_RealRuntimeLifecycle/Darwin_log_rotation_and_stream_truncation` 用接近 128 MiB 的稀疏日志夹具启动真实 Runtime。假后端经 launchd 写入逾 1 MiB 的多字节 stdout 单行及单独的 stderr 行。首卷在写满前分卷，保留原始哨兵；从首卷新记录和 `.001.log` 按流重组，stdout 与 stderr 均逐字节还原。NDJSON 的 stdout 只有一条合法 UTF-8 截断事件，接近且不超过 1 MiB，带截断标记；stderr 完整出现一次，监督正常关闭。
- macOS 15.7.7 上，ARM64 原生和 Intel Rosetta 在默认与大小写敏感 APFS 各通过三轮 race，进程退出码均为 0，四组各有三条明确子测试 PASS。全仓格式、vet、build 与普通测试通过。

## 2026-12-04 只读诊断中的架构检查

- C14：ARM64 Runtime 原先将同版本 Intel uv 报为可用。生产探针现在在启动 uv 之前检查 Mach-O，受管 Python 和 venv 的检查也复核解释器架构。官方 uv 返回的次版本目录别名经解析及受管根核对后可正常使用。架构不符只影响相关检查项，返回 `error` 和 `architecture-mismatch`，九项诊断仍完整输出。
- macOS 15.7.7 ARM64 原生与 Intel Rosetta 均使用官方 uv 0.12.3 和真实 CPython 3.12.13 验证三组 `--offline doctor`：正常工具与 venv、错架构 uv、错架构 venv。每次退出 0 且给出唯一末行结果，目录清单、文件 SHA-256 和链接清单前后一致。架构错配的受管 Python 路径另由生产诊断夹具复核。
- macOS 全仓格式、vet、build 和普通测试通过。ARM64 原生与 Intel Rosetta 的架构、目录别名和零持久副作用三个用例，各执行三轮 race。

## 2026-12-04 macOS 发布前制品交接

- C23：在两架构原生打包任务通过 Mach-O 和 NDJSON 冒烟后写出 SHA-256，随各自制品上传。组装脚本对每份 macOS 二进制重新计算 SHA-256，并与冒烟后记录的值比对，缺摘要、摘要格式错误或二进制变化均停止组装并保留原清单。摘要凭据位于独立子目录，发布清单仍为五个二进制。
- 本机使用候选 `a7d0cf5` 构建两款 Mach-O，均通过架构、部署目标、源码提交和 NDJSON 冒烟。PowerShell 7.5.4 对两个真实 macOS 二进制与三个其他平台占位文件完成组装，清单五项与收到文件一致。修改 ARM64 冒烟后副本，再次组装失败，旧清单逐字节一致。实际 GitHub artifact 下载交接待发行流程取证。
- macOS 全仓格式、vet、build、普通测试、发布定向 race 和 `actionlint` 通过。发布定向 race 实际执行了 PowerShell 组装与工作流 AST 验证。

## C25 CNB 发布与回填的制品名称

- 提交 `fix: 按原始名称校验 CNB 多平台制品 (T11.9)` 涉及 `scripts/publish-cnb-release.ps1` 和 `internal/release/publishcnb_test.go`。先用 `TestPublishCnbScript_MacOSAssetNames` 复现 macOS 文件名或摘要项大小写错误仍通过校验，再让发布与回填共用的脚本逐项按大小写核对发行矩阵和摘要清单。历史 Windows-only 版本沿用原校验。
- 验证使用 `go test ./internal/release -run '^TestPublishCnbScript_MacOSAssetNames$' -count=1 -v`。格式正确的制品通过本地 CNB 上传及公开下载校验，大小写错配、重复制品和额外摘要项均须在访问 CNB 前拒绝。
- macOS ARM64 和 PowerShell 7.5.4 上，旧脚本接受了四种异常输入。修复后五个子用例全部通过，两个本地 HTTP 服务验证了六份正确资产的往返摘要以及四种异常输入在 CNB 请求发出前被拒绝。全仓格式、vet、build、普通测试和 `git diff --check` 均通过。这里使用模拟制品，真实发行仍待两端下载取证。
- 对候选 `ddaa6c4` 执行带官方 uv 归档的 macOS ARM64 全仓门时，普通测试通过，race 在 `TestPublishCnbScript_MacOSAssetNames/exact_names` 报告模拟 CNB 读取配置与主测试初始化的竞态，脚本退出 1。修正两个模拟服务的启动顺序后，ARM64 原生和 Intel Rosetta 的发布定向 race 各连续三轮通过，覆盖全部五个子用例。ARM64 全仓格式、vet、build、普通测试和 `git diff --check` 通过。

## C20 普通 CI 的 macOS 原生架构检查

- 候选 `3511c32174a812d9e4f5a003baa05890c96f4635` 在 macOS 15.7.7 ARM64 上执行两轮 `bash scripts/verify-posix.sh`，分别设置 `GOARCH=arm64` 和 `GOARCH=amd64`（Rosetta），并提供各自的官方 uv 0.12.3 归档。两轮均退出 0，官方制品用例明确 PASS，全仓普通测试和 race、四包 100 轮并发、构建及 NDJSON 冒烟均通过。
- 普通 CI 的原生检查原本接受 Rosetta 下报告的 `x86_64`。按 `TestCIWorkflow_MacOSRequiresNativeRunner` 先确认缺少 Rosetta 检查，再让 macOS job 复用发行阶段的 `scripts/check-macos-runner.sh`。提交涉及 `.github/workflows/ci.yml`、`internal/release/platform_test.go` 与本计划。验收包括工作流契约、`actionlint`、本机 ARM64 通过和 Rosetta 被拒。
- 工作流契约测试先红后绿。提取实际 CI 检查步骤在本机执行，ARM64 路径返回 0，Intel Rosetta 路径报告 `translated=1` 并退出 1。全仓格式、vet、build、普通测试、`actionlint` 和 `git diff --check` 均通过。GitHub 上候选提交的原生架构矩阵仍待运行。

## C23 打包阶段原生 macOS 门禁

- 提交 `ci: 在 macOS 发行打包前校验原生环境 (T11.9)` 涉及 `.github/workflows/release.yml`、`internal/release/platform_test.go` 和本计划。先用 `TestReleaseAssets_MacOSPackagingRequiresNativeRunner` 确认打包步骤缺少 macOS 下限及 Rosetta 检查，再复用普通 CI 和下载验收的原生检查脚本。
- 用 `go test ./internal/release -run '^TestReleaseAssets_MacOSPackagingRequiresNativeRunner$' -count=1 -v` 和 `actionlint .github/workflows/release.yml` 验证接线。在本机执行从工作流提取的步骤，检查 ARM64 继续进入测试、Rosetta 和错误系统大版本在测试前退出。
- macOS 15.7.7 ARM64 的原生路径到达测试入口标记。Intel Rosetta 和 macOS 大版本要求为 26 的路径均退出 1，未到达标记。工作流契约先红后绿，`actionlint`、全仓格式、vet、build、普通测试及 `git diff --check` 全部通过。实际打包和双端公开下载仍待发行流程。

## 2026-12-05 待验条件复核

| 门禁 | 已有证据 | 待验条件 |
| --- | --- | --- |
| C06 | 默认与大小写敏感 APFS 上的逐阶段进程强杀覆盖中间状态及重开恢复。 | 整机断电后读取权威状态的证据需要独立的断电测试环境。 |
| C20–C22 | 候选 `3511c32` 的 ARM64 原生与 Intel Rosetta 完整本机结果如上。GitHub Actions 对 `544b458` 的 push 和 PR 查询均返回空。 | 推送候选后取得 macOS 15 Intel、macOS 15/26 ARM64、双 APFS 故障矩阵及 Windows/Linux 的同提交结果。 |
| C23/C25 | Runtime 已接入打包和两端下载校验，候选 `544b458` 通过本地打包门禁。 | 经授权发行后取得实际 Mach-O、NDJSON、GitHub/CNB 摘要及 Windows 签名结果。 |
| C24 | AUTO-MAS 的 `dev` 提交 `aa920f7b8fc052c094aaf4e5438d84f49d5813bd` 中，发布脚本仍用 `--win`，Electron 仍用 `auto-mas-runtime.exe` 定位捆绑资产。 | 桌面仓接入 macOS 资产选择和用户可写路径后，用两款实际安装包验收 Gatekeeper、升级及运行握手。 |

C24 的上游证据见 [桌面发布配置](https://github.com/AUTO-MAS-Project/AUTO-MAS/blob/aa920f7b8fc052c094aaf4e5438d84f49d5813bd/frontend/package.json)和 [Electron 启动路径](https://github.com/AUTO-MAS-Project/AUTO-MAS/blob/aa920f7b8fc052c094aaf4e5438d84f49d5813bd/frontend/electron/services/runtime/launchConfig.ts#L19)。

## 2026-12-05 同候选 CI 的 Windows 测试修正

- 候选 `b511102` 的 [Windows CI](https://github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/actions/runs/47501057868/job/145614954147) 在两处门禁断言失败。`TestVerifyPOSIXScript_VerifiesOfficialUVBeforeFullTests` 将 CRLF 误判为缺少命令。`TestCleanup_NoTransactionDoesNotCreateRuntimeState` 把缺失缓存的既有 `not_found` 审计误判为无事务仓库清理的副作用。
- 提交 `test: 修正 macOS 门禁用例的 Windows 兼容性 (T11.8)` 涉及 `internal/release/posix_verification_test.go`、`internal/cleanup/cleanup_test.go` 和本计划。检查脚本前统一行尾。无事务清理测试继续验证目标和根目录不变、无仓库删除尝试，Darwin 仍要求无审计。Windows 复验交由 CI。
- macOS 上将脚本临时改用 CRLF 后，执行顺序用例通过，随后恢复脚本原始字节。Darwin 无事务清理定向用例、全仓格式、vet、build、普通测试及 `git diff --check` 均通过。

## 2026-12-07 合入 Linux 主线

- 合并前候选 `2351f7a` 已通过 Windows、Linux 双架构、macOS 15 Intel、macOS 15/26 ARM64 的常规 CI，以及两档 ARM64 的双 APFS 故障矩阵。[常规 CI](https://github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/actions/runs/47598914413) · [双 APFS 故障矩阵](https://github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/actions/runs/47598914397)
- 合入 `origin/main` 的 `73f9380` 时，Linux 保留主线 guardian/session、状态与 glibc wheel 规则，Darwin 保留 launchd、APFS 和 Mach-O 校验。Windows 签名与原始摘要在扩展成五资产清单之前校验。新发版要求 macOS 双架构，CNB 仍可回填只有 Windows/Linux 制品的历史版本。
- 合并候选本机通过 ARM64 `scripts/verify-posix.sh`、Intel Rosetta 官方 uv 与真实监督生命周期、工作流 `actionlint` 以及 Windows/Linux amd64 编译检查。合并提交的原生 CI 和实际发行仍待独立验收。

## T11.9 已发布版本的下载验收恢复

组装统一写入 LF。GitHub 和 CNB 的原始清单必须逐字节一致，仅在提取当前架构的一条摘要时接受 CRLF。
用 `go test ./internal/release -run 'TestAssembleRuntimeRelease|TestSelectRuntimeChecksum'` 覆盖 Windows 组装、旧清单、缺失和重复目标。

仅在 GitHub 已发布但后续验收中断时，在 main 手动运行 Release，传入已锁定的正式版本标签和签名程序 `version --output ndjson` 返回的原始 `details.buildDate`。提交从远端标签读取。恢复时跳过构建、签名和 GitHub 上传，重跑 Windows、Linux、macOS 下载验收，失败即停止。CNB 同步及原生下载验收均通过后才提交主仓 PR。
