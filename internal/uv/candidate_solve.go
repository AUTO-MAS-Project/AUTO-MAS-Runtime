package uv

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/filesystem"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/mirror"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol"
)

// CandidateService 承接受管 uv 按源隔离联合求解、独立候选准备与只读核验（T15.2 / #2442）。
// 仅读写 T01 冻结产物路径，绝不写 active.json 或修改现役 venv/repo。
type CandidateService struct {
	layout  *config.Layout
	runner  Runner
	remover TreeRemover
	plan    mirror.PlanFunc
	clock   func() time.Time
}

// NewCandidateService 创建候选求解与校验服务；plan 为 nil 时回退默认包索引目录顺序。
func NewCandidateService(
	layout *config.Layout,
	runner Runner,
	remover TreeRemover,
	plan mirror.PlanFunc,
) (*CandidateService, error) {
	if layout == nil || runner == nil || remover == nil {
		return nil, errors.New("candidate service dependencies are incomplete")
	}
	if plan == nil {
		catalog, err := mirror.DefaultCatalog()
		if err != nil {
			return nil, fmt.Errorf("build candidate mirror catalog: %w", err)
		}
		plan = mirror.CatalogPlanFunc(catalog)
	}
	return &CandidateService{
		layout:  layout,
		runner:  runner,
		remover: remover,
		plan:    plan,
		clock:   time.Now,
	}, nil
}

// CandidateSolveRequest 描述一次按源隔离的联合求解请求。
type CandidateSolveRequest struct {
	OperationID  string
	MirrorPolicy mirror.Policy
	Line         LineFunc
	Attempt      func(ctx context.Context, source SolverSource, index, total int) error
}

// CandidateSolveResult 保存联合求解成功后的稳定产物摘要。
type CandidateSolveResult struct {
	OperationID      string
	Outcome          string
	SelectedSource   string
	SelectedIndexURL string
	LockPath         string
	LockSHA256       string
	LockSizeBytes    int64
	EvidencePath     string
	UVVersion        string
	AttemptCount     int
	Wheels           []LockedWheelRecord
}

// CandidatePrepareRequest 描述基于原生锁准备独立候选 venv 的请求。
type CandidatePrepareRequest struct {
	OperationID  string
	MirrorPolicy mirror.Policy
	Line         LineFunc
}

// CandidatePrepareResult 保存独立候选环境准备并核验通过后的稳定摘要。
type CandidatePrepareResult struct {
	OperationID        string
	VenvDir            string
	StagedSourceDir    string
	LockSHA256         string
	LockSizeBytes      int64
	SelectedSource     string
	SelectedIndexURL   string
	CandidateDigest    string
	VerifiedAt         string
	Wheels             []LockedWheelRecord
	InstalledDistCount int
}

