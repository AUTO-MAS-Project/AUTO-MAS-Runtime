package uv

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/BurntSushi/toml"
	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol"
)

// CandidateVerifyRequest 描述一次独立候选只读重验请求。
// VenvDir 为空时默认核验 CandidateVenvDir(OperationID)；非空时允许 T08 在换入后二次接管时
// 指定受管现役 VenvDir，复用同一套只读校验与 candidateDigest。
type CandidateVerifyRequest struct {
	IncludeEnvironmentDigest bool
	LockOnly                 bool
	OperationID              string
	VenvDir                  string
	ExpectedDigest           string
	Offline                  bool
	SourceActivated          bool
	Line                     LineFunc
}

// CandidateVerifyResult 保存独立候选核验通过后的稳定摘要。
type CandidateVerifyResult struct {
	EnvironmentDigest  string
	OperationID        string
	Verified           bool
	LockSHA256         string
	CandidateDigest    string
	SelectedSource     string
	SelectedIndexURL   string
	Platform           string
	PythonVersion      string
	SDKVersion         string
	TargetSourceCommit string
	StagedSourceDir    string
	Wheels             []LockedWheelRecord
	InstalledDistCount int
}

// Verify 直接对着磁盘真实产物（solver-input.json、evidence.json、native.uv.lock、候选 venv 与可选暂存源码）
// 执行只读全量重验，不依赖额外自造侧车文件；任何字节篡改、输入变更、换源、换提交、换平台、换 SDK 或换基线均立即拒绝。
func (s *CandidateService) Verify(
	ctx context.Context,
	request CandidateVerifyRequest,
) (CandidateVerifyResult, error) {
	if err := s.validateOp(ctx, request.OperationID, protocol.StageCandidateVerify); err != nil {
		return CandidateVerifyResult{}, err
	}
	venvDir, err := resolveVerifyVenvDir(s.layout, request.OperationID, request.VenvDir)
	if err != nil {
		return CandidateVerifyResult{}, newError(protocol.CodeInvalidArgument, protocol.StageCandidateVerify, "待核验的虚拟环境路径无效或超出受管范围", map[string]any{"operationId": request.OperationID, "field": "venvDir"}, err)
	}
	plan, mismatches, err := s.loadCandidateArtifacts(request.OperationID, protocol.StageCandidateVerify, request.Offline, request.LockOnly, request.SourceActivated)
	if err != nil {
		return CandidateVerifyResult{}, err
	}
	if request.LockOnly {
		return CandidateVerifyResult{OperationID: request.OperationID, LockSHA256: plan.lockSHA, Wheels: plan.lockedWheels}, nil
	}
	var baselineRecords string
	var baselineOut *string
	if request.IncludeEnvironmentDigest {
		baselineOut = &baselineRecords
	}
	candidateDigest, distCount, venvMismatches, err := s.verifyPreparedVenv(ctx, venvDir, plan, request.ExpectedDigest, request.Line, baselineOut)
	if err != nil {
		return CandidateVerifyResult{}, err
	}
	mismatches = append(mismatches, venvMismatches...)
	if len(mismatches) > 0 {
		return CandidateVerifyResult{}, newError(
			protocol.CodeCandidateVerifyFailed,
			protocol.StageCandidateVerify,
			"候选环境核验未通过，需要重新求解或准备候选",
			map[string]any{"operationId": request.OperationID, "lockSha256": plan.lockSHA, "mismatchReasons": mismatches},
			errors.New(strings.Join(mismatches, "; ")),
		)
	}

	var environmentDigest string
	if baselineOut != nil {
		environmentDigest, err = environmentDigestWithRecords(ctx, s.layout, venvDir, nil, baselineRecords)
		if err != nil {
			return CandidateVerifyResult{}, err
		}
	}
	return CandidateVerifyResult{
		EnvironmentDigest:  environmentDigest,
		OperationID:        request.OperationID,
		Verified:           true,
		LockSHA256:         plan.lockSHA,
		CandidateDigest:    candidateDigest,
		SelectedSource:     plan.selectedSource.Key,
		SelectedIndexURL:   plan.selectedSource.SimpleURL,
		Platform:           plan.input.Target.Platform,
		PythonVersion:      plan.input.Target.PythonVersion,
		SDKVersion:         plan.input.Target.SDKVersion,
		TargetSourceCommit: plan.input.Target.TargetSourceCommit,
		StagedSourceDir:    normalizedRelativeOrEmpty(s.layout, plan.input.StagedSourceDir),
		Wheels:             plan.lockedWheels,
		InstalledDistCount: distCount,
	}, nil
}

type validatedCandidatePlan struct {
	input          SolverInput
	target         resolvedTarget
	lockBytes      []byte
	lockSHA        string
	selectedSource SolverSource
	lockedWheels   []LockedWheelRecord
}

// loadCandidateArtifacts 供 Prepare 与 Verify 共用：读取并核验 solver-input.json、native.uv.lock、
// evidence.json、原生锁依赖与可选暂存源码；failFast=true 时遇错立即返回对应阶段错误码。
func (s *CandidateService) loadCandidateArtifacts(
	operationID string,
	stage protocol.Stage,
	offline bool,
	failFast bool,
	sourceActivated bool,
) (validatedCandidatePlan, []string, error) {
	input, target, err := s.loadSolverInput(operationID, stage)
	if err != nil {
		return validatedCandidatePlan{}, nil, err
	}
	lockPath, err := s.layout.OperationNativeLockFile(operationID)
	if err != nil {
		return validatedCandidatePlan{}, nil, err
	}
	lockBytes, err := readManagedRegularFile(lockPath, maxUVLockFileBytes)
	if err != nil {
		code := protocol.CodeCandidateVerifyFailed
		if failFast {
			code = protocol.CodeLockfileMissing
		}
		return validatedCandidatePlan{}, nil, newError(code, stage, "原生锁文件缺失或不可读取", map[string]any{"operationId": operationID, "mismatchReasons": []string{err.Error()}}, err)
	}
	lockSHA := sha256Hex(lockBytes)

	evidence, err := s.readEvidence(operationID)
	if err != nil {
		return validatedCandidatePlan{}, nil, newError(protocol.CodeCandidateVerifyFailed, stage, "求解尝试证据缺失或损坏，需要重新求解", map[string]any{"operationId": operationID, "mismatchReasons": []string{err.Error()}}, err)
	}
	selectedSource := SolverSource{Key: evidence.SelectedSource, SimpleURL: evidence.SelectedIndexURL}
	mismatches := validateEvidenceForInput(evidence, input, lockSHA, offline)
	if failFast && len(mismatches) > 0 {
		return validatedCandidatePlan{}, nil, newError(protocol.CodeCandidateVerifyFailed, stage, "求解输入、锁或基线已相对求解证据变化，需要重新求解", map[string]any{"operationId": operationID, "mismatchReasons": mismatches}, errors.New(strings.Join(mismatches, "; ")))
	}

	allowedSources := allowedSourcesForLock(selectedSource, offline)
	lockedWheels, lockErr := verifyLockForInput(lockBytes, input, target, allowedSources, stage)
	if lockErr != nil {
		if failFast {
			return validatedCandidatePlan{}, nil, newError(protocol.CodeCandidateVerifyFailed, stage, "原生锁前置校验未通过，拒绝准备候选", map[string]any{"operationId": operationID}, lockErr)
		}
		mismatches = append(mismatches, fmt.Sprintf("lock verification failed: %v", lockErr))
	}
	if input.StagedSourceDir != "" {
		sourceDir := input.StagedSourceDir
		if sourceActivated {
			// The manifest still identifies the original staging path after the rename.
			sourceDir = s.layout.RepoDir()
		}
		if err := VerifyStagedSource(s.layout, sourceDir, input.Target.TargetSourceCommit, input.Target.SDKVersion); err != nil {
			if failFast {
				return validatedCandidatePlan{}, nil, newError(protocol.CodeCandidateVerifyFailed, stage, "暂存源码提交或 SDK 与目标不一致，拒绝准备候选", map[string]any{"operationId": operationID}, err)
			}
			mismatches = append(mismatches, fmt.Sprintf("staged source verification failed: %v", err))
		}
	}

	return validatedCandidatePlan{
		input:          input,
		target:         target,
		lockBytes:      lockBytes,
		lockSHA:        lockSHA,
		selectedSource: selectedSource,
		lockedWheels:   lockedWheels,
	}, mismatches, nil
}

