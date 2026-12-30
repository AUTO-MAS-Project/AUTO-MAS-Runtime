package uv

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/filesystem"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/mirror"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/relay"
)

// 单个索引可能触发多次 HTTP 请求，整次 uv lock 也需要独立上限。
const solveSourceTimeout = 90 * time.Second

// CandidateService 承接受管 uv 按源隔离联合求解、独立候选准备与只读核验（T15.2 / #2442）。
// 仅读写 T01 冻结产物路径，绝不写 active.json 或修改现役 venv/repo。
type CandidateService struct {
	preparePython func(context.Context, PythonRequest) (PythonResult, error)
	syncFrozen    func(context.Context, DependenciesRequest) (DependenciesResult, error)
	layout        *config.Layout
	runner        Runner
	remover       TreeRemover
	plan          mirror.PlanFunc
	clock         func() time.Time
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
	Progress     func(relay.Progress) error
	RelayLog     func(level, message string, fields map[string]any)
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
	Progress     func(relay.Progress) error
	RelayLog     func(level, message string, fields map[string]any)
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
	// 启动预检只持有目标提交和宿主元数据。允许规范候选路径尚未创建，
	// 已暂存的源码照常核验；prepare 与 verify 始终要求实际提交和 SDK 匹配。
	if staged := input.StagedSourceDir; staged != "" {
		expected, err := s.layout.CandidateRepoDir(request.OperationID)
		if err != nil {
			return CandidateSolveResult{}, err
		}
		_, stageErr := os.Lstat(expected)
		if staged != relativeToAppRoot(s.layout, expected) || !errors.Is(stageErr, os.ErrNotExist) {
			if err := VerifyStagedSource(s.layout, staged, input.Target.TargetSourceCommit, input.Target.SDKVersion); err != nil {
				return CandidateSolveResult{}, newError(protocol.CodeCandidateVerifyFailed, protocol.StageCandidateSolve, "暂存源码提交或 SDK 与目标不一致", map[string]any{"operationId": request.OperationID}, err)
			}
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
	saveEvidence := func(writeCtx context.Context, outcome, srcKey, srcURL, lockSHA string) error {
		return s.writeJSONFile(writeCtx, evidencePath, SolveEvidence{
			SchemaVersion:     candidateSchemaVersion,
			OperationID:       request.OperationID,
			GeneratedAt:       s.clock().UTC().Format(time.RFC3339),
			UVVersion:         FixedVersion,
			Outcome:           outcome,
			SolverInputDigest: inputDigest,
			SelectedSource:    srcKey,
			SelectedIndexURL:  srcURL,
			LockSHA256:        lockSHA,
			SourceAttempts:    attempts,
		})
	}
	saveEvidenceOnCancel := func() {
		writeCtx, cancel := stagingCleanupContext(ctx)
		defer cancel()
		_ = saveEvidence(writeCtx, "query_incomplete", "", "", "")
	}
	outcome := "query_incomplete"
	history := s.packageHistory(request.MirrorPolicy)
	missing := 0
	for index, source := range sources {
		if err := ctx.Err(); err != nil {
			saveEvidenceOnCancel()
			return CandidateSolveResult{}, err
		}
		if request.Attempt != nil {
			if err := request.Attempt(ctx, source, index+1, len(sources)); err != nil {
				return CandidateSolveResult{}, err
			}
		}

		// 项目与 venv 按次清理，缓存按索引地址隔离，不能用不可信的源名称拼接目录。
		attemptDir := filepath.Join(stagingRoot, fmt.Sprintf("attempt-%02d", index+1))
		attemptProjectDir := filepath.Join(attemptDir, "project")
		attemptCacheDir := s.layout.SolveCacheDir(strings.TrimRight(source.SimpleURL, "/"))
		if err := writeSolveProject(attemptProjectDir, input, target); err != nil {
			return CandidateSolveResult{}, newError(protocol.CodeStateWriteFailed, protocol.StageCandidateSolve, "无法构造候选求解项目", map[string]any{"operationId": request.OperationID}, err)
		}
		// 只在首个尝试前准备精确解释器。候选项目不依赖尚未下载的源码。
		if index == 0 && s.preparePython != nil {
			if _, err := s.preparePython(ctx, PythonRequest{
				ProjectDir: attemptProjectDir, ProjectEnvDir: filepath.Join(attemptDir, "venv"),
				Commit: input.Target.TargetSourceCommit, MirrorPolicy: request.MirrorPolicy,
				Line: request.Line, Progress: request.Progress, RelayLog: request.RelayLog,
			}); err != nil {
				return CandidateSolveResult{}, candidatePythonError(err, request.OperationID, protocol.StageCandidateSolve)
			}
		}
		cache, err := filesystem.EnsureManagedDirectory(ctx, s.layout, attemptCacheDir)
		if err == nil {
			err = cache.Close()
		}
		if err != nil {
			return CandidateSolveResult{}, newError(protocol.CodeStateWriteFailed, protocol.StageCandidateSolve, "无法创建候选求解缓存目录", map[string]any{"operationId": request.OperationID}, err)
		}

		args := []string{"lock", "--project", attemptProjectDir, "--python", input.Target.PythonVersion, "--no-python-downloads"}
		// 只把受维护插件的预发布版纳入最高兼容版本比较，宿主和传递依赖仍用 uv 默认策略。
		for _, pkg := range input.SDKPinnedPackages {
			args = append(args, "--prerelease-package", normalizePackageName(pkg)+"=allow")
		}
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
		startedAt := s.clock()
		uvRes, runErr := s.runSourceLock(ctx, source, offline, args, runOpts)
		dur := uvRes.Duration
		if dur <= 0 {
			dur = s.clock().Sub(startedAt)
		}
		attempt := SourceAttempt{
			Tool: "uv", Source: source.Key, IndexURL: source.SimpleURL,
			ExitCode: uvRes.ExitCode, DurationMS: dur.Milliseconds(), QueryIncomplete: true,
			Stdout: truncateEvidenceText(uvRes.Stdout), Stderr: truncateEvidenceText(uvRes.Stderr),
		}
		// 父操作取消必须立即收口。单源预算耗尽只说明该源未查清，仍应查询其余源。
		if err := ctx.Err(); err != nil {
			runErr = err
		} else if !offline && errors.Is(runErr, context.DeadlineExceeded) {
			attempt.Status, attempt.Detail = "network_error", "uv lock source deadline exceeded"
			attempts = append(attempts, attempt)
			history.RecordFailure(ctx, source.Key, source.SimpleURL, "timeout")
			continue
		}
		if errors.Is(runErr, context.Canceled) || errors.Is(runErr, context.DeadlineExceeded) {
			attempt.Status = "cancelled"
			attempts = append(attempts, attempt)
			saveEvidenceOnCancel()
			return CandidateSolveResult{}, runErr
		}

		if runErr == nil && uvRes.ExitCode == 0 {
			lockBytes, readErr := readManagedRegularFile(filepath.Join(attemptProjectDir, "uv.lock"), maxUVLockFileBytes)
			if readErr != nil {
				attempt.Status, attempt.Detail = "artifact_read_failed", readErr.Error()
				attempts = append(attempts, attempt)
				continue
			}
			var allowedSources []SolverSource
			if !offline && source.SimpleURL != "" {
				allowedSources = []SolverSource{source}
			}
			lockedWheels, verifyErr := verifyLockForInput(lockBytes, input, target, allowedSources, protocol.StageCandidateSolve)
			if verifyErr != nil {
				attempt.Status, attempt.Detail = "lock_rejected", verifyErr.Error()
				attempts = append(attempts, attempt)
				continue
			}
			if err := filesystem.WriteManagedFile(ctx, s.layout, lockPath, lockBytes); err != nil {
				return CandidateSolveResult{}, newError(protocol.CodeStateWriteFailed, protocol.StageCandidateSolve, "写入原生锁文件失败", map[string]any{"operationId": request.OperationID}, err)
			}
			lockSHA := sha256Hex(lockBytes)
			lockSize := int64(len(lockBytes))
			attempt.Status, attempt.QueryIncomplete = "succeeded", false
			attempts = append(attempts, attempt)
			lockRel := relativeToAppRoot(s.layout, lockPath)
			evidenceRel := relativeToAppRoot(s.layout, evidencePath)
			if err := saveEvidence(ctx, "solved", source.Key, source.SimpleURL, lockSHA); err != nil {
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

		attempt.HTTPStatus = solveHTTPStatus(uvRes)
		var cooldown string
		attempt.Status, attempt.Detail, cooldown = classifyUVSolveFailure(uvRes, runErr, offline, attempt.HTTPStatus)
		if !offline && cooldown != "" {
			history.RecordFailure(ctx, source.Key, source.SimpleURL, cooldown)
		}
		// 缺版本可能只是同步延迟。暂不把这份输出交给宿主生成冲突或级联移除建议。
		if attempt.Status == "unsolvable" {
			attempt.QueryIncomplete = indexDependentConflict(uvRes)
			if attempt.QueryIncomplete {
				missing++
			}
		}
		attempts = append(attempts, attempt)
		if attempt.Status == "tool_error" {
			break
		}
		if !attempt.QueryIncomplete {
			outcome = "unsolvable"
			break
		}
	}

	// 只有每个源都基于可见版本给出无解时才采纳首个诊断，网络失败不能证明冲突。
	if missing > 0 && missing == len(sources) {
		attempts[0].QueryIncomplete = false
		outcome = "unsolvable"
	}
	if err := saveEvidence(ctx, outcome, "", "", ""); err != nil {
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
		return CandidateSolveResult{}, newError(protocol.CodeDependencyUnsolvable, protocol.StageCandidateSolve, "当前插件及依赖的版本要求无法同时满足", details, errors.New("no valid lock and at least one complete dependency conflict"))
	}
	if offline {
		return CandidateSolveResult{}, newError(protocol.CodeNetworkUnavailable, protocol.StageCandidateSolve, "离线缓存不足，无法完成联合求解", details, errors.New("offline solve incomplete"))
	}
	return CandidateSolveResult{}, newError(protocol.CodeUVMetadataReadFailed, protocol.StageCandidateSolve, "未能取得可用的依赖检查结果", details, errors.New("no source completed resolution"))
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
	plan, _, err := s.loadCandidateArtifacts(request.OperationID, protocol.StageCandidatePrepare, request.MirrorPolicy.Offline(), true, false)
	if err != nil {
		return CandidatePrepareResult{}, err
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
	if err := writeSolveProject(prepareProjectDir, plan.input, plan.target); err != nil {
		return CandidatePrepareResult{}, newError(protocol.CodeDependencySyncFailed, protocol.StageCandidatePrepare, "无法构造候选同步项目", map[string]any{"operationId": request.OperationID}, err)
	}
	// prepare 可跨进程接管，在清理缓存或 Python 升版后也必须走受管安装链。
	if s.preparePython != nil {
		if _, err := s.preparePython(ctx, PythonRequest{
			fromSolvedLock: true, ProjectDir: prepareProjectDir, ProjectEnvDir: candidateVenvDir,
			Commit: plan.input.Target.TargetSourceCommit, MirrorPolicy: request.MirrorPolicy,
			Line: request.Line, Progress: request.Progress, RelayLog: request.RelayLog,
		}); err != nil {
			return CandidatePrepareResult{}, candidatePythonError(err, request.OperationID, protocol.StageCandidatePrepare)
		}
	}
	lockBytes, managed := managedLockCopy(plan.lockBytes, plan.selectedSource.SimpleURL)
	if s.syncFrozen == nil || request.MirrorPolicy.Offline() {
		lockBytes = plan.lockBytes
	}
	if err := os.WriteFile(filepath.Join(prepareProjectDir, "uv.lock"), lockBytes, 0o600); err != nil {
		return CandidatePrepareResult{}, newError(protocol.CodeDependencySyncFailed, protocol.StageCandidatePrepare, "无法复制原生锁至暂存目录", map[string]any{"operationId": request.OperationID}, err)
	}
	if err := os.MkdirAll(filepath.Dir(candidateVenvDir), 0o700); err != nil {
		return CandidatePrepareResult{}, err
	}

	// 仅受管索引接入镜像中继。用户指定的第三方源不得被替换。
	relayed := s.syncFrozen != nil && managed && !request.MirrorPolicy.Offline()
	syncRequest := DependenciesRequest{
		ProjectDir: prepareProjectDir, ProjectEnvDir: candidateVenvDir, OperationID: request.OperationID,
		PythonVersion: plan.input.Target.PythonVersion, Commit: plan.input.Target.TargetSourceCommit,
		MirrorPolicy: request.MirrorPolicy, Line: request.Line, frozen: true, callerVerifies: true,
		Progress: request.Progress, RelayLog: request.RelayLog,
	}
	if relayed {
		if _, err := s.syncFrozen(ctx, syncRequest); err != nil {
			return CandidatePrepareResult{}, candidateSyncError(err, request.OperationID, plan.selectedSource.Key)
		}
	} else {
		args := []string{"sync", "--project", prepareProjectDir, "--python", plan.input.Target.PythonVersion, "--frozen", "--no-default-groups", "--no-install-workspace", "--no-python-downloads"}
		runOpts := RunOptions{
			Stage:            protocol.StageCandidatePrepare,
			ProjectDir:       prepareProjectDir,
			ProjectEnvDir:    candidateVenvDir,
			PythonInstallDir: s.layout.PythonDir(),
			CacheDir:         s.layout.UVCacheDir(),
			PythonVersion:    plan.input.Target.PythonVersion,
			Commit:           plan.input.Target.TargetSourceCommit,
			Line:             request.Line,
		}
		if request.MirrorPolicy.Offline() {
			runOpts = withOfflineUV(runOpts)
		} else if plan.selectedSource.SimpleURL != "" {
			args = append(args, "--default-index", plan.selectedSource.SimpleURL)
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
			failure := newError(code, protocol.StageCandidatePrepare, msg, mergeDetails(uvFailureDetails(uvRes, "candidate_prepare_nonzero"), map[string]any{"operationId": request.OperationID, "source": plan.selectedSource.Key}), nonNilRunError(runErr))
			failure.diagnostics = executionDiagnostics(uvRes, runErr, "candidate_prepare")
			return CandidatePrepareResult{}, failure
		}

	}
	candidateDigest, distCount, mismatches, err := s.verifyPreparedVenv(ctx, candidateVenvDir, plan, "", request.Line, nil)
	if err != nil {
		return CandidatePrepareResult{}, err
	}
	if len(mismatches) > 0 && relayed {
		// 核验不过时才再找一遍是哪些包的文件坏了：写坏的 uv 缓存重新下载即可恢复，其它原因照旧失败。
		damaged, details, err := damagedDistributions(ctx, syncRequest, nil)
		if err != nil {
			return CandidatePrepareResult{}, err
		}
		if len(damaged) > 0 {
			logDamagedFiles(syncRequest, "installed packages differ from RECORD", details)
			// 候选环境从头重建：坏包的 RECORD 也可能写坏，uv 没法按它清理旧文件。
			if err := s.removeTree(ctx, filesystem.DeleteCandidateVenv, candidateVenvDir, request.OperationID, "remove damaged candidate venv"); err != nil {
				return CandidatePrepareResult{}, err
			}
			syncRequest.reinstall = distributionNames(damaged)
			if _, err := s.syncFrozen(ctx, syncRequest); err != nil {
				return CandidatePrepareResult{}, candidateSyncError(err, request.OperationID, plan.selectedSource.Key)
			}
			candidateDigest, distCount, mismatches, err = s.verifyPreparedVenv(ctx, candidateVenvDir, plan, "", request.Line, nil)
			if err != nil {
				return CandidatePrepareResult{}, err
			}
		}
	}
	if len(mismatches) > 0 {
		return CandidatePrepareResult{}, newError(protocol.CodeCandidateVerifyFailed, protocol.StageCandidateVerify, "候选环境核验失败，已保留当前可用环境", map[string]any{"operationId": request.OperationID, "lockSha256": plan.lockSHA, "mismatchReasons": mismatches}, errors.New(strings.Join(mismatches, "; ")))
	}

	if err := os.WriteFile(filepath.Join(candidateVenvDir, ManagedPluginsMarker), nil, 0o600); err != nil {
		return CandidatePrepareResult{}, err
	}
	succeeded = true
	return CandidatePrepareResult{
		OperationID:        request.OperationID,
		VenvDir:            relativeToAppRoot(s.layout, candidateVenvDir),
		StagedSourceDir:    normalizedRelativeOrEmpty(s.layout, plan.input.StagedSourceDir),
		LockSHA256:         plan.lockSHA,
		LockSizeBytes:      int64(len(plan.lockBytes)),
		SelectedSource:     plan.selectedSource.Key,
		SelectedIndexURL:   plan.selectedSource.SimpleURL,
		CandidateDigest:    candidateDigest,
		VerifiedAt:         s.clock().UTC().Format(time.RFC3339),
		Wheels:             plan.lockedWheels,
		InstalledDistCount: distCount,
	}, nil
}

// 仅识别 uv 的索引提示和 HTTP 错误行，避免把版本号、包名或 URL 中的数字当作响应码。
var solveHTTPPattern = regexp.MustCompile(`(?im)(?:an index \([^\r\n]*?\) returned (?:a |an )?|http status (?:client |server )?error \()([45][0-9]{2})\b`)

// 忽略最终无解报告之前的重试信息，保留报告后附带的索引故障提示。
func solveDiagnostic(result UVResult) string {
	text := strings.ToLower(result.Stderr + "\n" + result.Stdout)
	if i := strings.LastIndex(text, "no solution found"); i >= 0 {
		return text[i:]
	}
	return text
}

func solveHTTPStatus(result UVResult) int {
	matches := solveHTTPPattern.FindAllStringSubmatch(solveDiagnostic(result), -1)
	if len(matches) == 0 {
		return 0
	}
	status, _ := strconv.Atoi(matches[len(matches)-1][1])
	return status
}

// classifyUVSolveFailure 执行增补 3 C25 第 4 条的退出码单向语义：
// 只有明确的无解诊断才进入冲突判断。冷却类别与证据一起产生，调用方不解析诊断文案。
func classifyUVSolveFailure(result UVResult, runErr error, offline bool, httpStatus int) (status, detail, cooldown string) {
	if httpStatus != 0 {
		return "artifact_read_failed", fmt.Sprintf("uv index or artifact HTTP %d", httpStatus), mirror.PackageHTTPFailure(httpStatus)
	}
	combined := solveDiagnostic(result)
	// 使用具体网络错误短语而非裸词 "timeout"/"tls"/"certificate"，避免将涉及 async-timeout、tlslite 等包名的无解冲突误判为网络故障。
	for _, sig := range []string{"timed out", "connect timeout", "read timeout"} {
		if strings.Contains(combined, sig) {
			return "network_error", "uv network error: " + sig, "timeout"
		}
	}
	for _, sig := range []string{"dns error", "no such host", "connection refused", "connection reset", "error sending request", "tls error", "tls handshake", "invalid certificate", "certificate verify failed", "unknown issuer", "network is unreachable", "failed to connect"} {
		if strings.Contains(combined, sig) {
			return "network_error", "uv network error: " + sig, "connection"
		}
	}
	for _, sig := range []string{"failed to fetch", "failed to download", "failed to read", "failed to parse", "http status", "invalid metadata", "checksum mismatch", "hash mismatch", "unexpected eof", "broken pipe", "i/o error", "offline mode"} {
		if strings.Contains(combined, sig) {
			return "artifact_read_failed", "uv metadata/artifact read failed: " + sig, ""
		}
	}
	if result.ExitCode != 1 {
		if runErr != nil {
			return "tool_error", runErr.Error(), ""
		}
		return "tool_error", fmt.Sprintf("uv exited with code %d", result.ExitCode), ""
	}
	if offline {
		return "artifact_read_failed", "offline solve missing cached metadata", ""
	}
	if strings.Contains(combined, "no solution found") || (strings.Contains(combined, "because ") && strings.Contains(combined, "unsatisfiable")) {
		return "unsolvable", "uv proved requirements unsatisfiable", ""
	}
	return "artifact_read_failed", "uv exit 1 without deterministic unsatisfiable proof", ""
}

// uv 0.12.3 的单区间提示可跨行，包名后的环境标记还可能包含空格。
var onlyAvailable = regexp.MustCompile(`(?i)\bonly [^ {}]+(\{[^{}]*\}[^ ]*)? is available\b`)

// “all versions of … depend on …” 仅描述当前索引可见的版本，不能证明其他源也无解。
func indexDependentConflict(result UVResult) bool {
	diagnostic := strings.Join(strings.Fields(strings.ToLower(result.Stderr+"\n"+result.Stdout)), " ")
	for _, hint := range []string{"not found", "no version", "no matching distribution", "only the following versions", "only versions", "all versions of ", "no wheels"} {
		if strings.Contains(diagnostic, hint) {
			return true
		}
	}
	return onlyAvailable.MatchString(diagnostic) ||
		(strings.Contains(diagnostic, "all of:") && strings.Contains(diagnostic, "depend on one of:"))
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

// runSourceLock 把计时范围限制在当前源的在线求解，结束时即释放计时器。
func (s *CandidateService) runSourceLock(ctx context.Context, source SolverSource, offline bool, args []string, opts RunOptions) (UVResult, error) {
	if offline {
		return s.runner.Run(ctx, args, withOfflineUV(opts))
	}
	if index := strings.TrimSpace(source.SimpleURL); index != "" {
		args = append(args, "--default-index", index)
	}
	opts = cloneRunOptions(opts)
	opts.Environment[uvHTTPTimeoutEnv] = solveUVHTTPTimeoutSeconds
	sourceCtx, cancel := context.WithTimeout(ctx, solveSourceTimeout)
	defer cancel()
	result, err := s.runner.Run(sourceCtx, args, opts)
	if ctx.Err() != nil {
		return result, ctx.Err()
	}
	if (err != nil || result.ExitCode != 0) && sourceCtx.Err() != nil {
		return result, sourceCtx.Err()
	}
	return result, err
}

func (s *CandidateService) packageHistory(policy mirror.Policy) mirror.PackageHistory {
	return mirror.PackageHistory{Layout: s.layout, Policy: policy, Clock: s.clock}
}

func (s *CandidateService) resolveSources(ctx context.Context, input SolverInput, policy mirror.Policy, stage protocol.Stage) ([]SolverSource, bool, error) {
	if policy.Offline() {
		if len(input.Sources) > 0 {
			return []SolverSource{input.Sources[0]}, true, nil
		}
		return []SolverSource{{Key: "offline"}}, true, nil
	}
	if len(input.Sources) > 0 {
		sources, err := explicitSolverSources(input.Sources, policy)
		if errors.Is(err, mirror.ErrPolicyRejected) {
			return nil, false, newError(protocol.CodeInvalidArgument, stage, "显式索引列表与镜像源策略冲突", map[string]any{"sourceKind": mirror.KindPackageIndex.String()}, err)
		}
		return sources, false, err
	}
	plan, err := s.plan(ctx, policy.OrDefault(), mirror.KindPackageIndex)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, false, err
		}
		if errors.Is(err, mirror.ErrPolicyRejected) {
			return nil, false, newError(protocol.CodeInvalidArgument, stage, "镜像源选择无效", map[string]any{"sourceKind": mirror.KindPackageIndex.String()}, err)
		}
		return nil, false, fmt.Errorf("build package index plan: %w", err)
	}
	plan = s.packageHistory(policy).OrderMetadata(ctx, plan)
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

// 显式列表只做策略过滤和首选置顶，不补入目录源，也不修改参与输入摘要的原切片。
func explicitSolverSources(input []SolverSource, policy mirror.Policy) ([]SolverSource, error) {
	_, pinned := policy.Preferred(mirror.KindPackageIndex)
	if !policy.MirrorOnly() && !pinned {
		return append([]SolverSource(nil), input...), nil
	}
	catalog, err := mirror.DefaultCatalog()
	if err != nil {
		return nil, err
	}
	base, err := mirror.BuildPlan(catalog, policy, mirror.KindPackageIndex)
	if err != nil {
		return nil, err
	}
	sources := append([]SolverSource(nil), input...)
	if policy.MirrorOnly() {
		for _, src := range catalog.Sources(mirror.KindPackageIndex) {
			if !src.Official() {
				continue
			}
			official, err := url.Parse(src.BaseURL())
			if err != nil {
				return nil, err
			}
			kept := sources[:0]
			for _, candidate := range sources {
				index, err := url.Parse(strings.TrimSpace(candidate.SimpleURL))
				if err != nil {
					return nil, err
				}
				if candidate.Key != src.Key() && !strings.EqualFold(strings.TrimSuffix(index.Hostname(), "."), official.Hostname()) {
					kept = append(kept, candidate)
				}
			}
			sources = kept
		}
	}
	if len(sources) == 0 {
		return nil, mirror.ErrPolicyRejected
	}
	if pinned {
		// BuildPlan 已验证并置顶指定源。显式列表可能使用别名，不能仅凭同名 key 信任自定义地址。
		want := normalizeIndexBase(base.Sources()[0].BaseURL())
		for i, candidate := range sources {
			if normalizeIndexBase(candidate.SimpleURL) == want {
				copy(sources[1:i+1], sources[:i])
				sources[0] = candidate
				return sources, nil
			}
		}
		return nil, mirror.ErrPolicyRejected
	}
	return sources, nil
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
	if err := os.WriteFile(filepath.Join(projectDir, ".python-version"), []byte(target.pyVer.String()+"\n"), 0600); err != nil {
		return err
	}
	requiresPython := fmt.Sprintf("==%d.%d.*", target.pyVer.Major, target.pyVer.Minor)

	deps := append([]string{coreDistributionName}, input.Requirements...)
	constraints := append([]string(nil), input.HostConstraints...)
	// 仅作约束，不新增根依赖。禁止传递依赖把已选移除或缺失的插件重新拉进目标锁。
	for _, pkg := range input.ExcludedPackages {
		constraints = append(constraints, pkg+"<0,>=0")
	}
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
	// uv lock 默认会同时求解其他平台。与读取原生锁使用同一份目标平台标记，
	// 不让其他系统或架构缺少的依赖阻断当前候选。
	markers := targetMarkerEnvironment(target.pyVer, target.goos, target.goarch).values
	writeTOMLStringArray(&root, "environments", []string{
		fmt.Sprintf("sys_platform == '%s' and platform_machine == '%s'", markers["sys_platform"], markers["platform_machine"]),
	})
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

func (s *CandidateService) writeJSONFile(ctx context.Context, targetPath string, value any) error {
	payload, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	return filesystem.WriteManagedFile(ctx, s.layout, targetPath, append(payload, '\n'))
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

// 解释器准备通过 M14 的原有镜像和中继。外层仍然上报候选编号及失败的命令阶段。
func candidatePythonError(err error, id string, stage protocol.Stage) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var failure *Error
	if errors.As(err, &failure) {
		return newError(failure.Code(), stage, "受管 Python 准备失败", mergeDetails(failure.Details(), map[string]any{"operationId": id, "pythonStage": string(failure.Stage())}), err)
	}
	return newError(protocol.CodeUVExecFailed, stage, "受管 Python 准备失败", map[string]any{"operationId": id}, err)
}

// candidateSyncError 复用依赖同步的错误码和中继诊断，对外仍归属当前候选；取消原样返回。
func candidateSyncError(err error, operationID, source string) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	details := map[string]any{"operationId": operationID, "source": source}
	var failure *Error
	if errors.As(err, &failure) {
		candidate := *failure
		candidate.stage = protocol.StageCandidatePrepare
		candidate.details = mergeDetails(failure.details, details)
		candidate.cause = err
		return &candidate
	}
	code := protocolErrorCode(err)
	if code == "" {
		code = protocol.CodeDependencySyncFailed
	}
	return newError(code, protocol.StageCandidatePrepare, "独立候选环境安装失败，已保留当前可用环境", details, err)
}