// Solve 读取 solver-input.json，按源隔离暂存目录与缓存执行受管 uv lock，
// 写出原样 native.uv.lock（成功时）与 evidence.json（成功/失败均写出）。
func (s *CandidateService) Solve(
	ctx context.Context,
	request CandidateSolveRequest,
) (result CandidateSolveResult, returnErr error) {
	if err := s.validateOp(ctx, request.OperationID, protocol.StageCandidateSolve); err != nil {
		return CandidateSolveResult{}, err
	}
	input, target, err := s.loadSolverInput(request.OperationID, protocol.StageCandidateSolve)
	if err != nil {
		return CandidateSolveResult{}, err
	}
	if input.StagedSourceDir != "" {
		if err := verifyStagedSource(s.layout, input.StagedSourceDir, input.Target.TargetSourceCommit, input.Target.SDKVersion); err != nil {
			return CandidateSolveResult{}, newError(protocol.CodeCandidateVerifyFailed, protocol.StageCandidateSolve, "暂存源码提交或 SDK 与目标不一致", map[string]any{"operationId": request.OperationID}, err)
		}
	}
	sources, offline, err := s.resolveSources(ctx, input, request.MirrorPolicy, protocol.StageCandidateSolve)
	if err != nil {
		return CandidateSolveResult{}, err
	}

	stagingRoot, err := s.layout.SolveStagingDir(request.OperationID)
	if err != nil {
		return CandidateSolveResult{}, err
	}
	if err := s.removeTree(ctx, filesystem.DeleteSolveStaging, stagingRoot, request.OperationID, "remove candidate solve staging"); err != nil {
		return CandidateSolveResult{}, err
	}
	defer func() {
		cleanupCtx, cancel := stagingCleanupContext(ctx)
		defer cancel()
		returnErr = errors.Join(returnErr, s.removeTree(cleanupCtx, filesystem.DeleteSolveStaging, stagingRoot, request.OperationID, "remove candidate solve staging"))
	}()

	lockPath, err := s.layout.OperationNativeLockFile(request.OperationID)
	if err != nil {
		return CandidateSolveResult{}, err
	}
	evidencePath, err := s.layout.OperationEvidenceFile(request.OperationID)
	if err != nil {
		return CandidateSolveResult{}, err
	}

	attempts := make([]SourceAttempt, 0, len(sources))
	inputDigest := input.Digest()
	saveEvidence := func(outcome, srcKey, srcURL, lockRel, lockSHA string, lockSize int64) error {
		return writeJSONFile(evidencePath, SolveEvidence{
			SchemaVersion:      candidateSchemaVersion,
			OperationID:        request.OperationID,
			GeneratedAt:        s.clock().UTC().Format(time.RFC3339),
			UVVersion:          FixedVersion,
			Outcome:            outcome,
			SolverInputDigest:  inputDigest,
			SelectedSource:     srcKey,
			SelectedIndexURL:   srcURL,
			LockPath:           lockRel,
			LockSHA256:         lockSHA,
			LockSizeBytes:      lockSize,
			TargetSourceCommit: input.Target.TargetSourceCommit,
			SDKVersion:         input.Target.SDKVersion,
			Platform:           input.Target.Platform,
			BaselineDigest:     input.Baseline.Digest(),
			SourceAttempts:     attempts,
		})
	}
	for index, source := range sources {
		if err := ctx.Err(); err != nil {
			_ = saveEvidence("query_incomplete", "", "", "", "", 0)
			return CandidateSolveResult{}, err
		}
		if request.Attempt != nil {
			if err := request.Attempt(ctx, source, index+1, len(sources)); err != nil {
				return CandidateSolveResult{}, err
			}
		}

		// 每源使用独立 attempt-NN/{project,cache,venv} 实现隔离，退出时由 defer 统一经受管 filesystem 清理。
		attemptDir := filepath.Join(stagingRoot, fmt.Sprintf("attempt-%02d", index+1))
		attemptProjectDir := filepath.Join(attemptDir, "project")
		attemptCacheDir := filepath.Join(attemptDir, "cache")
		if err := writeSolveProject(attemptProjectDir, input, target); err != nil {
			return CandidateSolveResult{}, newError(protocol.CodeStateWriteFailed, protocol.StageCandidateSolve, "无法构造候选求解项目", map[string]any{"operationId": request.OperationID}, err)
		}
		if err := os.MkdirAll(attemptCacheDir, 0o700); err != nil {
			return CandidateSolveResult{}, newError(protocol.CodeStateWriteFailed, protocol.StageCandidateSolve, "无法创建候选求解缓存目录", map[string]any{"operationId": request.OperationID}, err)
		}

		args := []string{"lock", "--project", attemptProjectDir, "--python", input.Target.PythonVersion}
		runOpts := RunOptions{
			Stage:            protocol.StageCandidateSolve,
			ProjectDir:       attemptProjectDir,
			ProjectEnvDir:    filepath.Join(attemptDir, "venv"),
			PythonInstallDir: s.layout.PythonDir(),
			CacheDir:         attemptCacheDir,
			PythonVersion:    input.Target.PythonVersion,
			Commit:           input.Target.TargetSourceCommit,
			Line:             request.Line,
		}
		if offline {
			runOpts = withOfflineUV(runOpts)
		} else {
			args = append(args, "--refresh")
			if strings.TrimSpace(source.SimpleURL) != "" {
				args = append(args, "--default-index", strings.TrimSpace(source.SimpleURL))
			}
		}

		startedAt := s.clock()
		uvRes, runErr := s.runner.Run(ctx, args, runOpts)
		dur := uvRes.Duration
		if dur <= 0 {
			dur = s.clock().Sub(startedAt)
		}
		if errors.Is(runErr, context.Canceled) || errors.Is(runErr, context.DeadlineExceeded) {
			attempts = append(attempts, SourceAttempt{Tool: "uv", Source: source.Key, IndexURL: source.SimpleURL, ExitCode: uvRes.ExitCode, QueryIncomplete: true, Status: "cancelled", DurationMS: dur.Milliseconds(), Stdout: truncateEvidenceText(uvRes.Stdout), Stderr: truncateEvidenceText(uvRes.Stderr)})
			_ = saveEvidence("query_incomplete", "", "", "", "", 0)
			return CandidateSolveResult{}, runErr
		}

		if runErr == nil && uvRes.ExitCode == 0 {
			lockBytes, readErr := readManagedRegularFile(filepath.Join(attemptProjectDir, "uv.lock"), maxUVLockFileBytes)
			if readErr != nil {
				attempts = append(attempts, SourceAttempt{Tool: "uv", Source: source.Key, IndexURL: source.SimpleURL, ExitCode: 0, QueryIncomplete: true, Status: "artifact_read_failed", DurationMS: dur.Milliseconds(), Stdout: truncateEvidenceText(uvRes.Stdout), Stderr: truncateEvidenceText(uvRes.Stderr), Detail: readErr.Error()})
				continue
			}
			var allowedSources []SolverSource
			if !offline && source.SimpleURL != "" {
				allowedSources = []SolverSource{source}
			}
			lockedWheels, verifyErr := verifyLockForInput(lockBytes, input, target, allowedSources)
			if verifyErr != nil {
				attempts = append(attempts, SourceAttempt{Tool: "uv", Source: source.Key, IndexURL: source.SimpleURL, ExitCode: 0, QueryIncomplete: true, Status: "lock_rejected", DurationMS: dur.Milliseconds(), Stdout: truncateEvidenceText(uvRes.Stdout), Stderr: truncateEvidenceText(uvRes.Stderr), Detail: verifyErr.Error()})
				continue
			}
			if err := writeAtomicFile(lockPath, lockBytes); err != nil {
				return CandidateSolveResult{}, newError(protocol.CodeStateWriteFailed, protocol.StageCandidateSolve, "写入原生锁文件失败", map[string]any{"operationId": request.OperationID}, err)
			}
			lockSHA := sha256Hex(lockBytes)
			lockSize := int64(len(lockBytes))
			attempts = append(attempts, SourceAttempt{Tool: "uv", Source: source.Key, IndexURL: source.SimpleURL, ExitCode: 0, QueryIncomplete: false, Status: "succeeded", DurationMS: dur.Milliseconds(), Stdout: truncateEvidenceText(uvRes.Stdout), Stderr: truncateEvidenceText(uvRes.Stderr)})
			lockRel := relativeToAppRoot(s.layout, lockPath)
			evidenceRel := relativeToAppRoot(s.layout, evidencePath)
			if err := saveEvidence("solved", source.Key, source.SimpleURL, lockRel, lockSHA, lockSize); err != nil {
				return CandidateSolveResult{}, newError(protocol.CodeStateWriteFailed, protocol.StageCandidateSolve, "写入求解尝试证据失败", map[string]any{"operationId": request.OperationID}, err)
			}
			return CandidateSolveResult{
				OperationID:      request.OperationID,
				Outcome:          "solved",
				SelectedSource:   source.Key,
				SelectedIndexURL: source.SimpleURL,
				LockPath:         lockRel,
				LockSHA256:       lockSHA,
				LockSizeBytes:    lockSize,
				EvidencePath:     evidenceRel,
				UVVersion:        FixedVersion,
				AttemptCount:     len(attempts),
				Wheels:           lockedWheels,
			}, nil
		}

		status, incomplete, detail := classifyUVSolveFailure(uvRes, runErr, offline)
		attempts = append(attempts, SourceAttempt{Tool: "uv", Source: source.Key, IndexURL: source.SimpleURL, ExitCode: uvRes.ExitCode, QueryIncomplete: incomplete, Status: status, DurationMS: dur.Milliseconds(), Stdout: truncateEvidenceText(uvRes.Stdout), Stderr: truncateEvidenceText(uvRes.Stderr), Detail: detail})
	}

	outcome := "query_incomplete"
	if allSourcesProvenUnsolvable(attempts) {
		outcome = "unsolvable"
	}
	if err := saveEvidence(outcome, "", "", "", "", 0); err != nil {
		return CandidateSolveResult{}, newError(protocol.CodeStateWriteFailed, protocol.StageCandidateSolve, "写入求解尝试证据失败", map[string]any{"operationId": request.OperationID}, err)
	}
	details := map[string]any{
		"operationId":  request.OperationID,
		"outcome":      outcome,
		"evidencePath": relativeToAppRoot(s.layout, evidencePath),
		"attemptCount": len(attempts),
		"uvVersion":    FixedVersion,
	}
	if outcome == "unsolvable" {
		return CandidateSolveResult{}, newError(protocol.CodeDependencyUnsolvable, protocol.StageCandidateSolve, "全部包索引源均已查清，当前依赖组合无可行解", details, errors.New("all sources proved dependency graph unsolvable"))
	}
	if offline {
		return CandidateSolveResult{}, newError(protocol.CodeNetworkUnavailable, protocol.StageCandidateSolve, "离线缓存不足，无法完成联合求解", details, errors.New("offline solve incomplete"))
	}
	return CandidateSolveResult{}, newError(protocol.CodeUVMetadataReadFailed, protocol.StageCandidateSolve, "联合求解未能完成全部镜像或元数据查询，请重试或切换镜像", details, errors.New("one or more sources did not complete resolution"))
}