// verifyPreparedVenv 供 Prepare 与 Verify 共用：核验候选 venv 解释器、已安装包与 RECORD 完整性并计算候选摘要。
func (s *CandidateService) verifyPreparedVenv(
	ctx context.Context,
	venvDir string,
	plan validatedCandidatePlan,
	expectedDigest string,
	line LineFunc,
	baselineOut *string,
) (string, int, []string, error) {
	var mismatches []string
	probedEnv, err := s.verifyCandidateInterpreter(ctx, venvDir, plan.input.Target.PythonVersion, plan.target, line)
	if err != nil {
		if definition, ok := protocol.LookupErrorDefinition(protocolErrorCode(err)); errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || ok && definition.Retryable {
			return "", 0, nil, err
		}
		mismatches = append(mismatches, fmt.Sprintf("candidate interpreter check failed: %v", err))
	}
	markerEnv := strictTargetMarkerEnvironment(plan.target, probedEnv)
	recordDigest, distCount, installMismatches, err := verifyInstalledEnvironment(ctx, venvDir, plan.input, plan.target, markerEnv, plan.lockedWheels, false, baselineOut)
	if err != nil {
		return "", 0, nil, err
	}
	mismatches = append(mismatches, installMismatches...)
	candidateDigest := computeCandidateDigest(plan.input, plan.lockSHA, plan.selectedSource.Key, plan.selectedSource.SimpleURL, plan.lockedWheels, recordDigest)
	if expectedDigest != "" && candidateDigest != strings.TrimSpace(expectedDigest) {
		mismatches = append(mismatches, fmt.Sprintf("candidate digest %s mismatches expected %s", candidateDigest, expectedDigest))
	}
	return candidateDigest, distCount, mismatches, nil
}

// verifyLockForInput 核验原生 uv.lock 是否严格满足目标 Python、平台、SDK、源与撤包排除约束。
func verifyLockForInput(lockBytes []byte, input SolverInput, target resolvedTarget, allowedSources []SolverSource, stage protocol.Stage) ([]LockedWheelRecord, error) {
	if len(lockBytes) == 0 || len(lockBytes) > maxUVLockFileBytes {
		return nil, errors.New("lockfile is empty or exceeds size limit")
	}
	var doc lockDocument
	if _, err := toml.Decode(string(lockBytes), &doc); err != nil {
		return nil, fmt.Errorf("parse lockfile: %w", err)
	}
	pyVer, goos, goarch := target.pyVer, target.goos, target.goarch
	env := targetMarkerEnvironment(pyVer, goos, goarch)
	if len(doc.SupportedMarkers) > 0 {
		// 可以为其他平台求解，但必须在同步前拒绝不适用于本机的目标锁。
		if stage == protocol.StageCandidatePrepare && (goos != runtime.GOOS || goarch != runtime.GOARCH) {
			return nil, fmt.Errorf("target %s/%s does not match local %s/%s", goos, goarch, runtime.GOOS, runtime.GOARCH)
		}
		supported := false
		for _, marker := range doc.SupportedMarkers {
			matches, err := evaluateMarker(marker, env)
			if err != nil {
				return nil, fmt.Errorf("lockfile supported marker %q: %w", marker, err)
			}
			supported = supported || matches
		}
		if !supported {
			return nil, fmt.Errorf("lockfile does not support target %s/%s", goos, goarch)
		}
	}
	if strings.TrimSpace(doc.RequiresPython) != "" {
		if err := requirementMatches(pyVer, doc.RequiresPython); err != nil {
			return nil, fmt.Errorf("target python %s incompatible with lock requires-python %q: %w", pyVer, doc.RequiresPython, err)
		}
	}

	root, index, err := indexLockPackages(&doc)
	if err != nil {
		return nil, fmt.Errorf("lockfile %w", err)
	}

	walker := newLockWalker(index, env)
	walker.visit(root, "", root.Dependencies)
	if len(walker.missing) > 0 {
		return nil, fmt.Errorf("lockfile missing exact dependency %s", strings.Join(walker.missing, ", "))
	}

	reachedList := walker.reachedPackages()
	var corePkg *lockPackage
	for _, entry := range reachedList {
		if normalizePackageName(entry.Name) == coreDistributionName {
			corePkg = entry
			break
		}
	}
	if corePkg == nil || !samePEP440Version(corePkg.Version, input.Target.SDKVersion) {
		return nil, fmt.Errorf("lockfile %s version mismatches target sdk %q", coreDistributionName, input.Target.SDKVersion)
	}

	excluded := make(map[string]map[string]struct{}, len(input.ExcludedVersions))
	for pkg, vers := range input.ExcludedVersions {
		canon := normalizePackageName(pkg)
		if excluded[canon] == nil {
			excluded[canon] = make(map[string]struct{}, len(vers))
		}
		for _, v := range vers {
			excluded[canon][strings.TrimSpace(v)] = struct{}{}
		}
	}
	pinnedSDK := make(map[string]struct{}, len(input.SDKPinnedPackages))
	for _, pkg := range input.SDKPinnedPackages {
		if canon := normalizePackageName(pkg); canon != "" {
			pinnedSDK[canon] = struct{}{}
		}
	}
	allowedRegistries := make(map[string]struct{}, len(allowedSources))
	for _, src := range allowedSources {
		if base := normalizeIndexBase(src.SimpleURL); base != "" {
			allowedRegistries[base] = struct{}{}
		}
	}

	removed := make(map[string]bool, len(input.ExcludedPackages))
	for _, pkg := range input.ExcludedPackages {
		removed[normalizePackageName(pkg)] = true
	}
	reachedCanonical := make(map[string]struct{}, len(reachedList))
	wheels := make([]LockedWheelRecord, 0, len(reachedList))
	for _, entry := range reachedList {
		canon := normalizePackageName(entry.Name)
		if removed[canon] {
			return nil, fmt.Errorf("lockfile contains excluded package %s", canon)
		}
		reachedCanonical[canon] = struct{}{}
		if blocked, ok := excluded[canon]; ok {
			if _, hit := blocked[strings.TrimSpace(entry.Version)]; hit {
				return nil, fmt.Errorf("locked package %s==%s is excluded", entry.Name, entry.Version)
			}
		}
		if _, pinned := pinnedSDK[canon]; pinned {
			hasCoreDep := false
			for _, dep := range entry.Dependencies {
				if normalizePackageName(dep.Name) == coreDistributionName {
					hasCoreDep = true
					break
				}
			}
			if !hasCoreDep {
				return nil, fmt.Errorf("sdk-pinned package %s missing dependency on %s", entry.Name, coreDistributionName)
			}
		}
		registry, isRegistry := entry.Source["registry"]
		if !isRegistry {
			continue
		}
		if len(allowedRegistries) > 0 {
			if _, ok := allowedRegistries[normalizeIndexBase(registry)]; !ok {
				return nil, fmt.Errorf("package %s registry %q is not in allowed sources", entry.Name, registry)
			}
		}
		_, isPinnedPlugin := pinnedSDK[canon]
		wheel, err := selectLockedArtifactRecord(entry, pyVer, goos, goarch, registry, isPinnedPlugin)
		if err != nil {
			return nil, err
		}
		wheels = append(wheels, wheel)
	}
	for reqPkg := range pinnedSDK {
		if _, ok := reachedCanonical[reqPkg]; !ok {
			return nil, fmt.Errorf("sdk-pinned package %s missing from lockfile", reqPkg)
		}
	}
	return wheels, nil
}

