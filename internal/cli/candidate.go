package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"runtime"

	"github.com/spf13/cobra"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/lock"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/uv"
)

type candidateEnvironmentService interface {
	SolveCandidate(context.Context, uv.CandidateSolveRequest) (uv.CandidateSolveResult, error)
	PrepareCandidate(context.Context, uv.CandidatePrepareRequest) (uv.CandidatePrepareResult, error)
	VerifyCandidate(context.Context, uv.CandidateVerifyRequest) (uv.CandidateVerifyResult, error)
}

func candidateCapabilities() []string {
	if platformCommandError(runtime.GOOS, runtime.GOARCH, "candidate solve", protocol.StageCandidateSolve) != nil {
		return nil
	}
	return []string{string(protocol.CapabilityCandidateSolveV1)}
}

func candidateGroup(deps *deps) *cobra.Command {
	group := &cobra.Command{Use: "candidate", Short: "联合求解与独立候选环境操作"}
	group.AddCommand(
		newCandidateCommand(deps, "solve", "按源隔离执行受管 uv 联合求解并产出原样原生锁与尝试证据", protocol.StageCandidateSolve, true, runCandidateSolve),
		newCandidateCommand(deps, "prepare", "在 AcquireStaging 锁下按原样原生锁准备并核验独立候选 venv", protocol.StageCandidatePrepare, true, runCandidatePrepare),
		newCandidateCommand(deps, "verify", "只读重验独立候选环境的锁哈希、wheel 完整性、源码提交、平台、SDK 与基线", protocol.StageCandidateVerify, false, runCandidateVerify),
	)
	return group
}

type candidateHandler func(ctx context.Context, deps *deps, cmd *cobra.Command, emitter *protocol.Emitter, svc candidateEnvironmentService, opID string, logger workspaceLogger) (sessionSuccess, error)

func newCandidateCommand(deps *deps, use, short string, stage protocol.Stage, stagingLock bool, handler candidateHandler) *cobra.Command {
	cmd := &cobra.Command{
		Use:   use,
		Short: short,
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			deps.exitCode = runOperationWithStdinCancel(
				deps.ctx, deps, commandPath(c), stage,
				append([]string{string(protocol.CapabilityStdinCancel)}, candidateCapabilities()...),
				func(ctx context.Context, emitter *protocol.Emitter) (success sessionSuccess, returnErr error) {
					opID, err := c.Flags().GetString("operation-id")
					if err != nil || !protocol.ValidOperationID(opID) {
						return sessionSuccess{}, &commandError{code: protocol.CodeInvalidArgument, stage: stage, message: "缺少或无效的 --operation-id（必须为 26 位规范 ULID）", details: map[string]any{"field": "operation-id"}, cause: errors.New("invalid operation-id")}
					}
					if stagingLock {
						release, err := acquireCandidateStagingLock(ctx, deps, stage)
						if err != nil {
							return sessionSuccess{}, err
						}
						defer func() {
							if closeErr := release(); closeErr != nil {
								returnErr = errors.Join(returnErr, mutationCloseError(closeErr))
							}
						}()
					}
					service, err := deps.options.environmentFactory(deps.global.layout)
					if err != nil {
						return sessionSuccess{}, err
					}
					candidateSvc, ok := service.(candidateEnvironmentService)
					if !ok {
						return sessionSuccess{}, &commandError{code: protocol.CodeUnsupportedMode, stage: stage, message: "当前环境服务不支持候选求解能力", details: map[string]any{}, cause: errors.New("candidate operations unsupported")}
					}
					logger, err := openM5Logger(ctx, deps, "candidate "+use, emitter.OperationID())
					if err != nil {
						return sessionSuccess{}, err
					}
					defer func() {
						if closeErr := logger.Close(); closeErr != nil {
							returnErr = errors.Join(returnErr, stateStoreError(protocol.StageWorkspaceCleanup, closeErr))
						}
					}()
					line := uvLogLine(logger)
					if err := requireUVReady(ctx, service, line); err != nil {
						return sessionSuccess{}, err
					}
					return handler(ctx, deps, c, emitter, candidateSvc, opID, logger)
				},
			)
			return nil
		},
	}
	cmd.Flags().String("operation-id", "", "本次操作的 26 位规范 ULID 编号")
	if use == "verify" {
		cmd.Flags().Bool("lock-only", false, "仅核验原生锁和证据，供恢复前复查撤包")
		cmd.Flags().String("expected-digest", "", "可选：期望的 candidateDigest（sha256:<64hex>）")
	}
	return cmd
}

