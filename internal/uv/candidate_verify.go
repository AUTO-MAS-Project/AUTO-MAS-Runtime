package uv

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/csv"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"
	git "github.com/go-git/go-git/v5"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol"
)

// CandidateVerifyRequest 描述一次独立候选只读重验请求。
type CandidateVerifyRequest struct {
	OperationID    string
	ExpectedDigest string
	Offline        bool
	Line           LineFunc
}

// CandidateVerifyResult 保存独立候选核验通过后的稳定摘要。
type CandidateVerifyResult struct {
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
	input, target, err := s.loadSolverInput(request.OperationID, protocol.StageCandidateVerify)
	if err != nil {
		return CandidateVerifyResult{}, err
	}
	lockPath, err := s.layout.OperationNativeLockFile(request.OperationID)
	if err != nil {
		return CandidateVerifyResult{}, err
	}
	venvDir, err := s.layout.CandidateVenvDir(request.OperationID)
	if err != nil {
		return CandidateVerifyResult{}, err
	}

	lockBytes, err := readManagedRegularFile(lockPath, maxUVLockFileBytes)
	if err != nil {
		return CandidateVerifyResult{}, newError(protocol.CodeCandidateVerifyFailed, protocol.StageCandidateVerify, "原生锁文件缺失或不可读取", map[string]any{"mismatchReasons": []string{err.Error()}}, err)
	}
	actualLockSHA := sha256Hex(lockBytes)

	evidence, err := s.readEvidence(request.OperationID)
	if err != nil {
		return CandidateVerifyResult{}, newError(protocol.CodeCandidateVerifyFailed, protocol.StageCandidateVerify, "求解尝试证据缺失或损坏，需要重新求解", map[string]any{"operationId": request.OperationID, "mismatchReasons": []string{err.Error()}}, err)
	}
	selectedSource := SolverSource{Key: evidence.SelectedSource, SimpleURL: evidence.SelectedIndexURL}
	mismatches := validateEvidenceForInput(evidence, input, actualLockSHA, request.Offline)

	allowedSources := allowedSourcesForLock(selectedSource, request.Offline)
	lockedWheels, lockErr := verifyLockForInput(lockBytes, input, target, allowedSources)
	if lockErr != nil {
		mismatches = append(mismatches, fmt.Sprintf("lock verification failed: %v", lockErr))
	}
	if input.StagedSourceDir != "" {
		if err := verifyStagedSource(s.layout, input.StagedSourceDir, input.Target.TargetSourceCommit, input.Target.SDKVersion); err != nil {
			mismatches = append(mismatches, fmt.Sprintf("staged source verification failed: %v", err))
		}
	}
	if err := s.verifyCandidateInterpreter(ctx, venvDir, input.Target.PythonVersion, target, request.Line); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return CandidateVerifyResult{}, err
		}
		mismatches = append(mismatches, fmt.Sprintf("candidate interpreter check failed: %v", err))
	}

	recordDigest, distCount, installMismatches := verifyInstalledCandidate(venvDir, input, target, lockedWheels)
	mismatches = append(mismatches, installMismatches...)
	candidateDigest := computeCandidateDigest(input, actualLockSHA, selectedSource.Key, selectedSource.SimpleURL, lockedWheels, recordDigest)
	if request.ExpectedDigest != "" && candidateDigest != strings.TrimSpace(request.ExpectedDigest) {
		mismatches = append(mismatches, fmt.Sprintf("candidate digest %s mismatches expected %s", candidateDigest, request.ExpectedDigest))
	}

	if len(mismatches) > 0 {
		return CandidateVerifyResult{}, newError(
			protocol.CodeCandidateVerifyFailed,
			protocol.StageCandidateVerify,
			"候选环境核验未通过，需要重新求解或准备候选",
			map[string]any{"operationId": request.OperationID, "lockSha256": actualLockSHA, "mismatchReasons": mismatches},
			errors.New(strings.Join(mismatches, "; ")),
		)
	}

	return CandidateVerifyResult{
		OperationID:        request.OperationID,
		Verified:           true,
		LockSHA256:         actualLockSHA,
		CandidateDigest:    candidateDigest,
		SelectedSource:     selectedSource.Key,
		SelectedIndexURL:   selectedSource.SimpleURL,
		Platform:           input.Target.Platform,
		PythonVersion:      input.Target.PythonVersion,
		SDKVersion:         input.Target.SDKVersion,
		TargetSourceCommit: input.Target.TargetSourceCommit,
		StagedSourceDir:    normalizedRelativeOrEmpty(s.layout, input.StagedSourceDir),
		Wheels:             lockedWheels,
		InstalledDistCount: distCount,
	}, nil
}

