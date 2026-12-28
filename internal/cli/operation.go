package cli

import (
	"context"
	"errors"
	"io"
	"runtime"
	"time"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/filesystem"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/handoff"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/state"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/uv"
	"github.com/spf13/cobra"
)

func operationCapabilities() []string {
	if platformCommandError(runtime.GOOS, runtime.GOARCH, "operation swap", protocol.StageWorkspaceSwap) != nil {
		return nil
	}
	return []string{string(protocol.CapabilityOperationHandoff), string(protocol.CapabilityOperationLifecycle), string(protocol.CapabilityPruneBackups)}
}

func operationGroup(deps *deps) *cobra.Command {
	group := &cobra.Command{Use: "operation", Short: "受管候选换入与数据恢复"}
	var pid uint32
	identity := &cobra.Command{Use: "identity", Short: "只读核对交接进程的系统创建时间", Args: cobra.NoArgs, Run: func(cmd *cobra.Command, _ []string) {
		deps.exitCode = runOperation(deps.ctx, deps, commandPath(cmd), protocol.StageWorkspaceVerify, func(ctx context.Context, _ *protocol.Emitter) (sessionSuccess, error) {
			if pid == 0 {
				return sessionSuccess{}, &commandError{code: protocol.CodeInvalidArgument, stage: protocol.StageWorkspaceVerify, message: "需要有效的进程号"}
			}
			created, err := state.NewSystemPIDProbe().CreatedAt(ctx, pid)
			if err != nil {
				return sessionSuccess{}, err
			}
			return sessionSuccess{message: "已核对进程创建时间", details: map[string]any{"pid": pid, "startedAt": created.UTC().Format(time.RFC3339Nano)}}, nil
		})
	}}
	identity.Flags().Uint32Var(&pid, "pid", 0, "待核对进程号")
	group.AddCommand(identity)
	var id, root string
	group.PersistentFlags().StringVar(&id, "operation-id", "", "当前 Electron 操作编号")
	group.PersistentFlags().StringVar(&root, "data-root", "", "用户数据根目录（默认应用根）")
	group.AddCommand(&cobra.Command{Use: "lease", Args: cobra.NoArgs, Short: "在宿主保持输入管道期间独占交接文件", Run: func(cmd *cobra.Command, args []string) {
		deps.exitCode = runOperationWithCapabilities(deps.ctx, deps, commandPath(cmd), protocol.StageWorkspaceVerify, operationCapabilities(), func(ctx context.Context, emitter *protocol.Emitter) (sessionSuccess, error) {
			layout := deps.global.layout
			dir := layout.OperationsDir()
			parent, err := filesystem.EnsureManagedDirectory(ctx, layout, dir)
			if err != nil {
				return sessionSuccess{}, err
			}
			lock, err := filesystem.TryLockFile(layout.OperationLockFile())
			closeErr := parent.Close()
			if err != nil {
				return sessionSuccess{}, &commandError{code: protocol.CodeMutationInProgress, stage: protocol.StageWorkspaceVerify, message: "无法独占交接锁，请退出其他启动进程后重试", cause: err}
			}
			defer lock.Close()
			releaseProof := handoff.HoldStopProof(layout)
			defer releaseProof()
			if closeErr != nil {
				return sessionSuccess{}, closeErr
			}
			if err := emitter.EmitState(protocol.StateEvent{Stage: protocol.StageWorkspaceVerify, Status: protocol.StateRunning, Message: "已获取交接锁", Details: map[string]any{"locked": true}}); err != nil {
				return sessionSuccess{}, err
			}
			// 宿主崩溃也会关闭匿名管道。文件本身无需删除。
			err = waitForOperationOwner(ctx, deps.io.In)
			return sessionSuccess{message: "已释放交接锁"}, err
		})
	}})
	for _, action := range []string{"baseline-digest", "verify-takeover", "backup-quiescent", "swap", "recover", "latest-backup", "restore-backup", "settle", "prune-backups", "discard-candidate"} {
		cmd := &cobra.Command{Use: action, Args: cobra.NoArgs, Short: "执行 " + action, RunE: func(cmd *cobra.Command, _ []string) error {
			if protocol.ValidOperationID(id) {
				deps.handoffID = id
			}
			stage := protocol.StageWorkspaceSwap
			switch action {
			case "baseline-digest", "verify-takeover", "backup-quiescent":
				stage = protocol.StageWorkspaceVerify
			case "settle", "prune-backups", "discard-candidate":
				stage = protocol.StageWorkspaceCleanup
			}
			deps.exitCode = runOperationWithStdinCancel(deps.ctx, deps, commandPath(cmd), stage, append(operationCapabilities(), string(protocol.CapabilityStdinCancel)), func(ctx context.Context, emitter *protocol.Emitter) (sessionSuccess, error) {
				if action == "baseline-digest" {
					layout := deps.global.layout
					// 提前交付本地源码检查，允许宿主在摘要计算期间查撤包。检查不可用时，
					// 保持仅摘要契约，宿主将独立执行 workspace check 获取完整错误。
					if service, err := deps.options.workspaceFactory(layout); err == nil {
						if current, err := service.Check(ctx); err == nil {
							if err := emitter.EmitState(protocol.StateEvent{
								Stage: protocol.StageWorkspaceCheck, Status: protocol.StateRunning,
								Message: "已核对本地源码，正在核验现役环境",
								Details: map[string]any{"workspace": workspaceCheckDetails(current)},
							}); err != nil {
								return sessionSuccess{}, err
							}
						}
					}
					digest, err := uv.EnvironmentDigest(ctx, layout, layout.VenvDir(), nil)
					return sessionSuccess{message: "现役环境摘要", details: map[string]any{"environmentDigest": digest}}, err
				}
				verify := func(ctx context.Context, request uv.CandidateVerifyRequest) (uv.CandidateVerifyResult, error) {
					service, err := deps.options.environmentFactory(deps.global.layout)
					if err != nil {
						return uv.CandidateVerifyResult{}, err
					}
					candidate, ok := service.(candidateEnvironmentService)
					if !ok {
						return uv.CandidateVerifyResult{}, errors.New("environment service does not support candidate verification")
					}
					if err := requireUVReady(ctx, service, nil); err != nil {
						return uv.CandidateVerifyResult{}, err
					}
					return candidate.VerifyCandidate(ctx, request)
				}
				details, err := handoff.Run(ctx, deps.global.layout, root, id, action, stderrAuditor{err: deps.io.Err}, verify, deps.global.mirrorPolicy.Offline())
				if err != nil {
					if ctx.Err() != nil {
						return sessionSuccess{}, ctx.Err()
					}
					code, retry := "HANDOFF_FAILED", true
					var f *handoff.Failure
					if errors.As(err, &f) {
						code, retry = f.Code, f.Retryable
					}
					wireCode := protocol.CodeUpdateStateAmbiguous
					switch code {
					case "DIRECTORY_OCCUPIED":
						wireCode = protocol.CodeDirectoryOccupied
					case "BACKEND_STILL_RUNNING":
						wireCode = protocol.CodeBackendStillRunning
					case "INVALID_OPERATION":
						wireCode = protocol.CodeInvalidArgument
					default:
						if _, known := protocol.LookupErrorDefinition(protocol.Code(code)); known {
							wireCode = protocol.Code(code)
						}
					}
					failure := map[string]any{"failedStage": action, "code": code, "retryable": retry}
					if wireCode != protocol.CodeMutationInProgress && wireCode != protocol.CodeBackendStillRunning && wireCode != protocol.CodeMutexOperationFailed {
						failure["recoveryResult"] = "repair_required"
					}
					return sessionSuccess{}, &commandError{code: wireCode, stage: stage, message: err.Error(), details: failure, cause: err}
				}
				return sessionSuccess{message: "操作完成", details: details}, nil
			})
			return nil
		}}
		group.AddCommand(cmd)
	}
	return group
}

func waitForOperationOwner(ctx context.Context, in io.Reader) error {
	done := make(chan error, 1)
	go func() { _, err := io.Copy(io.Discard, in); done <- err }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		if closer, ok := in.(io.Closer); ok {
			_ = closer.Close()
		}
		return ctx.Err()
	}
}