// validateEvidenceForInput 统一核对 evidence.json 与本轮 solver-input.json 及 native.uv.lock 的一致性，
// 供 Prepare 与 Verify 共用，防止输入变更或证据漂移后沿用旧锁。
func validateEvidenceForInput(evidence SolveEvidence, input SolverInput, actualLockSHA string, offline bool) []string {
	var mismatches []string
	if evidence.Outcome != "solved" {
		mismatches = append(mismatches, fmt.Sprintf("evidence outcome %q is not solved", evidence.Outcome))
	}
	if evidence.LockSHA256 != actualLockSHA {
		mismatches = append(mismatches, fmt.Sprintf("native.uv.lock sha256 %s mismatches evidence %s", actualLockSHA, evidence.LockSHA256))
	}
	wantInputDigest := input.Digest()
	if evidence.SolverInputDigest == "" || evidence.SolverInputDigest != wantInputDigest {
		mismatches = append(mismatches, fmt.Sprintf("solver-input digest %s mismatches evidence %s", wantInputDigest, evidence.SolverInputDigest))
	}
	if !offline && len(input.Sources) > 0 && !sourceAllowedByInput(evidence.SelectedSource, evidence.SelectedIndexURL, input.Sources) {
		mismatches = append(mismatches, fmt.Sprintf("evidence source %q (%s) is not allowed by current solver input", evidence.SelectedSource, evidence.SelectedIndexURL))
	}
	return mismatches
}

// selectLockedArtifactRecord 为锁内包选择并核验目标平台制品：
// 维护范围内插件（requireWheel=true）必须命中兼容发布 wheel；宿主/传递依赖（如 pyautogui==0.9.54）优先选 wheel，无 wheel 时允许校验后的 sdist。
func selectLockedArtifactRecord(entry *lockPackage, pyVer PythonVersion, goos, goarch, registry string, requireWheel bool) (LockedWheelRecord, error) {
	bestScore := 0
	var best *lockArtifactEntry
	kind := "wheel"
	for i := range entry.Wheels {
		w := &entry.Wheels[i]
		if score := wheelScoreFor(artifactFileName(w.URL), pyVer, wheelTarget{goos: goos, goarch: goarch}); score > bestScore {
			bestScore, best = score, w
		}
	}
	if best == nil {
		if requireWheel {
			return LockedWheelRecord{}, fmt.Errorf("sdk-pinned package %s==%s has no compatible wheel for %s/%s python %s", entry.Name, entry.Version, goos, goarch, pyVer)
		}
		if entry.Sdist == nil || strings.TrimSpace(entry.Sdist.URL) == "" {
			return LockedWheelRecord{}, fmt.Errorf("package %s==%s has no compatible wheel or sdist for %s/%s python %s", entry.Name, entry.Version, goos, goarch, pyVer)
		}
		best = entry.Sdist
		kind = "sdist"
	}
	parsed, err := url.Parse(strings.TrimSpace(best.URL))
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return LockedWheelRecord{}, fmt.Errorf("package %s %s url %q is invalid", entry.Name, kind, best.URL)
	}
	digest, ok := strings.CutPrefix(strings.TrimSpace(best.Hash), "sha256:")
	if !ok || len(digest) != 64 {
		return LockedWheelRecord{}, fmt.Errorf("package %s %s %q missing sha256", entry.Name, kind, best.URL)
	}
	if _, err := hex.DecodeString(digest); err != nil {
		return LockedWheelRecord{}, fmt.Errorf("package %s %s %q invalid sha256", entry.Name, kind, best.URL)
	}
	if best.Size < 0 {
		return LockedWheelRecord{}, fmt.Errorf("package %s %s %q has negative size", entry.Name, kind, best.URL)
	}
	return LockedWheelRecord{
		Package:      normalizePackageName(entry.Name),
		Version:      strings.TrimSpace(entry.Version),
		ArtifactKind: kind,
		Filename:     artifactFileName(best.URL),
		URL:          strings.TrimSpace(best.URL),
		SHA256:       strings.ToLower(digest),
		Size:         best.Size,
		Registry:     normalizeIndexBase(registry),
	}, nil
}

var pythonVersionAssignPattern = regexp.MustCompile(
	`^__version__(?:\s*:\s*[^=]+)?\s*=\s*(?:"([^"\r\n]+)"|'([^'\r\n]+)')\s*(?:#.*)?$`,
)

func parseCoreVersionPy(raw []byte) (string, error) {
	text := strings.TrimPrefix(string(raw), "\xef\xbb\xbf")
	var found string
	for _, rawLine := range strings.Split(text, "\n") {
		line := strings.TrimRight(rawLine, " \t\r")
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") {
			continue
		}
		match := pythonVersionAssignPattern.FindStringSubmatch(line)
		if match == nil {
			continue
		}
		version := match[1]
		if version == "" {
			version = match[2]
		}
		if found != "" {
			return "", errors.New("multiple __version__ assignments in auto_mas_core/_version.py")
		}
		found = strings.TrimSpace(version)
	}
	if found == "" {
		return "", errors.New("missing __version__ assignment in auto_mas_core/_version.py")
	}
	if _, err := parsePEP440(found); err != nil {
		return "", fmt.Errorf("invalid __version__ in auto_mas_core/_version.py: %w", err)
	}
	return found, nil
}

// VerifyStagedSource 核对暂存源码的指定提交和 Core 版本材料。
func VerifyStagedSource(layout *config.Layout, stagedDir, expectedCommit, expectedSDK string) error {
	read, err := stagedSourceReader(layout, stagedDir, expectedCommit)
	if err != nil {
		return err
	}
	actualSDK, err := readStagedSDK(read)
	if err != nil {
		return err
	}
	if !samePEP440Version(actualSDK, expectedSDK) {
		return fmt.Errorf("staged source sdk %q mismatches target %q", actualSDK, expectedSDK)
	}
	return nil
}

// StagedMetadata 只包含固定提交的静态声明，不涉及已安装插件或求解结果。
type StagedMetadata struct {
	SDKVersion       string
	HostDependencies []string
}