// verifyLockForInput 核验原生 uv.lock 是否严格满足目标 Python、平台、SDK、源与撤包排除约束。
func verifyLockForInput(lockBytes []byte, input SolverInput, target resolvedTarget, allowedSources []SolverSource) ([]LockedWheelRecord, error) {
	if len(lockBytes) == 0 || len(lockBytes) > maxUVLockFileBytes {
		return nil, errors.New("lockfile is empty or exceeds size limit")
	}
	var doc lockDocument
	if _, err := toml.Decode(string(lockBytes), &doc); err != nil {
		return nil, fmt.Errorf("parse lockfile: %w", err)
	}
	pyVer, goos, goarch := target.pyVer, target.goos, target.goarch
	if strings.TrimSpace(doc.RequiresPython) != "" {
		if err := requirementMatches(pyVer, doc.RequiresPython); err != nil {
			return nil, fmt.Errorf("target python %s incompatible with lock requires-python %q: %w", pyVer, doc.RequiresPython, err)
		}
	}

	root, index, err := indexLockPackages(&doc)
	if err != nil {
		return nil, fmt.Errorf("lockfile %w", err)
	}

	walker := newLockWalker(index, targetMarkerEnvironment(pyVer, goos, goarch))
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
	if corePkg == nil || strings.TrimSpace(corePkg.Version) != strings.TrimSpace(input.Target.SDKVersion) {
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

	reachedCanonical := make(map[string]struct{}, len(reachedList))
	wheels := make([]LockedWheelRecord, 0, len(reachedList))
	for _, entry := range reachedList {
		canon := normalizePackageName(entry.Name)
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
		if score := wheelScoreFor(artifactFileName(w.URL), pyVer, goos, goarch); score > bestScore {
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

func verifyStagedSource(layout *config.Layout, stagedDir, expectedCommit, expectedSDK string) error {
	resolved, err := resolveManagedPath(layout, stagedDir)
	if err != nil {
		return err
	}
	info, err := os.Lstat(resolved)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("staged source path is not a regular managed directory")
	}
	repo, err := git.PlainOpen(resolved)
	if err != nil {
		return fmt.Errorf("open staged source git repo: %w", err)
	}
	head, err := repo.Head()
	if err != nil {
		return fmt.Errorf("read staged source HEAD: %w", err)
	}
	if !strings.EqualFold(head.Hash().String(), strings.TrimSpace(expectedCommit)) {
		return fmt.Errorf("staged source commit %q mismatches target %q", head.Hash().String(), expectedCommit)
	}
	raw, err := readManagedRegularFile(filepath.Join(resolved, "pyproject.toml"), maxPyProjectFileBytes)
	if err != nil {
		return fmt.Errorf("read staged source pyproject.toml: %w", err)
	}
	var doc struct {
		Project struct {
			Version string `toml:"version"`
		} `toml:"project"`
	}
	if _, err := toml.Decode(string(raw), &doc); err != nil {
		return fmt.Errorf("parse staged source pyproject.toml: %w", err)
	}
	if strings.TrimSpace(doc.Project.Version) != strings.TrimSpace(expectedSDK) {
		return fmt.Errorf("staged source sdk %q mismatches target %q", doc.Project.Version, expectedSDK)
	}
	return nil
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

func verifyInstalledCandidate(venvDir string, input SolverInput, target resolvedTarget, locked []LockedWheelRecord) (string, int, []string) {
	pyVer, goos, goarch := target.pyVer, target.goos, target.goarch
	sitePackages := filepath.Join(venvDir, "Lib", "site-packages")
	if runtime.GOOS != "windows" {
		sitePackages = filepath.Join(venvDir, "lib", fmt.Sprintf("python%d.%d", pyVer.Major, pyVer.Minor), "site-packages")
	}
	entries, err := os.ReadDir(sitePackages)
	if err != nil {
		return "", 0, []string{fmt.Sprintf("read candidate site-packages: %v", err)}
	}

	type distEntry struct {
		dirName, dirPath, version string
		requiresDist              []string
	}
	installed := make(map[string]distEntry)
	var mismatches []string
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasSuffix(strings.ToLower(entry.Name()), ".dist-info") {
			continue
		}
		fullPath := filepath.Join(sitePackages, entry.Name())
		if info, err := os.Lstat(fullPath); err != nil || info.Mode()&os.ModeSymlink != 0 {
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
	lockedSet := make(map[string]struct{}, len(locked))
	var digestLines []string
	for _, wheel := range locked {
		lockedSet[wheel.Package] = struct{}{}
		dist, ok := installed[wheel.Package]
		if !ok {
			mismatches = append(mismatches, fmt.Sprintf("installed package %s==%s missing", wheel.Package, wheel.Version))
			continue
		}
		if dist.version != wheel.Version {
			mismatches = append(mismatches, fmt.Sprintf("installed %s version %q mismatches locked %q", wheel.Package, dist.version, wheel.Version))
		}
		if err := verifyWheelTags(filepath.Join(dist.dirPath, "WHEEL"), pyVer, goos, goarch); err != nil {
			mismatches = append(mismatches, fmt.Sprintf("package %s wheel tags incompatible: %v", wheel.Package, err))
		}
		if _, pinned := pinnedSDK[wheel.Package]; pinned && !requiresExactSDK(dist.requiresDist, input.Target.SDKVersion) {
			mismatches = append(mismatches, fmt.Sprintf("package %s METADATA does not pin %s==%s", wheel.Package, coreDistributionName, input.Target.SDKVersion))
		}
		lines, recErrs := verifyDistRecord(venvDir, sitePackages, dist.dirName, filepath.Join(dist.dirPath, "RECORD"))
		mismatches = append(mismatches, recErrs...)
		for _, line := range lines {
			digestLines = append(digestLines, wheel.Package+"|"+line)
		}
	}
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

	sort.Strings(digestLines)
	h := sha256.New()
	for _, line := range digestLines {
		_, _ = io.WriteString(h, line+"\n")
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), len(installed), mismatches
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
		if wheelScoreFor("pkg-0-"+tag+".whl", pyVer, goos, goarch) > 0 {
			return nil
		}
	}
	return fmt.Errorf("no WHEEL tag in %v matches %s/%s python %s", tags, goos, goarch, pyVer)
}

func requiresExactSDK(requiresDist []string, sdkVersion string) bool {
	want := "==" + strings.TrimSpace(sdkVersion)
	for _, raw := range requiresDist {
		reqPart, _, _ := strings.Cut(raw, ";")
		reqPart = strings.TrimSpace(reqPart)
		splitAt := strings.IndexAny(reqPart, " <>!=~([")
		if splitAt <= 0 || normalizePackageName(reqPart[:splitAt]) != coreDistributionName {
			continue
		}
		for _, clause := range strings.Split(strings.ReplaceAll(reqPart[splitAt:], " ", ""), ",") {
			if clause == want {
				return true
			}
		}
	}
	return false
}

func verifyDistRecord(venvDir, sitePackages, distInfoDirName, recordPath string) ([]string, []string) {
	file, err := os.Open(recordPath)
	if err != nil {
		return nil, []string{fmt.Sprintf("open %s/RECORD: %v", distInfoDirName, err)}
	}
	defer func() { _ = file.Close() }()
	reader := csv.NewReader(file)
	reader.FieldsPerRecord = 3
	rows, err := reader.ReadAll()
	if err != nil || len(rows) == 0 {
		return nil, []string{fmt.Sprintf("invalid or empty %s/RECORD", distInfoDirName)}
	}
	var digestLines, mismatches []string
	venvClean := filepath.Clean(venvDir)
	recordSelf := filepath.ToSlash(filepath.Join(distInfoDirName, "RECORD"))
	for i, row := range rows {
		rawRel := strings.TrimSpace(row[0])
		relSlash := filepath.ToSlash(rawRel)
		if relSlash == "" || strings.HasPrefix(relSlash, "/") || strings.Contains(relSlash, "\x00") || filepath.IsAbs(rawRel) || filepath.VolumeName(rawRel) != "" {
			mismatches = append(mismatches, fmt.Sprintf("%s/RECORD row %d invalid path %q", distInfoDirName, i+1, row[0]))
			continue
		}
		// PEP 376 允许 console_scripts 等条目以相对上级路径落在 venv/Scripts 或 venv/bin，
		// 解析后的真实落点必须严格位于候选 venv 内，严禁逃逸。
		target := filepath.Clean(filepath.Join(sitePackages, filepath.FromSlash(relSlash)))
		venvRel, relErr := filepath.Rel(venvClean, target)
		if relErr != nil || venvRel == "." || venvRel == ".." || strings.HasPrefix(venvRel, ".."+string(os.PathSeparator)) || filepath.IsAbs(venvRel) {
			mismatches = append(mismatches, fmt.Sprintf("%s/RECORD row %d path escapes candidate venv %q", distInfoDirName, i+1, row[0]))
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
		info, err := os.Lstat(target)
		if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
			mismatches = append(mismatches, fmt.Sprintf("installed file %q missing or not regular", relSlash))
			continue
		}
		gotHash, gotSize, err := hashFileBase64URL(target)
		if err != nil || gotSize != wantSize || gotHash != wantHash {
			mismatches = append(mismatches, fmt.Sprintf("installed file %q integrity mismatch", relSlash))
			continue
		}
		digestLines = append(digestLines, fmt.Sprintf("%s|%s|%d", filepath.ToSlash(venvRel), gotHash, gotSize))
	}
	return digestLines, mismatches
}

func hashFileBase64URL(path string) (string, int64, error) {
	file, err := os.Open(path)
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

func (s *CandidateService) verifyCandidateInterpreter(ctx context.Context, venvDir, pythonVersion string, target resolvedTarget, line LineFunc) error {
	wantSysPlatform := "linux"
	if target.goos == "windows" {
		wantSysPlatform = "win32"
	}
	info, err := os.Lstat(filepath.Join(venvDir, "pyvenv.cfg"))
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("candidate pyvenv.cfg missing or invalid")
	}
	pythonExe := config.PythonExecutableInVenv(venvDir)
	if exeInfo, err := os.Lstat(pythonExe); err != nil || exeInfo.IsDir() {
		return errors.New("candidate python executable missing")
	}
	// 同时核验候选解释器真实 Python 精确版本、OS 平台（sys.platform）与 CPU 架构（platform.machine），
	// 防止纯 Python wheel 在不匹配的宿主机/解释器平台上以声明值蒙混过关。
	const probeScript = "import platform, sys; " +
		"ver = '.'.join(map(str, sys.version_info[:3])); " +
		"m = platform.machine().lower(); " +
		"arch = 'amd64' if m in ('amd64', 'x86_64', 'x64') else ('arm64' if m in ('arm64', 'aarch64') else m); " +
		"sys.exit(0 if (ver == sys.argv[1] and sys.platform == sys.argv[2] and arch == sys.argv[3]) else 1)"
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
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("candidate python version/platform probe exited with %d", res.ExitCode)
	}
	return nil
}