// Prepare 按原样 native.uv.lock 在独立候选目录准备 venv 并完成全量完整性核验。
// 任何下载、安装或校验失败均清理失败候选并原样保留现役环境，避免失败候选进入正式换入。
func (s *CandidateService) Prepare(
	ctx context.Context,
	request CandidatePrepareRequest,
) (result CandidatePrepareResult, returnErr error) {
	if err := s.validateOp(ctx, request.OperationID, protocol.StageCandidatePrepare); err != nil {
		return CandidatePrepareResult{}, err
	}
	input, target, err := s.loadSolverInput(request.OperationID, protocol.StageCandidatePrepare)
	if err != nil {
		return CandidatePrepareResult{}, err
	}
	if input.StagedSourceDir != "" {
		if err := verifyStagedSource(s.layout, input.StagedSourceDir, input.Target.TargetSourceCommit, input.Target.SDKVersion); err != nil {
			return CandidatePrepareResult{}, newError(protocol.CodeCandidateVerifyFailed, protocol.StageCandidatePrepare, "暂存源码提交或 SDK 与目标不一致，拒绝准备候选", map[string]any{"operationId": request.OperationID}, err)
		}
	}
	lockPath, err := s.layout.OperationNativeLockFile(request.OperationID)
	if err != nil {
		return CandidatePrepareResult{}, err
	}
	lockBytes, err := readManagedRegularFile(lockPath, maxUVLockFileBytes)
	if err != nil {
		return CandidatePrepareResult{}, newError(protocol.CodeLockfileMissing, protocol.StageCandidatePrepare, "原生锁文件缺失或不可读取", map[string]any{"operationId": request.OperationID}, err)
	}
	lockSHA := sha256Hex(lockBytes)

	evidence, err := s.readEvidence(request.OperationID)
	if err != nil {
		return CandidatePrepareResult{}, newError(protocol.CodeCandidateVerifyFailed, protocol.StageCandidatePrepare, "求解尝试证据缺失或损坏，需要重新求解后再准备候选", map[string]any{"operationId": request.OperationID, "mismatchReasons": []string{err.Error()}}, err)
	}
	if mismatches := validateEvidenceForInput(evidence, input, lockSHA, request.MirrorPolicy.Offline()); len(mismatches) > 0 {
		return CandidatePrepareResult{}, newError(protocol.CodeCandidateVerifyFailed, protocol.StageCandidatePrepare, "求解输入、锁或基线已相对求解证据变化，需要重新求解", map[string]any{"operationId": request.OperationID, "mismatchReasons": mismatches}, errors.New(strings.Join(mismatches, "; ")))
	}
	selectedSource := SolverSource{Key: evidence.SelectedSource, SimpleURL: evidence.SelectedIndexURL}
	allowedSources := allowedSourcesForLock(selectedSource, request.MirrorPolicy.Offline())
	lockedWheels, err := verifyLockForInput(lockBytes, input, target, allowedSources)
	if err != nil {
		return CandidatePrepareResult{}, newError(protocol.CodeCandidateVerifyFailed, protocol.StageCandidatePrepare, "原生锁前置校验未通过，拒绝准备候选", map[string]any{"operationId": request.OperationID}, err)
	}

	candidateVenvDir, err := s.layout.CandidateVenvDir(request.OperationID)
	if err != nil {
		return CandidatePrepareResult{}, err
	}
	stagingRoot, err := s.layout.SolveStagingDir(request.OperationID)
	if err != nil {
		return CandidatePrepareResult{}, err
	}
	if err := s.removeTree(ctx, filesystem.DeleteCandidateVenv, candidateVenvDir, request.OperationID, "clean previous candidate venv"); err != nil {
		return CandidatePrepareResult{}, err
	}
	if err := s.removeTree(ctx, filesystem.DeleteSolveStaging, stagingRoot, request.OperationID, "clean candidate prepare staging"); err != nil {
		return CandidatePrepareResult{}, err
	}

	succeeded := false
	defer func() {
		cleanupCtx, cancel := stagingCleanupContext(ctx)
		defer cancel()
		returnErr = errors.Join(returnErr, s.removeTree(cleanupCtx, filesystem.DeleteSolveStaging, stagingRoot, request.OperationID, "remove candidate prepare staging"))
		if !succeeded {
			returnErr = errors.Join(returnErr, s.removeTree(cleanupCtx, filesystem.DeleteCandidateVenv, candidateVenvDir, request.OperationID, "remove failed candidate venv"))
		}
	}()

	prepareProjectDir := filepath.Join(stagingRoot, "prepare")
	if err := writeSolveProject(prepareProjectDir, input, target); err != nil {
		return CandidatePrepareResult{}, newError(protocol.CodeDependencySyncFailed, protocol.StageCandidatePrepare, "无法构造候选同步项目", map[string]any{"operationId": request.OperationID}, err)
	}
	if err := os.WriteFile(filepath.Join(prepareProjectDir, "uv.lock"), lockBytes, 0o600); err != nil {
		return CandidatePrepareResult{}, newError(protocol.CodeDependencySyncFailed, protocol.StageCandidatePrepare, "无法复制原生锁至暂存目录", map[string]any{"operationId": request.OperationID}, err)
	}
	if err := os.MkdirAll(filepath.Dir(candidateVenvDir), 0o700); err != nil {
		return CandidatePrepareResult{}, err
	}

	args := []string{"sync", "--project", prepareProjectDir, "--python", input.Target.PythonVersion, "--frozen", "--no-default-groups", "--no-install-workspace"}
	runOpts := RunOptions{
		Stage:            protocol.StageCandidatePrepare,
		ProjectDir:       prepareProjectDir,
		ProjectEnvDir:    candidateVenvDir,
		PythonInstallDir: s.layout.PythonDir(),
		CacheDir:         s.layout.UVCacheDir(),
		PythonVersion:    input.Target.PythonVersion,
		Commit:           input.Target.TargetSourceCommit,
		Line:             request.Line,
	}
	if request.MirrorPolicy.Offline() {
		runOpts = withOfflineUV(runOpts)
	} else if selectedSource.SimpleURL != "" {
		args = append(args, "--default-index", selectedSource.SimpleURL)
	}

	uvRes, runErr := s.runner.Run(ctx, args, runOpts)
	if runErr != nil || uvRes.ExitCode != 0 {
		if errors.Is(runErr, context.Canceled) || errors.Is(runErr, context.DeadlineExceeded) {
			return CandidatePrepareResult{}, runErr
		}
		code, msg := protocol.CodeDependencySyncFailed, "独立候选环境安装失败，已保留当前可用环境"
		if request.MirrorPolicy.Offline() {
			code, msg = protocol.CodeNetworkUnavailable, "离线缓存不足，独立候选环境准备失败"
		}
		failure := newError(code, protocol.StageCandidatePrepare, msg, mergeDetails(uvFailureDetails(uvRes, "candidate_prepare_nonzero"), map[string]any{"operationId": request.OperationID, "source": selectedSource.Key}), nonNilRunError(runErr))
		failure.diagnostics = executionDiagnostics(uvRes, runErr, "candidate_prepare")
		return CandidatePrepareResult{}, failure
	}

	if err := s.verifyCandidateInterpreter(ctx, candidateVenvDir, input.Target.PythonVersion, target, request.Line); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return CandidatePrepareResult{}, err
		}
		return CandidatePrepareResult{}, newError(protocol.CodeCandidateVerifyFailed, protocol.StageCandidateVerify, "候选虚拟环境解释器核验失败，已保留当前可用环境", map[string]any{"operationId": request.OperationID, "mismatchReasons": []string{err.Error()}}, err)
	}
	recordDigest, distCount, mismatches := verifyInstalledCandidate(candidateVenvDir, input, target, lockedWheels)
	if len(mismatches) > 0 {
		return CandidatePrepareResult{}, newError(protocol.CodeCandidateVerifyFailed, protocol.StageCandidateVerify, "候选安装文件完整性或 SDK 核验失败，已保留当前可用环境", map[string]any{"operationId": request.OperationID, "lockSha256": lockSHA, "mismatchReasons": mismatches}, errors.New(strings.Join(mismatches, "; ")))
	}

	succeeded = true
	return CandidatePrepareResult{
		OperationID:        request.OperationID,
		VenvDir:            relativeToAppRoot(s.layout, candidateVenvDir),
		StagedSourceDir:    normalizedRelativeOrEmpty(s.layout, input.StagedSourceDir),
		LockSHA256:         lockSHA,
		LockSizeBytes:      int64(len(lockBytes)),
		SelectedSource:     selectedSource.Key,
		SelectedIndexURL:   selectedSource.SimpleURL,
		CandidateDigest:    computeCandidateDigest(input, lockSHA, selectedSource.Key, selectedSource.SimpleURL, lockedWheels, recordDigest),
		VerifiedAt:         s.clock().UTC().Format(time.RFC3339),
		Wheels:             lockedWheels,
		InstalledDistCount: distCount,
	}, nil
}

