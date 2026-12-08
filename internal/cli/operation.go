package cli

import (
	"context"
	"errors"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/handoff"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol"
	"github.com/spf13/cobra"
)

func operationGroup(deps *deps) *cobra.Command {
	group := &cobra.Command{Use: "operation", Short: "受管候选换入与数据恢复"}
	var id, root string
	group.PersistentFlags().StringVar(&id, "operation-id", "", "当前 Electron 操作编号")
	group.PersistentFlags().StringVar(&root, "data-root", "", "用户数据根目录（默认应用根）")
	for _, action := range []string{"verify-takeover", "backup-quiescent", "swap", "recover", "settle"} {
		cmd := &cobra.Command{Use: action, Args: cobra.NoArgs, Short: "执行 " + action, RunE: func(cmd *cobra.Command, _ []string) error {
			if protocol.ValidOperationID(id) {
				deps.handoffID = id
			}
			stage := protocol.StageWorkspaceSwap
			deps.exitCode = runOperationWithCapabilities(deps.ctx, deps, commandPath(cmd), stage, []string{string(protocol.CapabilityOperationHandoff)}, func(ctx context.Context, _ *protocol.Emitter) (sessionSuccess, error) {
				details, err := handoff.Run(ctx, deps.global.layout, root, id, action, stderrAuditor{err: deps.io.Err})
				if err != nil {
					code, retry := "HANDOFF_FAILED", true
					var f *handoff.Failure
					if errors.As(err, &f) {
						code, retry = f.Code, f.Retryable
					}
					failure := map[string]any{"failedStage": action, "code": code, "retryable": retry, "recoveryResult": "repair_required"}
					wireCode := protocol.CodeUpdateStateAmbiguous
					switch code {
					case "DIRECTORY_OCCUPIED":
						wireCode = protocol.CodeDirectoryOccupied
					case "BACKEND_STILL_RUNNING":
						wireCode = protocol.CodeBackendStillRunning
					case "INVALID_OPERATION":
						wireCode = protocol.CodeInvalidArgument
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
