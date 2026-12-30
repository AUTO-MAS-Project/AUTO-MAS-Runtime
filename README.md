# AUTO-MAS Runtime

AUTO-MAS Runtime 是 AUTO-MAS 的 Windows 本机运行时管理程序。它负责准备
受管环境、同步后端仓库、管理 uv/Python 与项目依赖、按 [增补 3 C23](doc/契约补充-v1-增补3.md) 承接
受管 uv 联合求解、独立候选环境准备/换入/回滚与停稳态备份复核，并启动和监督后端进程。

Runtime 不代理业务 HTTP/WebSocket，不解读插件业务语义或市场规则，不替用户决定插件卸载、
不修改业务配置，也不负责自身更新。
正式发布首版只支持 Windows；实现进度以 [任务拆分](doc/任务拆分.md) 为准。


## Linux / macOS 适配

M11 已加入 Ubuntu 24.04 LTS 与 macOS 15+ 的 amd64/arm64 实现和原生 CI 矩阵；
原生平台、发行与真实 AUTO-MAS 联调的验收状态见 [M11 验证记录](doc/current/M11/验收记录.md)。
Windows 文件名和 Authenticode 签名链保持原样。POSIX 文件名为
`auto-mas-runtime_<tag>_<linux|darwin>_<amd64|arm64>`，与 Windows 一起列入 `SHA256SUMS.txt`。

下载后先核对 SHA-256，再执行 `chmod +x <文件名>`。macOS 首批二进制未签名、未公证；
确认来源及哈希后，可在「系统设置 → 隐私与安全」允许首次运行。
源码验证使用 Go 1.26.12，执行 `bash scripts/verify-posix.sh`。

普通 worker/Agent 随后端回收；游戏、模拟器必须显式建立新 session 才可脱离。
仅改变进程组仍在回收范围内。真实 AUTO-MAS 的脱离启动接线另行联调。
Linux 租约协调要求本机文件系统支持目录 `flock` 与扩展属性；macOS 在 `runtime-state/` 下使用受管锁文件与 `flock` 协调；不支持时失败关闭。

## Code signing policy

后续 Windows Release 由 AUTO-MAS 主仓库构建并提交 SignPath 签名，Runtime 仓库验证
Authenticode、版本和源 Commit 后发布 `auto-mas-runtime-<tag>.exe` 与覆盖签名后 EXE 的
`SHA256SUMS.txt`。历史未签名资产不改写。接入状态与配置前提见
[T7.5 设计](doc/archive/M7/设计-T7.5-主仓库构建与签名.md)。