// ReadStagedMetadata 从同一棵 Git 树核对 Core 版本与宿主直接依赖。
func ReadStagedMetadata(layout *config.Layout, stagedDir, expectedCommit string) (StagedMetadata, error) {
	read, err := stagedSourceReader(layout, stagedDir, expectedCommit)
	if err != nil {
		return StagedMetadata{}, err
	}
	sdk, err := readStagedSDK(read)
	if err != nil {
		return StagedMetadata{}, err
	}
	raw, err := read("pyproject.toml")
	if err != nil {
		return StagedMetadata{}, err
	}
	var host struct {
		Project *struct {
			Dependencies []string
			Dynamic      []string
		}
	}
	if _, err := toml.Decode(string(raw), &host); err != nil {
		return StagedMetadata{}, fmt.Errorf("parse staged host pyproject.toml: %w", err)
	}
	if host.Project == nil || slices.Contains(host.Project.Dynamic, "dependencies") {
		return StagedMetadata{}, errors.New("missing project or unsupported dynamic host dependencies")
	}
	deps := host.Project.Dependencies
	if deps == nil {
		deps = []string{}
	}
	return StagedMetadata{SDKVersion: sdk, HostDependencies: deps}, nil
}

func stagedSourceReader(layout *config.Layout, stagedDir, expectedCommit string) (func(string) ([]byte, error), error) {
	resolved, err := resolveManagedPath(layout, stagedDir)
	if err != nil {
		return nil, err
	}
	info, err := os.Lstat(resolved)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("staged source path is not a regular managed directory")
	}
	repo, err := git.PlainOpen(resolved)
	if err != nil {
		return nil, fmt.Errorf("open staged source git repo: %w", err)
	}
	head, err := repo.Head()
	if err != nil {
		return nil, fmt.Errorf("read staged source HEAD: %w", err)
	}
	if !strings.EqualFold(head.Hash().String(), strings.TrimSpace(expectedCommit)) {
		return nil, fmt.Errorf("staged source commit %q mismatches target %q", head.Hash().String(), expectedCommit)
	}
	commit, err := repo.CommitObject(head.Hash())
	if err != nil {
		return nil, fmt.Errorf("read staged source commit: %w", err)
	}
	tree, err := commit.Tree()
	if err != nil {
		return nil, fmt.Errorf("read staged source tree: %w", err)
	}
	// 换入和后端启动使用暂存工作树，版本材料必须与 HEAD 中登记的普通文件一致。
	return func(name string) ([]byte, error) {
		entry, err := tree.FindEntry(name)
		if err != nil {
			return nil, fmt.Errorf("find staged source %s: %w", name, err)
		}
		if entry.Mode != filemode.Regular && entry.Mode != filemode.Executable {
			return nil, fmt.Errorf("staged source %s is not a tracked regular file", name)
		}
		raw, err := readManagedRegularFile(filepath.Join(resolved, filepath.FromSlash(name)), maxPyProjectFileBytes)
		if err != nil {
			return nil, fmt.Errorf("read staged source %s: %w", name, err)
		}
		if plumbing.ComputeHash(plumbing.BlobObject, raw) != entry.Hash {
			return nil, fmt.Errorf("staged source %s differs from target commit", name)
		}
		return raw, nil
	}, nil
}

func readStagedSDK(read func(string) ([]byte, error)) (string, error) {
	raw, err := read("plugins/auto_mas_core/pyproject.toml")
	if err != nil {
		return "", err
	}
	var sdkProject struct {
		Project struct {
			Version *string
			Dynamic []string
		}
		Tool struct {
			Setuptools struct {
				Dynamic struct {
					Version struct{ Attr string }
				}
			}
		}
	}
	if _, err := toml.Decode(string(raw), &sdkProject); err != nil {
		return "", fmt.Errorf("parse staged SDK pyproject.toml: %w", err)
	}
	var actualSDK string
	dynamicVersion := slices.Contains(sdkProject.Project.Dynamic, "version")
	switch {
	case sdkProject.Project.Version != nil && !dynamicVersion:
		actualSDK = *sdkProject.Project.Version
	case sdkProject.Project.Version == nil && dynamicVersion &&
		sdkProject.Tool.Setuptools.Dynamic.Version.Attr == "auto_mas_core._version.__version__":
		raw, err := read("plugins/auto_mas_core/src/auto_mas_core/_version.py")
		if err != nil {
			return "", err
		}
		actualSDK, err = parseCoreVersionPy(raw)
		if err != nil {
			return "", err
		}
	default:
		return "", errors.New("missing or unsupported staged SDK version declaration")
	}
	if _, err := parsePEP440(actualSDK); err != nil {
		return "", fmt.Errorf("invalid staged sdk version: %w", err)
	}
	return strings.TrimSpace(actualSDK), nil
}

func resolveManagedPath(layout *config.Layout, rawPath string) (string, error) {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" || containsNUL(trimmed) {
		return "", errors.New("path is empty or invalid")
	}
	if !filepath.IsAbs(trimmed) {
		trimmed = filepath.Join(layout.AppRoot(), trimmed)
	}
	cleaned := filepath.Clean(trimmed)
	rel, err := filepath.Rel(filepath.Clean(layout.AppRoot()), cleaned)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || filepath.IsAbs(rel) {
		return "", fmt.Errorf("path %q is outside managed root", rawPath)
	}
	return cleaned, nil
}

// resolveVerifyVenvDir 校验 CandidateVerifyRequest.VenvDir：为空时返回候选 venv，
// 非空时仅允许受管根内的 CandidateVenvDir(operationID) 或现役 layout.VenvDir()。
func resolveVerifyVenvDir(layout *config.Layout, operationID, requested string) (string, error) {
	candidateVenv, err := layout.CandidateVenvDir(operationID)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(requested) == "" {
		return candidateVenv, nil
	}
	resolved, err := resolveManagedPath(layout, requested)
	if err != nil {
		return "", err
	}
	if !sameManagedPath(resolved, candidateVenv) && !sameManagedPath(resolved, layout.VenvDir()) {
		return "", fmt.Errorf("venvDir %q must be candidate venv or active managed venv", requested)
	}
	return resolved, nil
}