// classifyUVSolveFailure 执行增补 3 C25 第 4 条的退出码单向语义：
// 绝不仅凭退出码 1 反推无解；只有明确无解诊断且无网络/制品/元数据故障时才标记 queryIncomplete=false。
func classifyUVSolveFailure(result UVResult, runErr error, offline bool) (string, bool, string) {
	if result.ExitCode == 2 {
		return "tool_error", true, "uv exited with code 2 (tool error)"
	}
	if result.ExitCode != 1 {
		if runErr != nil {
			return "tool_error", true, runErr.Error()
		}
		return "tool_error", true, fmt.Sprintf("uv exited with unexpected code %d", result.ExitCode)
	}
	combined := strings.ToLower(result.Stderr + "\n" + result.Stdout)
	// 使用具体网络错误短语而非裸词 "timeout"/"tls"/"certificate"，避免将涉及 async-timeout、tlslite 等包名的无解冲突误判为网络故障。
	for _, sig := range []string{"timed out", "connect timeout", "read timeout", "dns error", "no such host", "connection refused", "connection reset", "error sending request", "tls error", "tls handshake", "invalid certificate", "certificate verify failed", "unknown issuer", "network is unreachable", "failed to connect"} {
		if strings.Contains(combined, sig) {
			return "network_error", true, "uv network error: " + sig
		}
	}
	for _, sig := range []string{"failed to fetch", "failed to download", "failed to read", "failed to parse", "http status", "invalid metadata", "checksum mismatch", "hash mismatch", "unexpected eof", "broken pipe", "i/o error", "offline mode"} {
		if strings.Contains(combined, sig) {
			return "artifact_read_failed", true, "uv metadata/artifact read failed: " + sig
		}
	}
	if offline {
		return "artifact_read_failed", true, "offline solve missing cached metadata"
	}
	if strings.Contains(combined, "no solution found") || (strings.Contains(combined, "because ") && strings.Contains(combined, "unsatisfiable")) {
		return "unsolvable", false, "uv proved requirements unsatisfiable"
	}
	return "artifact_read_failed", true, "uv exit 1 without deterministic unsatisfiable proof"
}