免费代码签名由 [SignPath.io](https://signpath.io/) 提供，证书由
[SignPath Foundation](https://signpath.org/) 提供；提交、审查与签名审批沿用
[AUTO-MAS 项目的代码签名策略](https://github.com/AUTO-MAS-Project/AUTO-MAS#code-signing-policy)。
错误观测的隐私边界见 [Sentry-only 策略](doc/current/M12/设计-T12.1-遥测与错误观测.md)。

## 快速开始

### 直接运行已构建的 EXE

PowerShell 7 中，路径放在变量里时使用调用运算符 `&`：

```powershell
$runtime = (Resolve-Path '.\auto-mas-runtime.exe').Path
$appRoot = 'D:\AUTO-MAS'

& $runtime --app-root $appRoot version
$exitCode = $LASTEXITCODE
if ($exitCode -ne 0) { throw "Runtime exited with code $exitCode" }
```

查看所有命令：

```powershell
& $runtime --help
& $runtime bootstrap --help
& $runtime backend supervise --help
```

### 从源码运行

不需要先安装 Runtime；在仓库根目录执行：

```powershell
& go run .\cmd\auto-mas-runtime --help
if ($LASTEXITCODE -ne 0) { throw "help failed" }
```

### 构建 EXE

```powershell
New-Item -ItemType Directory -Path '.\dist' -Force | Out-Null
& go build -buildvcs=false -o '.\dist\auto-mas-runtime.exe' .\cmd\auto-mas-runtime
if ($LASTEXITCODE -ne 0) { throw "build failed" }
```

构建完成后，`dist\auto-mas-runtime.exe` 就是可直接调用的 Runtime。

## 调用格式

通用格式如下。为便于阅读，下面的示例都把全局选项放在命令前面：

```text
auto-mas-runtime [全局选项] <命令> [命令选项]
```

Runtime 有两类调用：

- 一次性命令：执行检查、准备、更新或修复后退出。
- `backend supervise`：启动并持续监督后端，直到后端停止、收到 `shutdown`
  或发生失败。

每次调用只执行一个顶层操作，不提供通用常驻 RPC 服务。`bootstrap` 只准备环境，
不会自动启动后端；准备成功后需要单独调用 `backend supervise`。

## 命令一览

| 命令 | 用途 | 是否修改受管内容 |
| --- | --- | --- |
| `version` | 查看 Runtime 与协议版本 | 否 |
| `doctor` | 只读检查本机运行环境 | 否 |
| `workspace check` | 检查受管后端仓库 | 否 |
| `workspace sync --version <版本>` | 同步受管后端仓库到目标版本 | 是 |
| `environment check` | 检查 uv 与受管 Python | 否 |
| `environment ensure` | 准备固定版本 uv | 是 |
| `environment repair` | 重新校验 uv、重装受管 Python；不重建 venv | 是 |
| `dependencies check` | 检查锁定依赖是否同步 | 否 |
| `dependencies sync` | 按锁文件同步主项目依赖 | 是 |
| `dependencies rebuild` | 重建受管 venv 并同步依赖 | 是 |
| `bootstrap --version <版本>` | 按顺序完成 uv、仓库、Python 和依赖准备 | 是 |
| `repair` | 完整修复 uv、Python、venv 和锁定依赖 | 是 |
| `cleanup` | 清理 Runtime 判定为可丢弃的缓存和临时内容 | 是 |
| `backend supervise --mode managed` | 启动并监督受管后端 | 运行期间管理进程 |
| `backend supervise --mode development --repo <目录>` | 启动并监督开发源码目录 | 不修改源码目录 |

`workspace sync` 只负责仓库，不会同步依赖，也不会启动或停止后端。需要准备
正式运行环境时，通常直接使用 `bootstrap`。

已由插件联合求解接管的现役 venv 不再接受旧的 `bootstrap`、`repair`、`dependencies sync` / `rebuild`，请通过主程序启动接管或插件环境修复；上述命令对旧基础环境与首次安装保持可用。

## 常用调用流程

### 正式安装模式（managed）

`--app-root` 是 Runtime 管理目录的根目录；Runtime 会在其下维护受管仓库、
工具、环境、日志和状态。

```powershell
$runtime = 'D:\Tools\auto-mas-runtime.exe'
$appRoot = 'D:\AUTO-MAS'
$version = 'v5.4.0-beta.5'

& $runtime --app-root $appRoot bootstrap --version $version
if ($LASTEXITCODE -ne 0) { throw "bootstrap failed" }

# bootstrap 不启动后端；启动后端需要单独调用：
& $runtime --app-root $appRoot backend supervise --mode managed
```

Runtime 只接收版本号，不接收任意 Git 分支或 Commit。版本必须以 `v` 开头，
例如 `v5.4.0-beta.5`。

### 开发模式（development）

开发模式监督开发者指定的源码目录，不会执行 `workspace sync`、依赖同步或源码
目录清理：

```powershell
& $runtime --app-root $appRoot backend supervise --mode development --repo 'D:\Github\AUTO-MAS'
```

源码目录需要已经具备可运行的 `main.py`、`pyproject.toml` 和 `.venv`。`--repo`
建议使用绝对路径；Runtime 不会替开发模式创建或同步源码目录中的环境。

### 只读诊断与修复

```powershell
# 只读诊断
& $runtime --app-root $appRoot doctor
& $runtime --app-root $appRoot workspace check
& $runtime --app-root $appRoot environment check
& $runtime --app-root $appRoot dependencies check

# 受管环境修复
& $runtime --app-root $appRoot repair

# 清理可丢弃缓存和临时内容
& $runtime --app-root $appRoot cleanup
```

## 全局选项

最常用的三个：`--app-root <目录>` 指定 Runtime 受管目录根（默认当前工作目录，
建议显式传绝对路径），`--output human|ndjson` 选择输出格式，`--protocol 1`
声明协议版本。

网络行为由 `--offline`、`--mirror <类型>=<键>`（可重复）和 `--mirror-only`
控制，三者有互斥规则：`--offline` 不能与 `--mirror` 或 `--mirror-only` 同时
使用，离线下无法完成的网络操作返回 `NETWORK_UNAVAILABLE`。完整取值、默认值和
各命令接受哪些镜像类型见
[架构设计](doc/架构设计.md)。

## 错误观测

发布构建可通过可选的 GitHub Actions secret `AUTO_MAS_SENTRY_DSN` 启用 Sentry；
缺少该 secret 时观测保持 no-op。Runtime 只上报已净化的 `INTERNAL_ERROR` 和未预期
panic，不启用 tracing 或日志转发。禁用观测：

```powershell
$env:AUTO_MAS_TELEMETRY = 'disabled'
```

DSN 不要写入仓库、脚本或提交历史。净化白名单和零网络门禁的具体要求见
[代码审查清单](doc/代码审查清单.md)。

## 给 Electron 或其他程序调用

### PowerShell 参数数组

使用参数数组可以避免把命令拼成一整条 Shell 字符串：

```powershell
$runtimeArguments = @(
    '--app-root', 'D:\AUTO-MAS',
    '--output', 'ndjson',
    '--protocol', '1',
    'bootstrap',
    '--version', 'v5.4.0-beta.5'
)

& $runtime @runtimeArguments
$exitCode = $LASTEXITCODE
```

### Node.js / Electron

Electron 应使用 `spawn` 的可执行文件路径和参数数组，并分别读取 stdout、stderr：

```javascript
import { spawn } from 'node:child_process';

const child = spawn(runtimePath, [
  '--app-root', appRoot,
  '--output', 'ndjson',
  '--protocol', '1',
  'backend', 'supervise',
  '--mode', 'managed',
], {
  stdio: ['pipe', 'pipe', 'pipe'],
});

child.stdout.setEncoding('utf8');
child.stdout.on('data', (chunk) => {
  for (const line of chunk.split(/\r?\n/)) {
    if (line.trim()) {
      const event = JSON.parse(line);
      // 按 event.type、event.code 和 event.success 处理，不解析中文 message。
    }
  }
});

child.stderr.setEncoding('utf8');
child.stderr.on('data', (chunk) => {
  // Runtime 诊断信息。
});
```

不要通过 `cmd /c` 或 Shell 字符串拼接来启动 Runtime。机器调用方应同时检查：

- stdout 中的 NDJSON 事件；
- 最终 `result` 事件中的 `success`、`code`、`stage` 和 `details`；
- 进程退出码。

### stdin 控制命令

耗时命令支持逐行写入 JSON 控制命令，每行末尾必须有换行符：

```json
{"protocol":1,"command":"cancel","commandId":"01J..."}
{"protocol":1,"command":"shutdown","commandId":"01J..."}
```

耗时一次性命令支持 `cancel`；`backend supervise` 另外支持 `status` 和
`shutdown`。实际可用命令以首个 `hello.capabilities` 为准，`commandId` 由调用方
生成并保持唯一。**关闭监督进程时向其 stdin 发送 `shutdown`，不要按进程名终止
Python。** 各命令的完整语义、回显规则和无效命令的处理方式见
[架构设计](doc/架构设计.md)。

若 `hello.capabilities` 包含 `stdin.shutdown.timeout`，可在显式 `shutdown` 中附加整数 `shutdownTimeoutSeconds`（1～120），覆盖本次优雅关闭时限。省略时沿用启动参数。宿主等待监督进程退出时，还需为进程树清理、失败后的再次清理和后端事务移除各预留 30 秒，并留出接收终态的时间。

## 输出与退出码

### 人类可读输出

默认 `--output human`，适合直接在 PowerShell 中查看。需要查看某条命令的完整
选项时使用：

```powershell
& $runtime --output human doctor --help
```

### NDJSON 输出

`--output ndjson` 适合 Electron 和自动化程序：

- stdout 每行恰好一个 JSON 对象；
- `hello` 是首事件，`result` 是终态事件；
- stdout 不混入普通文本、颜色控制字符或进度条；
- stderr 只用于 Runtime 诊断。

例如，把两条流分别保存：

```powershell
& $runtime --app-root $appRoot --output ndjson doctor 1> '.\doctor.ndjson' 2> '.\doctor.stderr.log'
$exitCode = $LASTEXITCODE
```

### 退出码

`0` 成功、`2` 参数错误、`130` 用户取消，其余非零值按失败领域分类
（协议、前置条件、网络、Git、依赖、后端、锁冲突）。

**退出码只提供粗粒度分类，精确原因必须读取 NDJSON `result.code`**，不要用退出码
反推具体错误。完整退出码表和每个错误码的含义见
[架构设计](doc/架构设计.md)。

## 开发与验证

### 环境要求

- Windows 10/11；
- [PowerShell 7](https://learn.microsoft.com/powershell/)（`pwsh`）；
- Go 1.26 或更新版本；
- MSYS2 UCRT64 GCC/G++：仅在执行 CGO 或 race detector 时需要；
- `golangci-lint`：可选的额外静态检查工具。

### 标准验证

```powershell
& gofmt -l .                     # 输出为空才算通过
& go vet ./...
& go build -buildvcs=false ./...
& go test ./... -count=1
```

**每条原生命令后都要检查 `$LASTEXITCODE`**：PowerShell 不会因原生命令失败而中断
脚本，漏检会导致「测试没跑却宣称通过」。并发相关改动需要追加 race detector 和重复
执行。带 `$LASTEXITCODE` 检查的完整验证门、race detector 的 PATH 前置条件和已知
限制见 [AGENTS.md](AGENTS.md) 第 5 节。

## 进一步阅读

- [文档导航](doc/README.md)
- [架构设计](doc/架构设计.md)：命令树、NDJSON、错误码、目录和生命周期契约
- [协议补充 v1](doc/契约补充-v1.md)：固定端口、身份校验和 development 边界
- [协议补充 v1 增补 3](doc/契约补充-v1-增补3.md)：插件环境联合求解、独立候选换入与跨进程交接（C23~C28）
- [任务拆分](doc/任务拆分.md)：实现进度与任务验收项
- [代码审查清单](doc/代码审查清单.md)
- [AGENTS.md](AGENTS.md)：仓库开发规范

项目采用 [AGPL-3.0-or-later](LICENSE) 授权。