func sameManagedPath(left, right string) bool {
	a, b := filepath.Clean(left), filepath.Clean(right)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

func sitePackagesDir(venvDir string, pyVer PythonVersion) string {
	if runtime.GOOS == "windows" {
		return filepath.Join(venvDir, "Lib", "site-packages")
	}
	return filepath.Join(venvDir, "lib", fmt.Sprintf("python%d.%d", pyVer.Major, pyVer.Minor), "site-packages")
}

func verifyInstalledEnvironment(ctx context.Context, venvDir string, input SolverInput, target resolvedTarget, markerEnv markerEnvironment, locked []LockedWheelRecord, baseline bool, baselineOut *string) (string, int, []string, error) {
	pyVer, goos, goarch := target.pyVer, target.goos, target.goarch
	sitePackages := sitePackagesDir(venvDir, pyVer)
	for dir := sitePackages; dir != venvDir; dir = filepath.Dir(dir) {
		info, err := os.Lstat(dir)
		if err != nil || !info.IsDir() || info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
			return "", 0, []string{fmt.Sprintf("invalid site-packages directory %s: %v", dir, err)}, nil
		}
	}
	entries, err := os.ReadDir(sitePackages)
	if err != nil {
		return "", 0, []string{fmt.Sprintf("read candidate site-packages: %v", err)}, nil
	}

	type distEntry struct {
		dirName, dirPath, version string
		requiresDist              []string
	}
	installed := make(map[string]distEntry)
	var mismatches []string
	for _, entry := range entries {
		if !strings.HasSuffix(strings.ToLower(entry.Name()), ".dist-info") {
			continue
		}
		fullPath := filepath.Join(sitePackages, entry.Name())
		if info, err := os.Lstat(fullPath); err != nil || !info.IsDir() || info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
			mismatches = append(mismatches, fmt.Sprintf("dist-info %s is invalid or symlink", entry.Name()))
			continue
		}
		name, ver, reqs, err := parseDistMetadata(filepath.Join(fullPath, "METADATA"))
		if err != nil {
			mismatches = append(mismatches, fmt.Sprintf("dist-info %s metadata invalid: %v", entry.Name(), err))
			continue
		}
		canon := normalizePackageName(name)
		if _, dup := installed[canon]; dup {
			mismatches = append(mismatches, fmt.Sprintf("duplicate dist-info for %s", canon))
			continue
		}
		installed[canon] = distEntry{dirName: entry.Name(), dirPath: fullPath, version: ver, requiresDist: reqs}
	}

	pinnedSDK := make(map[string]struct{}, len(input.SDKPinnedPackages))
	for _, pkg := range input.SDKPinnedPackages {
		if canon := normalizePackageName(pkg); canon != "" {
			pinnedSDK[canon] = struct{}{}
		}
	}
	if baseline {
		for name, dist := range installed {
			if _, err := parsePEP440(dist.version); err != nil {
				mismatches = append(mismatches, err.Error())
			}
			locked = append(locked, LockedWheelRecord{Package: name, Version: dist.version})
		}
	}
	lockedSet := make(map[string]struct{}, len(locked))
	var batches []recordBatch
	var metadataLines []string
	for _, wheel := range locked {
		if ctx.Err() != nil {
			return "", 0, nil, ctx.Err()
		}
		lockedSet[wheel.Package] = struct{}{}
		dist, ok := installed[wheel.Package]
		if !ok {
			mismatches = append(mismatches, fmt.Sprintf("installed package %s==%s missing", wheel.Package, wheel.Version))
			continue
		}
		if dist.version != wheel.Version && !samePEP440Version(dist.version, wheel.Version) {
			mismatches = append(mismatches, fmt.Sprintf("installed %s version %q mismatches locked %q", wheel.Package, dist.version, wheel.Version))
		}
		if baseline || baselineOut != nil {
			for _, name := range []string{"METADATA", "RECORD"} {
				hash, _, err := hashFileBase64URL(filepath.Join(dist.dirPath, name))
				if err != nil {
					mismatches = append(mismatches, err.Error())
				}
				metadataLines = append(metadataLines, fmt.Sprintf("%s|%s|%s", wheel.Package, name, hash))
			}
		}
		if baseline {
			if err := CheckExcludedVersion(wheel.Package, dist.version, input.ExcludedVersions); err != nil {
				return "", 0, nil, err
			}
		} else if err := verifyWheelTags(filepath.Join(dist.dirPath, "WHEEL"), pyVer, goos, goarch); err != nil {
			mismatches = append(mismatches, fmt.Sprintf("package %s wheel tags incompatible: %v", wheel.Package, err))
		}
		if _, pinned := pinnedSDK[wheel.Package]; pinned && !requiresTargetSDK(dist.requiresDist, input.Target.SDKVersion, markerEnv, input.AllowSDKRanges) {
			if input.AllowSDKRanges {
				mismatches = append(mismatches, fmt.Sprintf("package %s METADATA lacks a compatible %s requirement for %s", wheel.Package, coreDistributionName, input.Target.SDKVersion))
			} else {
				mismatches = append(mismatches, fmt.Sprintf("package %s METADATA does not pin %s==%s", wheel.Package, coreDistributionName, input.Target.SDKVersion))
			}
		}
		rows, err := readDistRecord(dist.dirName, filepath.Join(dist.dirPath, "RECORD"))
		if err != nil {
			mismatches = append(mismatches, err.Error())
			continue
		}
		for start := 0; start < len(rows); start += 32 {
			batches = append(batches, recordBatch{wheel.Package, dist.dirName, start, rows[start:min(start+32, len(rows))]})
		}
	}
	digestLines, recordedTopFiles, recErrs := verifyRecords(ctx, venvDir, sitePackages, batches)
	mismatches = append(mismatches, recErrs...)
	// 拒绝 site-packages 中残留或注入的未锁定发行包。
	extraNames := make([]string, 0)
	for canon := range installed {
		if _, ok := lockedSet[canon]; !ok {
			extraNames = append(extraNames, canon)
		}
	}
	sort.Strings(extraNames)
	for _, extra := range extraNames {
		mismatches = append(mismatches, fmt.Sprintf("unexpected unlocked package %s installed in candidate venv", extra))
	}
	// 拦截 site-packages 顶层未登记在任何已锁定包 RECORD 中的 Python 自动执行注入文件（.pth / sitecustomize.py / usercustomize.py）。
	// uv 创建 venv 时自带的 _virtualenv.pth 仅在内容严格等于 "import _virtualenv" 且为普通文件时放行，
	// 并将其与配套 _virtualenv.py 的哈希纳入候选摘要，防止安装后被篡改。
	for _, entry := range entries {
		lower := strings.ToLower(entry.Name())
		if !strings.HasSuffix(lower, ".pth") && lower != "sitecustomize.py" && lower != "usercustomize.py" {
			continue
		}
		if _, ok := recordedTopFiles[lower]; ok {
			continue
		}
		if lower == "_virtualenv.pth" {
			pthPath := filepath.Join(sitePackages, entry.Name())
			pthInfo, statErr := os.Lstat(pthPath)
			pthRaw, readErr := readManagedRegularFile(pthPath, 4096)
			if statErr == nil && pthInfo.Mode().IsRegular() && pthInfo.Mode()&os.ModeSymlink == 0 &&
				readErr == nil && strings.TrimSpace(string(pthRaw)) == "import _virtualenv" {
				if h, n, err := hashFileBase64URL(pthPath); err == nil {
					digestLines = append(digestLines, fmt.Sprintf("venv-hook|%s|%s|%d", lower, h, n))
				}
				pyPath := filepath.Join(sitePackages, "_virtualenv.py")
				if pyInfo, pyErr := os.Lstat(pyPath); pyErr == nil {
					if !pyInfo.Mode().IsRegular() || pyInfo.Mode()&os.ModeSymlink != 0 {
						mismatches = append(mismatches, "site-packages _virtualenv.py is not a regular file")
					} else if h, n, err := hashFileBase64URL(pyPath); err == nil {
						digestLines = append(digestLines, fmt.Sprintf("venv-hook|_virtualenv.py|%s|%d", h, n))
					} else {
						mismatches = append(mismatches, fmt.Sprintf("hash site-packages _virtualenv.py: %v", err))
					}
				}
				continue
			}
		}
		mismatches = append(mismatches, fmt.Sprintf("unexpected unrecorded site-packages startup file %q", entry.Name()))
	}

	// 两种摘要共享 RECORD 文件哈希。候选摘要的历史口径不包含 METADATA/RECORD 的附加行。
	if baselineOut != nil {
		*baselineOut = hashRecordLines(append(slices.Clone(digestLines), metadataLines...))
	}
	if baseline {
		digestLines = append(digestLines, metadataLines...)
	}
	return hashRecordLines(digestLines), len(installed), mismatches, ctx.Err()
}

