package cli

import (
	"context"
	"errors"
	"io"
	"runtime"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/filesystem"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/handoff"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/uv"
	"github.com/spf13/cobra"
)

func operationCapabilities() []string {
	if platformCommandError(runtime.GOOS, runtime.GOARCH, "operation swap", protocol.StageWorkspaceSwap) != nil {
		return nil
	}
	return []string{string(protocol.CapabilityOperationHandoff)}
}

func operationCoordinatorCapabilities() []string {
	if runtime.GOOS != "windows" {
		return nil
	}
	return []string{string(protocol.CapabilityOperationCoordinator)}
}

func operationGroup(deps *deps) *cobra.Command {
	group := &cobra.Command{Use: "operation", Short: "受管候选换入与数据恢复"}
	var id, root string
	group.PersistentFlags().StringVar(&id, "operation-id", "", "当前 Electron 操作编号")
	group.PersistentFlags().StringVar(&root, "data-root", "", "用户数据根目录（默认应用根）")
	group.AddCommand(operationLeaseCommand(deps))
	for _, action := range []string{"baseline-digest", "verify-takeover", "seed-source", "backup-quiescent", "swap", "recover", "recover-startup", "settle", "discard-candidate"} {
		cmd := &cobra.Command{Use: action, Args: cobra.NoArgs, Short: "执行 " + action, RunE: func(cmd *cobra.Command, _ []string) error {
			if protocol.ValidOperationID(id) {
				deps.handoffID = id
			}
			stage := protocol.StageWorkspaceSwap
			switch action {
			case "baseline-digest", "verify-takeover", "backup-quiescent":
				stage = protocol.StageWorkspaceVerify
			case "settle", "discard-candidate":
				stage = protocol.StageWorkspaceCleanup
			}
			deps.exitCode = runOperationWithStdinCancel(deps.ctx, deps, commandPath(cmd), stage, append(operationCapabilities(), string(protocol.CapabilityStdinCancel)), func(ctx context.Context, _ *protocol.Emitter) (sessionSuccess, error) {
				if action == "baseline-digest" {
					layout := deps.global.layout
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

func operationLeaseCommand(deps *deps) *cobra.Command {
	return &cobra.Command{
		Use:   "lease",
		Short: "持有启动交接锁直到主进程关闭输入",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			const stage = protocol.StageWorkspaceVerify
			capabilities := operationCoordinatorCapabilities()
			deps.exitCode = runOperationWithCapabilities(deps.ctx, deps, commandPath(cmd), stage, capabilities,
				func(ctx context.Context, emitter *protocol.Emitter) (_ sessionSuccess, returnErr error) {
					if len(capabilities) == 0 {
						return sessionSuccess{}, &commandError{code: protocol.CodeUnsupportedMode, stage: stage, message: "当前平台不支持交接操作锁"}
					}
					lease, err := filesystem.OpenOperationCoordinator(ctx, deps.global.layout)
					if errors.Is(err, filesystem.ErrOperationCoordinatorBusy) {
						return sessionSuccess{}, &commandError{code: protocol.CodeMutationInProgress, stage: stage, message: "已有进程在处理此安装的更新交接"}
					}
					if err != nil {
						return sessionSuccess{}, &commandError{code: protocol.CodeMutexOperationFailed, stage: stage, message: "无法获取更新交接锁", cause: err}
					}
					defer func() { returnErr = errors.Join(returnErr, lease.Close()) }()
					if err := emitter.EmitState(protocol.StateEvent{
						Stage: stage, Status: protocol.StateRunning, Message: "更新交接锁已获取",
						Details: map[string]any{"leaseAcquired": true},
					}); err != nil {
						return sessionSuccess{}, err
					}
					inputEnded := make(chan error, 1)
					go func() {
						_, err := io.Copy(io.Discard, deps.io.In)
						inputEnded <- err
					}()
					select {
					case <-ctx.Done():
						return sessionSuccess{}, ctx.Err()
					case err := <-inputEnded:
						return sessionSuccess{message: "更新交接锁已释放"}, err
					}
				})
			return nil
		},
	}
}