func allSourcesProvenUnsolvable(attempts []SourceAttempt) bool {
	if len(attempts) == 0 {
		return false
	}
	for _, a := range attempts {
		if a.QueryIncomplete || a.Status != "unsolvable" {
			return false
		}
	}
	return true
}

func (s *CandidateService) validateOp(ctx context.Context, operationID string, stage protocol.Stage) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !protocol.ValidOperationID(operationID) {
		return newError(protocol.CodeInvalidArgument, stage, "操作编号格式无效", map[string]any{"field": "operationId"}, errors.New("operationId is not a canonical ULID"))
	}
	return nil
}

func (s *CandidateService) loadSolverInput(operationID string, stage protocol.Stage) (SolverInput, resolvedTarget, error) {
	path, err := s.layout.OperationSolverInputFile(operationID)
	if err != nil {
		return SolverInput{}, resolvedTarget{}, newError(protocol.CodeInvalidArgument, stage, "操作编号无效", map[string]any{}, err)
	}
	data, err := readManagedRegularFile(path, maxCandidateJSONBytes)
	if err != nil {
		return SolverInput{}, resolvedTarget{}, newError(protocol.CodeInvalidArgument, stage, "求解输入文件缺失或不可读取", map[string]any{"operationId": operationID}, err)
	}
	var input SolverInput
	if err := json.Unmarshal(data, &input); err != nil {
		return SolverInput{}, resolvedTarget{}, newError(protocol.CodeInvalidArgument, stage, "求解输入 JSON 格式无效", map[string]any{"operationId": operationID}, err)
	}
	target, err := input.validateAndResolve()
	if err != nil {
		return SolverInput{}, resolvedTarget{}, newError(protocol.CodeInvalidArgument, stage, "求解输入内容无效", map[string]any{"operationId": operationID}, err)
	}
	if input.OperationID != operationID {
		return SolverInput{}, resolvedTarget{}, newError(protocol.CodeInvalidArgument, stage, "求解输入中的操作编号与命令参数不一致", map[string]any{"operationId": operationID}, errors.New("solver input operationId mismatch"))
	}
	return input, target, nil
}