func hashRecordLines(digestLines []string) string {
	sort.Strings(digestLines)
	h := sha256.New()
	for _, line := range digestLines {
		_, _ = io.WriteString(h, line+"\n")
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

func parseDistMetadata(path string) (name, version string, requiresDist []string, err error) {
	file, err := os.Open(path)
	if err != nil {
		return "", "", nil, err
	}
	defer func() { _ = file.Close() }()
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			break
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "name":
			if name == "" {
				name = strings.TrimSpace(v)
			}
		case "version":
			if version == "" {
				version = strings.TrimSpace(v)
			}
		case "requires-dist":
			requiresDist = append(requiresDist, strings.TrimSpace(v))
		}
	}
	if err := scanner.Err(); err != nil {
		return "", "", nil, err
	}
	if name == "" || version == "" {
		return "", "", nil, errors.New("missing Name or Version")
	}
	return name, version, requiresDist, nil
}

func verifyWheelTags(path string, pyVer PythonVersion, goos, goarch string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	var tags []string
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			break
		}
		if k, v, ok := strings.Cut(line, ":"); ok && strings.EqualFold(strings.TrimSpace(k), "Tag") {
			tags = append(tags, strings.TrimSpace(v))
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	for _, tag := range tags {
		if wheelScoreFor("pkg-0-"+tag+".whl", pyVer, wheelTarget{goos: goos, goarch: goarch}) > 0 {
			return nil
		}
	}
	return fmt.Errorf("no WHEEL tag in %v matches %s/%s python %s", tags, goos, goarch, pyVer)
}

// strictTargetMarkerEnvironment 构造候选核验使用的严格 marker 环境：
// 绝不沿用进度估算环境里写死的 Windows platform_release/platform_version，
// 仅在候选解释器探针返回真实值时填入；缺失真实值时删除对应键以失败关闭。
func strictTargetMarkerEnvironment(target resolvedTarget, probedEnv map[string]string) markerEnvironment {
	env := targetMarkerEnvironment(target.pyVer, target.goos, target.goarch)
	delete(env.values, "platform_release")
	delete(env.values, "platform_version")
	for _, key := range []string{"platform_release", "platform_version"} {
		if val := strings.TrimSpace(probedEnv[key]); val != "" {
			env.values[key] = val
		}
	}
	return env
}

func requiresTargetSDK(requiresDist []string, sdkVersion string, env markerEnvironment, allowRanges bool) bool {
	targetVer, err := parsePEP440(sdkVersion)
	if err != nil {
		return false
	}
	matched := false
	for _, raw := range requiresDist {
		reqPart, markerPart, hasMarker := strings.Cut(raw, ";")
		reqPart = strings.TrimSpace(reqPart)
		splitAt := strings.IndexAny(reqPart, " \t<>!=~([@")
		if splitAt < 0 {
			splitAt = len(reqPart)
		}
		if normalizePackageName(reqPart[:splitAt]) != coreDistributionName {
			continue
		}
		if marker := strings.TrimSpace(markerPart); hasMarker && marker != "" && !markerAppliesUnconditionallyToTarget(marker, env) {
			continue
		}
		// 每条生效的声明都要核验。裸包名和直接 URL 不能被另一条有效范围掩盖。
		rest := strings.TrimSpace(reqPart[splitAt:])
		if strings.HasPrefix(rest, "[") {
			if closeIdx := strings.IndexByte(rest, ']'); closeIdx >= 0 {
				rest = strings.TrimSpace(rest[closeIdx+1:])
			}
		}
		if strings.HasPrefix(rest, "(") && strings.HasSuffix(rest, ")") {
			rest = strings.TrimSpace(rest[1 : len(rest)-1])
		}
		if specifierMatchesSDK(rest, targetVer, strings.TrimSpace(sdkVersion), allowRanges) {
			if !allowRanges {
				return true // 旧候选只需找到一条生效的精确依赖。
			}
			matched = true
		} else if allowRanges {
			return false
		}
	}
	return matched
}

// specifierMatchesSDK 核验同一条声明的所有 PEP 440 子句。旧输入还要求非通配的精确锁定。
func specifierMatchesSDK(specifier string, target pep440Version, rawSDK string, allowRanges bool) bool {
	compact := strings.ReplaceAll(strings.ReplaceAll(specifier, " ", ""), "\t", "")
	if compact == "" {
		return false
	}
	hasExactPin := false
	for _, clause := range strings.Split(compact, ",") {
		if clause == "" {
			return false
		}
		switch {
		case strings.HasPrefix(clause, "==="):
			if clause[3:] != rawSDK {
				return false
			}
			hasExactPin = true
		case strings.HasPrefix(clause, "=="):
			v := clause[2:]
			if prefixRaw, wildcard := strings.CutSuffix(v, ".*"); wildcard {
				prefix, err := parsePEP440(prefixRaw)
				if err != nil || len(prefix.local) > 0 || !target.matchesPrefix(prefix) {
					return false
				}
			} else {
				spec, err := parsePEP440(v)
				if err != nil || !target.matchesExact(spec) {
					return false
				}
				hasExactPin = true
			}
		case strings.HasPrefix(clause, "!="):
			v := clause[2:]
			if prefixRaw, wildcard := strings.CutSuffix(v, ".*"); wildcard {
				prefix, err := parsePEP440(prefixRaw)
				if err != nil || len(prefix.local) > 0 || target.matchesPrefix(prefix) {
					return false
				}
			} else {
				spec, err := parsePEP440(v)
				if err != nil || target.matchesExact(spec) {
					return false
				}
			}
		case strings.HasPrefix(clause, "~="):
			spec, err := parsePEP440(clause[2:])
			if err != nil || len(spec.release) < 2 || len(spec.local) > 0 {
				return false
			}
			if !matchesOrderedClause(target, ">=", spec) {
				return false
			}
			prefix := pep440Version{epoch: spec.epoch, release: spec.release[:len(spec.release)-1]}
			if !target.matchesPrefix(prefix) {
				return false
			}
		case strings.HasPrefix(clause, "<="):
			spec, err := parsePEP440(clause[2:])
			if err != nil || len(spec.local) > 0 || !matchesOrderedClause(target, "<=", spec) {
				return false
			}
		case strings.HasPrefix(clause, ">="):
			spec, err := parsePEP440(clause[2:])
			if err != nil || len(spec.local) > 0 || !matchesOrderedClause(target, ">=", spec) {
				return false
			}
		case strings.HasPrefix(clause, "<"):
			spec, err := parsePEP440(clause[1:])
			if err != nil || len(spec.local) > 0 || !matchesOrderedClause(target, "<", spec) {
				return false
			}
		case strings.HasPrefix(clause, ">"):
			spec, err := parsePEP440(clause[1:])
			if err != nil || len(spec.local) > 0 || !matchesOrderedClause(target, ">", spec) {
				return false
			}
		default:
			return false
		}
	}
	return allowRanges || hasExactPin
}

