# macOS 双架构逐提交门禁

从当前分支 `fix/macos-arm64-native-followup` 继续。PR #54 的 `e6fc0e5` 包含本地
`eac5652`。编号 C01～C25 是实施顺序，任务名称用于区分历史上重号的 POSIX 主线与 macOS 子线。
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
| C10 日志遥测 | 双流、UTF-8、截断、分卷、sink 故障、离线和禁用零外发。 |
| C11 官方 uv | Intel/ARM64 制品、固定哈希、解包、真实版本与负例。 |
| C12 环境 | environment check/ensure/repair、精确 Python、链接身份、离线与取消。 |
| C13 网络规划 | marker/wheel、镜像、测速、中继、回退、TLS 和字节进度。 |
| C14 诊断 | doctor 与远端 workspace check；只读目录树对比和真实二进制冒烟。 |
| C15 Git | stage/sync、HTTPS 浅克隆、alpha/正式、升降级与中断恢复。 |
| C16 依赖 | check/sync/rebuild、真实锁、重建、取消与失败状态。 |
| C17 初始化 | bootstrap、按需复用、环境破损、阶段顺序和重试。 |
| C18 维护 | repair/cleanup，协作锁、叶链接和用户/插件/诊断数据保护。 |
| C19 监督 | Intel development 和双架构 managed，健康身份、重启、超时、脱离。 |
| C20 CI | 三个 macOS 原生 runner 的全仓格式、vet、build、test、race、并发 100 轮。 |
| C21 原生故障 | ARM64 两系统双 APFS 100 轮，launchd 与实际崩溃恢复。 |
| C22 全命令 | 同候选 Windows/Linux/macOS CI、协议矩阵及 Windows Electron 复用环境。 |
| C23 发布 | 最终 Mach-O 架构/部署目标、五资产清单、Windows 签名、下载后的 NDJSON。 |
| C24 桌面 | 两架构安装包、固定资产和 SHA-256、用户可写位置、Gatekeeper 及升级。 |
| C25 回写 | 授权后的 GitHub/CNB 下载、冒烟与双端摘要，同候选逐项登记。 |