func (s *CandidateService) readEvidence(operationID string) (SolveEvidence, error) {
	path, err := s.layout.OperationEvidenceFile(operationID)
	if err != nil {
		return SolveEvidence{}, err
	}
	data, err := readManagedRegularFile(path, maxCandidateJSONBytes)
	if err != nil {
		return SolveEvidence{}, fmt.Errorf("read evidence.json: %w", err)
	}
	var evidence SolveEvidence
	if err := json.Unmarshal(data, &evidence); err != nil {
		return SolveEvidence{}, fmt.Errorf("parse evidence.json: %w", err)
	}
	if evidence.SchemaVersion != candidateSchemaVersion || evidence.OperationID != operationID {
		return SolveEvidence{}, errors.New("evidence.json schemaVersion or operationId mismatch")
	}
	return evidence, nil
}

func (s *CandidateService) resolveSources(ctx context.Context, input SolverInput, policy mirror.Policy, stage protocol.Stage) ([]SolverSource, bool, error) {
	if policy.Offline() {
		if len(input.Sources) > 0 {
			return []SolverSource{input.Sources[0]}, true, nil
		}
		return []SolverSource{{Key: "offline"}}, true, nil
	}
	if len(input.Sources) > 0 {
		return append([]SolverSource(nil), input.Sources...), false, nil
	}
	plan, err := s.plan(ctx, policy, mirror.KindPackageIndex)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, false, err
		}
		if errors.Is(err, mirror.ErrPolicyRejected) {
			return nil, false, newError(protocol.CodeInvalidArgument, stage, "镜像源选择无效", map[string]any{"sourceKind": mirror.KindPackageIndex.String()}, err)
		}
		return nil, false, fmt.Errorf("build package index plan: %w", err)
	}
	sources := make([]SolverSource, 0, len(plan.Sources()))
	for _, src := range plan.Sources() {
		simpleURL := src.BaseURL()
		if rw, ok := src.PackageIndexRewrite(); ok && rw.SimpleBase() != "" {
			simpleURL = rw.SimpleBase()
		}
		sources = append(sources, SolverSource{Key: src.Key(), SimpleURL: simpleURL})
	}
	if len(sources) == 0 {
		return nil, false, newError(protocol.CodeMirrorExhausted, stage, "没有可用的包索引源", map[string]any{}, errors.New("no package sources"))
	}
	return sources, false, nil
}