// matchesOrderedClause 实现 PEP 440 有序比较（<=、>=、<、>），包含 <V 排除 V 的预发布、>V 排除 V 的后发布规则。
func matchesOrderedClause(candidate pep440Version, op string, spec pep440Version) bool {
	pub := candidate
	pub.local = nil
	cmp := pub.compare(spec)
	switch op {
	case "<=":
		return cmp <= 0
	case ">=":
		return cmp >= 0
	case "<":
		if cmp >= 0 {
			return false
		}
		// PEP 440: <V 不得匹配同发布号上的 pre-release（除非 V 自身是 pre/dev 版本）。
		if spec.preKind == "" && !spec.hasDev && !spec.hasPost &&
			(pub.preKind != "" || pub.hasDev) &&
			pub.epoch == spec.epoch && pub.compareRelease(spec) == 0 {
			return false
		}
		return true
	case ">":
		if cmp <= 0 {
			return false
		}
		// PEP 440: >V 不得匹配同发布号上的 post-release（除非 V 自身是 post 版本）。
		if !spec.hasPost && pub.hasPost &&
			pub.epoch == spec.epoch && pub.compareRelease(spec) == 0 &&
			pub.preKind == spec.preKind && pub.preNum == spec.preNum &&
			pub.hasDev == spec.hasDev && pub.devNum == spec.devNum {
			return false
		}
		return true
	default:
		return false
	}
}

// markerAppliesUnconditionallyToTarget 拒绝带 extra 变量、无法求值或不匹配目标平台的 marker。
func markerAppliesUnconditionallyToTarget(marker string, env markerEnvironment) bool {
	tokens, err := tokenizeMarker(marker)
	if err != nil {
		return false
	}
	for _, tok := range tokens {
		if tok.kind == markerTokenIdentifier && tok.value == "extra" {
			return false
		}
	}
	reachable, err := evaluateMarker(marker, env)
	return err == nil && reachable
}

type recordBatch struct {
	pkg, dir string
	start    int
	rows     [][]string
}

func readDistRecord(distInfoDirName, recordPath string) ([][]string, error) {
	info, err := os.Lstat(recordPath)
	if err != nil || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s/RECORD is not a regular file", distInfoDirName)
	}
	file, err := os.Open(recordPath)
	if err != nil {
		return nil, fmt.Errorf("open %s/RECORD: %w", distInfoDirName, err)
	}
	defer func() { _ = file.Close() }()
	reader := csv.NewReader(file)
	reader.FieldsPerRecord = 3
	rows, err := reader.ReadAll()
	if err != nil || len(rows) == 0 {
		return nil, fmt.Errorf("invalid or empty %s/RECORD", distInfoDirName)
	}
	// wheel 自带的 RECORD 写坏成空文件时，uv 仍会补上自己写的几行；没有 METADATA 就不是完整清单。
	if !slices.ContainsFunc(rows, func(row []string) bool {
		return strings.EqualFold(filepath.ToSlash(strings.TrimSpace(row[0])), distInfoDirName+"/METADATA")
	}) {
		return nil, fmt.Errorf("%s/RECORD does not list its METADATA", distInfoDirName)
	}
	return rows, nil
}

// 小包与大包共用一组有上限的工作协程，每轮只解析一次环境根目录。
// 工作协程只写自己的分片，等待全部退出后按输入顺序归并，保持原有摘要和诊断顺序。
func verifyRecords(ctx context.Context, venvDir, sitePackages string, batches []recordBatch) ([]string, map[string]struct{}, []string) {
	venvClean := filepath.Clean(venvDir)
	resolvedRoot, err := filepath.EvalSymlinks(venvClean)
	if err != nil {
		return nil, nil, []string{err.Error()}
	}
	type part struct{ lines, top, errors []string }
	parts := make([]part, len(batches))
	work := make(chan int, len(batches))
	for i := range batches {
		work <- i
	}
	close(work)
	var wg sync.WaitGroup
	for range min(runtime.GOMAXPROCS(0), 8, len(batches)) {
		wg.Go(func() {
			for k := range work {
				if ctx.Err() != nil {
					return
				}
				parts[k].lines, parts[k].top, parts[k].errors = verifyRecordBatch(ctx, venvClean, resolvedRoot, sitePackages, batches[k])
			}
		})
	}
	wg.Wait()
	var lines, mismatches []string
	top := make(map[string]struct{})
	for _, p := range parts {
		lines = append(lines, p.lines...)
		mismatches = append(mismatches, p.errors...)
		for _, name := range p.top {
			top[name] = struct{}{}
		}
	}
	return lines, top, mismatches
}

func verifyRecordBatch(ctx context.Context, venvClean, resolvedRoot, sitePackages string, batch recordBatch) (digestLines, topFiles, mismatches []string) {
	distInfoDirName := batch.dir
	recordSelf := filepath.ToSlash(filepath.Join(distInfoDirName, "RECORD"))
	var parent *os.Root
	var parentPath string
	defer func() {
		if parent != nil {
			_ = parent.Close()
		}
	}()
	for i, row := range batch.rows {
		if ctx.Err() != nil {
			return
		}
		rawRel := strings.TrimSpace(row[0])
		relSlash := filepath.ToSlash(rawRel)
		if relSlash == "" || strings.HasPrefix(relSlash, "/") || strings.Contains(relSlash, "\x00") || filepath.IsAbs(rawRel) || filepath.VolumeName(rawRel) != "" {
			mismatches = append(mismatches, fmt.Sprintf("%s/RECORD row %d invalid path %q", distInfoDirName, batch.start+i+1, row[0]))
			continue
		}
		// PEP 376 允许 console_scripts 等条目以相对上级路径落在 venv/Scripts 或 venv/bin，
		// 解析后的真实落点必须严格位于候选 venv 内，严禁逃逸。
		target := filepath.Clean(filepath.Join(sitePackages, filepath.FromSlash(relSlash)))
		venvRel, relErr := filepath.Rel(venvClean, target)
		if relErr != nil || venvRel == "." || venvRel == ".." || strings.HasPrefix(venvRel, ".."+string(os.PathSeparator)) || filepath.IsAbs(venvRel) {
			mismatches = append(mismatches, fmt.Sprintf("%s/RECORD row %d path escapes candidate venv %q", distInfoDirName, batch.start+i+1, row[0]))
			continue
		}
		if strings.EqualFold(relSlash, recordSelf) || strings.HasSuffix(strings.ToLower(relSlash), ".pyc") {
			continue
		}
		wantHash, ok := strings.CutPrefix(strings.TrimSpace(row[1]), "sha256=")
		wantSize, sizeErr := strconv.ParseInt(strings.TrimSpace(row[2]), 10, 64)
		if !ok || wantHash == "" || sizeErr != nil || wantSize < 0 {
			mismatches = append(mismatches, fmt.Sprintf("%s/RECORD entry %q missing valid sha256/size", distInfoDirName, relSlash))
			continue
		}
		dir, name := filepath.Dir(target), filepath.Base(target)
		if parent == nil || parentPath != dir {
			if parent != nil {
				_ = parent.Close()
				parent = nil
			}
			resolved, e := filepath.EvalSymlinks(dir)
			if e == nil && sameManagedPath(resolved, filepath.Dir(filepath.Join(resolvedRoot, venvRel))) {
				parent, _ = os.OpenRoot(resolved)
				parentPath = dir
			}
		}
		if parent == nil {
			mismatches = append(mismatches, fmt.Sprintf("installed file %q has invalid parent", relSlash))
			continue
		}
		info, err := parent.Lstat(name)
		if err != nil || !info.Mode().IsRegular() {
			mismatches = append(mismatches, fmt.Sprintf("installed file %q missing or not regular", relSlash))
			continue
		}
		gotHash, gotSize, err := hashOpenedFile(parent.Open(name))
		if err != nil || gotSize != wantSize || gotHash != wantHash {
			mismatches = append(mismatches, fmt.Sprintf("installed file %q integrity mismatch", relSlash))
			continue
		}
		if siteRel, err := filepath.Rel(filepath.Clean(sitePackages), target); err == nil && !strings.ContainsRune(filepath.ToSlash(siteRel), '/') && siteRel != "." && siteRel != ".." {
			topFiles = append(topFiles, strings.ToLower(siteRel))
		}
		digestLines = append(digestLines, fmt.Sprintf("%s|%s|%s|%d", batch.pkg, filepath.ToSlash(venvRel), gotHash, gotSize))
	}
	return digestLines, topFiles, mismatches
}