func runCandidateSolve(ctx context.Context, deps *deps, _ *cobra.Command, emitter *protocol.Emitter, svc candidateEnvironmentService, opID string, logger workspaceLogger) (sessionSuccess, error) {
	if err := emitM5Progress(emitter, protocol.StageCandidateSolve, protocol.ProgressRunning, "正在按源隔离执行联合求解"); err != nil {
		return sessionSuccess{}, err
	}
	res, err := svc.SolveCandidate(ctx, uv.CandidateSolveRequest{
		OperationID:  opID,
		MirrorPolicy: deps.global.mirrorPolicy,
		Line:         uvLogLine(logger),
		Progress:     relayProgress(emitter, protocol.StageCandidateSolve, "正在下载受管 Python"),
		RelayLog:     relayLog(logger),
		Attempt: func(_ context.Context, source uv.SolverSource, index, total int) error {
			cur, tot := int64(index), int64(total)
			return emitter.EmitProgress(protocol.ProgressEvent{Stage: protocol.StageCandidateSolve, Status: protocol.ProgressRunning, Current: &cur, Total: &tot, Source: source.Key, Message: fmt.Sprintf("正在使用包索引源 %s 执行联合求解", source.Key)})
		},
	})
	if err != nil {
		return sessionSuccess{}, err
	}
	if err := emitM5Progress(emitter, protocol.StageCandidateSolve, protocol.ProgressSucceeded, "联合求解完成并已保存原生锁与证据"); err != nil {
		return sessionSuccess{}, err
	}
	return sessionSuccess{
		message: "联合求解完成",
		details: map[string]any{
			"operationId": res.OperationID, "outcome": res.Outcome,
			"selectedSource": res.SelectedSource, "selectedIndexUrl": res.SelectedIndexURL,
			"lockPath": res.LockPath, "lockSha256": res.LockSHA256, "lockSizeBytes": res.LockSizeBytes,
			"evidencePath": res.EvidencePath, "uvVersion": res.UVVersion, "attemptCount": res.AttemptCount, "wheels": res.Wheels,
		},
	}, nil
}

func runCandidatePrepare(ctx context.Context, deps *deps, _ *cobra.Command, emitter *protocol.Emitter, svc candidateEnvironmentService, opID string, logger workspaceLogger) (sessionSuccess, error) {
	if err := emitM5Progress(emitter, protocol.StageCandidatePrepare, protocol.ProgressRunning, "正在按原生锁准备独立候选环境"); err != nil {
		return sessionSuccess{}, err
	}
	res, err := svc.PrepareCandidate(ctx, uv.CandidatePrepareRequest{
		OperationID: opID, MirrorPolicy: deps.global.mirrorPolicy, Line: uvLogLine(logger),
		Progress: relayProgress(emitter, protocol.StageCandidatePrepare, "正在下载候选环境依赖"),
		RelayLog: relayLog(logger),
	})
	if err != nil {
		return sessionSuccess{}, err
	}
	if err := emitM5Progress(emitter, protocol.StageCandidatePrepare, protocol.ProgressSucceeded, "独立候选环境已准备并通过全量核验"); err != nil {
		return sessionSuccess{}, err
	}
	return sessionSuccess{
		message: "独立候选环境准备完成",
		details: map[string]any{
			"operationId": res.OperationID, "venvDir": res.VenvDir, "stagedSourceDir": res.StagedSourceDir,
			"lockSha256": res.LockSHA256, "lockSizeBytes": res.LockSizeBytes,
			"selectedSource": res.SelectedSource, "selectedIndexUrl": res.SelectedIndexURL,
			"candidateDigest": res.CandidateDigest, "verifiedAt": res.VerifiedAt,
			"installedDistCount": res.InstalledDistCount, "wheels": res.Wheels,
		},
	}, nil
}