func (s *CandidateService) removeTree(ctx context.Context, kind filesystem.DeleteKind, target, operationID, reason string) error {
	res, err := s.remover.RemoveTree(ctx, filesystem.DeleteRequest{Kind: kind, Target: target, OperationID: operationID, Reason: reason})
	if err != nil {
		return fmt.Errorf("%s: %w", reason, err)
	}
	if res.Partial {
		return fmt.Errorf("%s was partial", reason)
	}
	return nil
}

func writeSolveProject(projectDir string, input SolverInput, target resolvedTarget) error {
	coreDir := filepath.Join(projectDir, "core")
	if err := os.MkdirAll(coreDir, 0o700); err != nil {
		return err
	}
	requiresPython := fmt.Sprintf("==%d.%d.*", target.pyVer.Major, target.pyVer.Minor)

	deps := append([]string{coreDistributionName}, input.Requirements...)
	constraints := append([]string(nil), input.HostConstraints...)
	excludedNames := make([]string, 0, len(input.ExcludedVersions))
	for pkg := range input.ExcludedVersions {
		excludedNames = append(excludedNames, pkg)
	}
	sort.Strings(excludedNames)
	for _, pkg := range excludedNames {
		versions := append([]string(nil), input.ExcludedVersions[pkg]...)
		sort.Strings(versions)
		clauses := make([]string, 0, len(versions))
		for _, ver := range versions {
			clauses = append(clauses, "!="+strings.TrimSpace(ver))
		}
		if len(clauses) > 0 {
			constraints = append(constraints, normalizePackageName(pkg)+strings.Join(clauses, ","))
		}
	}

	var root strings.Builder
	fmt.Fprintf(&root, "[project]\nname = \"auto-mas\"\nversion = %s\nrequires-python = %s\n", strconv.Quote(strings.TrimSpace(input.Target.SDKVersion)), strconv.Quote(requiresPython))
	writeTOMLStringArray(&root, "dependencies", deps)
	root.WriteString("\n[tool.uv]\npackage = false\n")
	if len(constraints) > 0 {
		writeTOMLStringArray(&root, "constraint-dependencies", constraints)
	}
	root.WriteString("\n[tool.uv.workspace]\nmembers = [\"core\"]\n\n[tool.uv.sources]\nauto-mas-core = { workspace = true }\n")
	if err := os.WriteFile(filepath.Join(projectDir, "pyproject.toml"), []byte(root.String()), 0o600); err != nil {
		return err
	}

	var core strings.Builder
	fmt.Fprintf(&core, "[project]\nname = \"auto-mas-core\"\nversion = %s\nrequires-python = %s\n", strconv.Quote(strings.TrimSpace(input.Target.SDKVersion)), strconv.Quote(requiresPython))
	writeTOMLStringArray(&core, "dependencies", input.HostDependencies)
	core.WriteString("\n[tool.uv]\npackage = false\n")
	return os.WriteFile(filepath.Join(coreDir, "pyproject.toml"), []byte(core.String()), 0o600)
}