func protocolErrorCode(err error) protocol.Code {
	var coded interface{ Code() protocol.Code }
	if errors.As(err, &coded) {
		return coded.Code()
	}
	return ""
}

func hashFileBase64URL(path string) (string, int64, error) { return hashOpenedFile(os.Open(path)) }

func hashOpenedFile(file *os.File, err error) (string, int64, error) {
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = file.Close() }()
	h := sha256.New()
	n, err := io.Copy(h, file)
	if err != nil {
		return "", 0, err
	}
	return base64.RawURLEncoding.EncodeToString(h.Sum(nil)), n, nil
}

func sourceAllowedByInput(selectedKey, selectedIndexURL string, allowed []SolverSource) bool {
	want := normalizeIndexBase(selectedIndexURL)
	for _, src := range allowed {
		if src.Key == selectedKey && normalizeIndexBase(src.SimpleURL) == want {
			return true
		}
	}
	return false
}

const candidateProbeEnvPrefix = "MAS_PROBE_ENV="

func (s *CandidateService) verifyCandidateInterpreter(ctx context.Context, venvDir, pythonVersion string, target resolvedTarget, line LineFunc) (map[string]string, error) {
	wantSysPlatform := "linux"
	if target.goos == "windows" {
		wantSysPlatform = "win32"
	}
	pythonExe, err := managedVenvInterpreter(s.layout, venvDir)
	if err != nil {
		return nil, err
	}
	// 同时核验候选解释器真实 Python 精确版本、OS 平台（sys.platform）与 CPU 架构（platform.machine），
	// 并回传真实 platform_release / platform_version 供 marker 求值，防止沿用写死值判反。
	const probeScript = "import json, platform, sys; " +
		"ver = '.'.join(map(str, sys.version_info[:3])); " +
		"m = platform.machine().lower(); " +
		"arch = 'amd64' if m in ('amd64', 'x86_64', 'x64') else ('arm64' if m in ('arm64', 'aarch64') else m); " +
		"match = ver == sys.argv[1] and sys.platform == sys.argv[2] and arch == sys.argv[3]; " +
		"print('MAS_PROBE_ENV=' + json.dumps({'platform_release': platform.release(), 'platform_version': platform.version()}) " +
		"if match else 'MAS_PROBE_MISMATCH'); sys.exit(0 if match else 1)"
	res, err := s.runner.Run(ctx, []string{
		"run", "--no-project", "--no-python-downloads", "--python", pythonExe,
		pythonExe, "-I", "-S", "-c", probeScript,
		pythonVersion, wantSysPlatform, target.goarch,
	}, withOfflineUV(RunOptions{
		Stage:            protocol.StageCandidateVerify,
		ProjectDir:       venvDir,
		ProjectEnvDir:    venvDir,
		PythonInstallDir: s.layout.PythonDir(),
		CacheDir:         s.layout.UVCacheDir(),
		PythonVersion:    pythonVersion,
		Line:             line,
	}))
	if strings.TrimSpace(res.Stdout) == "MAS_PROBE_MISMATCH" {
		return nil, errors.New("candidate Python version or platform mismatches the target")
	}
	if err != nil {
		return nil, err
	}
	if res.ExitCode != 0 {
		return nil, fmt.Errorf("candidate python version/platform probe exited with %d", res.ExitCode)
	}
	return parseCandidateProbeEnv(res.Stdout), nil
}

func parseCandidateProbeEnv(stdout string) map[string]string {
	for _, rawLine := range strings.Split(stdout, "\n") {
		line := strings.TrimSpace(rawLine)
		payload, ok := strings.CutPrefix(line, candidateProbeEnvPrefix)
		if !ok {
			continue
		}
		var parsed map[string]string
		if err := json.Unmarshal([]byte(payload), &parsed); err == nil {
			return parsed
		}
	}
	return nil
}

// verifyPOSIXInterpreterSymlink 在 POSIX 平台校验受管 PythonDir 自身非软链，且 venv 解释器软链最终落点
// 位于受管 PythonDir 内并为普通文件，防止软链指向系统或其他非受管解释器。
func verifyPOSIXInterpreterSymlink(pythonDir, pythonExe string) error {
	pyDirInfo, err := os.Lstat(pythonDir)
	if err != nil || !pyDirInfo.IsDir() || pyDirInfo.Mode()&os.ModeSymlink != 0 {
		return errors.New("managed python dir missing or invalid")
	}
	resolvedExe, err := filepath.EvalSymlinks(pythonExe)
	if err != nil {
		return fmt.Errorf("resolve candidate python symlink: %w", err)
	}
	targetInfo, err := os.Stat(resolvedExe)
	if err != nil || !targetInfo.Mode().IsRegular() {
		return errors.New("candidate python symlink target is not a regular file")
	}
	resolvedPythonDir, err := filepath.EvalSymlinks(pythonDir)
	if err != nil {
		return fmt.Errorf("resolve managed python dir: %w", err)
	}
	rel, err := filepath.Rel(filepath.Clean(resolvedPythonDir), filepath.Clean(resolvedExe))
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || filepath.IsAbs(rel) {
		return fmt.Errorf("candidate python symlink target %q escapes managed python dir", resolvedExe)
	}
	return nil
}

func managedVenvInterpreter(layout *config.Layout, venvDir string) (string, error) {
	venvInfo, err := os.Lstat(venvDir)
	if err != nil || !venvInfo.IsDir() || venvInfo.Mode()&os.ModeSymlink != 0 {
		return "", errors.New("candidate venv directory missing or invalid")
	}
	info, err := os.Lstat(filepath.Join(venvDir, "pyvenv.cfg"))
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return "", errors.New("candidate pyvenv.cfg missing or invalid")
	}
	pythonExe := config.PythonExecutableInVenv(venvDir)
	binInfo, err := os.Lstat(filepath.Dir(pythonExe))
	if err != nil || !binInfo.IsDir() || binInfo.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
		return "", errors.New("venv interpreter directory missing or invalid")
	}
	exeInfo, err := os.Lstat(pythonExe)
	if err != nil || (!exeInfo.Mode().IsRegular() && (runtime.GOOS == "windows" || exeInfo.Mode()&os.ModeSymlink == 0)) {
		return "", errors.New("candidate python executable missing or invalid")
	}
	if runtime.GOOS != "windows" && exeInfo.Mode()&os.ModeSymlink != 0 {
		if err := verifyPOSIXInterpreterSymlink(layout.PythonDir(), pythonExe); err != nil {
			return "", err
		}
	}
	return pythonExe, nil
}