func runCandidateVerify(ctx context.Context, deps *deps, cmd *cobra.Command, emitter *protocol.Emitter, svc candidateEnvironmentService, opID string, logger workspaceLogger) (sessionSuccess, error) {
	expectedDigest, _ := cmd.Flags().GetString("expected-digest")
	lockOnly, _ := cmd.Flags().GetBool("lock-only")
	if lockOnly && expectedDigest != "" {
		return sessionSuccess{}, &commandError{code: protocol.CodeInvalidArgument, stage: protocol.StageCandidateVerify, message: "仅核验锁时不可指定环境摘要"}
	}
	if err := emitM5Progress(emitter, protocol.StageCandidateVerify, protocol.ProgressRunning, "正在核验独立候选环境完整性"); err != nil {
		return sessionSuccess{}, err
	}
	res, err := svc.VerifyCandidate(ctx, uv.CandidateVerifyRequest{OperationID: opID, LockOnly: lockOnly, ExpectedDigest: expectedDigest, Offline: deps.global.mirrorPolicy.Offline(), Line: uvLogLine(logger)})
	if err != nil {
		return sessionSuccess{}, err
	}
	if lockOnly {
		return sessionSuccess{message: "候选原生锁核验通过", details: map[string]any{
			"operationId": res.OperationID, "lockVerified": true, "lockSha256": res.LockSHA256, "wheels": res.Wheels,
		}}, nil
	}
	if err := emitM5Progress(emitter, protocol.StageCandidateVerify, protocol.ProgressSucceeded, "独立候选环境核验通过"); err != nil {
		return sessionSuccess{}, err
	}
	return sessionSuccess{
		message: "独立候选环境核验通过",
		details: map[string]any{
			"operationId": res.OperationID, "verified": res.Verified,
			"lockSha256": res.LockSHA256, "candidateDigest": res.CandidateDigest,
			"selectedSource": res.SelectedSource, "selectedIndexUrl": res.SelectedIndexURL,
			"platform": res.Platform, "pythonVersion": res.PythonVersion, "sdkVersion": res.SDKVersion,
			"targetSourceCommit": res.TargetSourceCommit, "stagedSourceDir": res.StagedSourceDir,
			"installedDistCount": res.InstalledDistCount, "wheels": res.Wheels,
		},
	}, nil
}

func acquireCandidateStagingLock(ctx context.Context, deps *deps, stage protocol.Stage) (func() error, error) {
	locks, err := lock.NewSet(ctx, deps.global.layout)
	if err != nil {
		return nil, mapCandidateLockError(err, stage)
	}
	acq, err := locks.AcquireStaging(ctx)
	if err != nil {
		return nil, errors.Join(mapCandidateLockError(err, stage), locks.Close())
	}
	lease := acq.Lease()
	return func() error {
		var leaseErr error
		if lease != nil {
			leaseErr = lease.Close()
		}
		var closer io.Closer = locks
		return errors.Join(leaseErr, closer.Close())
	}, nil
}

func mapCandidateLockError(err error, stage protocol.Stage) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	code := protocol.CodeMutexOperationFailed
	var coded interface{ Code() protocol.Code }
	if errors.As(err, &coded) && coded.Code() != "" {
		code = coded.Code()
	}
	return &commandError{code: code, stage: stage, message: "无法获取候选暂存锁", details: map[string]any{}, cause: err}
}