func writeTOMLStringArray(builder *strings.Builder, key string, items []string) {
	builder.WriteString(key + " = [\n")
	for _, item := range items {
		if trimmed := strings.TrimSpace(item); trimmed != "" {
			builder.WriteString("  " + strconv.Quote(trimmed) + ",\n")
		}
	}
	builder.WriteString("]\n")
}

func writeJSONFile(targetPath string, value any) error {
	payload, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomicFile(targetPath, append(payload, '\n'))
}

func writeAtomicFile(targetPath string, content []byte) error {
	if err := os.MkdirAll(filepath.Dir(targetPath), 0o700); err != nil {
		return err
	}
	tempFile, err := os.CreateTemp(filepath.Dir(targetPath), ".tmp-*")
	if err != nil {
		return err
	}
	tempPath := tempFile.Name()
	cleaned := false
	defer func() {
		if !cleaned {
			_ = os.Remove(tempPath)
		}
	}()
	if _, err := tempFile.Write(content); err != nil {
		_ = tempFile.Close()
		return err
	}
	if err := errors.Join(tempFile.Sync(), tempFile.Close()); err != nil {
		return err
	}
	// POSIX rename(2) 与 Windows Go os.Rename（MOVEFILE_REPLACE_EXISTING）均为失败保留原文件的原子替换。
	if err := os.Rename(tempPath, targetPath); err != nil {
		return err
	}
	cleaned = true
	return nil
}

func relativeToAppRoot(layout *config.Layout, fullPath string) string {
	rel, err := filepath.Rel(layout.AppRoot(), fullPath)
	if err != nil {
		return fullPath
	}
	return filepath.ToSlash(rel)
}

func normalizedRelativeOrEmpty(layout *config.Layout, raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	resolved, _ := resolveManagedPath(layout, raw)
	return relativeToAppRoot(layout, resolved)
}

func allowedSourcesForLock(selectedSource SolverSource, offline bool) []SolverSource {
	if offline || selectedSource.SimpleURL == "" {
		return nil
	}
	return []SolverSource{selectedSource}
}
