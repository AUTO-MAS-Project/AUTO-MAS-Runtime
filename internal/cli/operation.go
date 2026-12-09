package cli

import (
	"context"
	"errors"
	"runtime"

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

func operationGroup(deps *deps) *cobra.Command {
	group := &cobra.Command{Use: "operation", Short: "受管候选换入与数据恢复"}
	var id, root string
	group.PersistentFlags().StringVar(&id, "operation-id", "", "当前 Electron 操作编号")
	group.PersistentFlags().StringVar(&root, "data-root", "", "用户数据根目录（默认应用根）")
	for _, action := range []string{"baseline-digest", "verify-takeover", "backup-quiescent", "swap", "recover", "settle"} {
		cmd := &cobra.Command{Use: action, Args: cobra.NoArgs, Short: "执行 " + action, RunE: func(cmd *cobra.Command, _ []string) error {
			if protocol.ValidOperationID(id) {
				deps.handoffID = id
			}
			stage := protocol.StageWorkspaceSwap
			switch action {
			case "baseline-digest", "verify-takeover", "backup-quiescent":
				stage = protocol.StageWorkspaceVerify
			case "settle":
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
