package uv

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol"
)

const (
	candidateSchemaVersion = 1
	maxCandidateJSONBytes  = 4 << 20
	maxEvidenceOutputBytes = 32 << 10
	coreDistributionName   = "auto-mas-core"
)

var (
	hex40Pattern   = regexp.MustCompile(`^[0-9a-f]{40}$`)
	pep503Splitter = regexp.MustCompile(`[-_.]+`)
)

// SolverInput 描述 Electron 提交给 Runtime 的单轮完整联合求解输入（solver-input.json）。
type SolverInput struct {
	SchemaVersion     int                 `json:"schemaVersion"`
	OperationID       string              `json:"operationId"`
	Target            SolverTarget        `json:"target"`
	Baseline          SolverBaseline      `json:"baseline"`
	HostDependencies  []string            `json:"hostDependencies"`
	HostConstraints   []string            `json:"hostConstraints,omitempty"`
	Requirements      []string            `json:"requirements"`
	SDKPinnedPackages []string            `json:"sdkPinnedPackages,omitempty"`
	ExcludedVersions  map[string][]string `json:"excludedVersions,omitempty"`
	StagedSourceDir   string              `json:"stagedSourceDir,omitempty"`
	Sources           []SolverSource      `json:"sources,omitempty"`
}

// SolverTarget 描述联合求解与候选核验的目标版本、SDK、平台与源码提交。
type SolverTarget struct {
	AppVersion         string `json:"appVersion"`
	SDKVersion         string `json:"sdkVersion"`
	PythonVersion      string `json:"pythonVersion"`
	Platform           string `json:"platform"`
	TargetSourceCommit string `json:"targetSourceCommit,omitempty"`
	SourceChannel      string `json:"sourceChannel,omitempty"`
}

// SolverBaseline 描述求解启动时的现网基线指纹，用于识别基线漂移并触发重验。
type SolverBaseline struct {
	AppVersion               string `json:"appVersion"`
	SDKVersion               string `json:"sdkVersion"`
	SourceCommit             string `json:"sourceCommit,omitempty"`
	EnvironmentDigest        string `json:"environmentDigest,omitempty"`
	InstalledPluginsDigest   string `json:"installedPluginsDigest,omitempty"`
	RevocationSnapshotDigest string `json:"revocationSnapshotDigest,omitempty"`
}

// SolverSource 描述联合求解允许尝试的一个包索引源。
type SolverSource struct {
	Key       string `json:"key"`
	SimpleURL string `json:"simpleUrl"`
}

type resolvedTarget struct {
	pyVer  PythonVersion
	goos   string
	goarch string
}

// SolveEvidence 记录 Runtime 执行 uv 联合求解的逐源原始尝试证据（evidence.json）。
type SolveEvidence struct {
	SchemaVersion      int             `json:"schemaVersion"`
	OperationID        string          `json:"operationId"`
	GeneratedAt        string          `json:"generatedAt"`
	UVVersion          string          `json:"uvVersion"`
	Outcome            string          `json:"outcome"`
	SolverInputDigest  string          `json:"solverInputDigest"`
	SelectedSource     string          `json:"selectedSource,omitempty"`
	SelectedIndexURL   string          `json:"selectedIndexUrl,omitempty"`
	LockPath           string          `json:"lockPath,omitempty"`
	LockSHA256         string          `json:"lockSha256,omitempty"`
	LockSizeBytes      int64           `json:"lockSizeBytes,omitempty"`
	TargetSourceCommit string          `json:"targetSourceCommit,omitempty"`
	SDKVersion         string          `json:"sdkVersion"`
	Platform           string          `json:"platform"`
	BaselineDigest     string          `json:"baselineDigest"`
	SourceAttempts     []SourceAttempt `json:"sourceAttempts"`
}

// SourceAttempt 记录单个包索引源上一次 uv 求解尝试的退出状态、分类与受限原始输出。
type SourceAttempt struct {
	Tool            string `json:"tool"`
	Source          string `json:"source"`
	IndexURL        string `json:"indexUrl"`
	ExitCode        int    `json:"exitCode"`
	QueryIncomplete bool   `json:"queryIncomplete"`
	Status          string `json:"status"`
	DurationMS      int64  `json:"durationMs"`
	Stdout          string `json:"stdout,omitempty"`
	Stderr          string `json:"stderr,omitempty"`
	Detail          string `json:"detail,omitempty"`
}

// LockedWheelRecord 记录原生锁中为目标平台选定的单个远端发行制品摘要（wheel 或宿主依赖 sdist）。
type LockedWheelRecord struct {
	Package      string `json:"package"`
	Version      string `json:"version"`
	ArtifactKind string `json:"artifactKind,omitempty"`
	Filename     string `json:"filename"`
	URL          string `json:"url"`
	SHA256       string `json:"sha256"`
	Size         int64  `json:"size"`
	Registry     string `json:"registry,omitempty"`
}

// Digest 计算整份 SolverInput 的规范 sha256 摘要（"sha256:<64hex>"），
// 用于把 evidence.json 与本轮完整输入绑定，防止重写 solver-input.json 后复用旧锁。
func (i SolverInput) Digest() string {
	normSlice := func(items []string, sortItems bool) []string {
		out := make([]string, 0, len(items))
		for _, item := range items {
			if trimmed := strings.TrimSpace(item); trimmed != "" {
				out = append(out, trimmed)
			}
		}
		if sortItems {
			slices.Sort(out)
		}
		return out
	}
	pinned := make([]string, 0, len(i.SDKPinnedPackages))
	for _, pkg := range i.SDKPinnedPackages {
		if canon := normalizePackageName(pkg); canon != "" {
			pinned = append(pinned, canon)
		}
	}
	slices.Sort(pinned)

	excluded := make(map[string][]string, len(i.ExcludedVersions))
	for pkg, vers := range i.ExcludedVersions {
		canon := normalizePackageName(pkg)
		if canon == "" {
			continue
		}
		excluded[canon] = normSlice(vers, true)
	}
	sources := make([]SolverSource, 0, len(i.Sources))
	for _, src := range i.Sources {
		sources = append(sources, SolverSource{
			Key:       strings.TrimSpace(src.Key),
			SimpleURL: normalizeIndexBase(src.SimpleURL),
		})
	}
	payload, _ := json.Marshal(struct {
		SchemaVersion     int                 `json:"schemaVersion"`
		OperationID       string              `json:"operationId"`
		Target            SolverTarget        `json:"target"`
		BaselineDigest    string              `json:"baselineDigest"`
		HostDependencies  []string            `json:"hostDependencies"`
		HostConstraints   []string            `json:"hostConstraints"`
		Requirements      []string            `json:"requirements"`
		SDKPinnedPackages []string            `json:"sdkPinnedPackages"`
		ExcludedVersions  map[string][]string `json:"excludedVersions"`
		StagedSourceDir   string              `json:"stagedSourceDir"`
		Sources           []SolverSource      `json:"sources"`
	}{
		SchemaVersion: i.SchemaVersion,
		OperationID:   strings.TrimSpace(i.OperationID),
		Target: SolverTarget{
			AppVersion:         strings.TrimSpace(i.Target.AppVersion),
			SDKVersion:         strings.TrimSpace(i.Target.SDKVersion),
			PythonVersion:      strings.TrimSpace(i.Target.PythonVersion),
			Platform:           strings.ToLower(strings.TrimSpace(i.Target.Platform)),
			TargetSourceCommit: strings.TrimSpace(i.Target.TargetSourceCommit),
			SourceChannel:      strings.TrimSpace(i.Target.SourceChannel),
		},
		BaselineDigest:    i.Baseline.Digest(),
		HostDependencies:  normSlice(i.HostDependencies, true),
		HostConstraints:   normSlice(i.HostConstraints, true),
		Requirements:      normSlice(i.Requirements, true),
		SDKPinnedPackages: pinned,
		ExcludedVersions:  excluded,
		StagedSourceDir:   strings.TrimSpace(i.StagedSourceDir),
		Sources:           sources,
	})
	return "sha256:" + sha256Hex(payload)
}

// Digest 计算基线指纹的稳定 sha256 摘要（"sha256:<64hex>"）。
func (b SolverBaseline) Digest() string {
	payload, _ := json.Marshal(struct {
		AppVersion               string `json:"appVersion"`
		SDKVersion               string `json:"sdkVersion"`
		SourceCommit             string `json:"sourceCommit"`
		EnvironmentDigest        string `json:"environmentDigest"`
		InstalledPluginsDigest   string `json:"installedPluginsDigest"`
		RevocationSnapshotDigest string `json:"revocationSnapshotDigest"`
	}{
		AppVersion:               strings.TrimSpace(b.AppVersion),
		SDKVersion:               strings.TrimSpace(b.SDKVersion),
		SourceCommit:             strings.TrimSpace(b.SourceCommit),
		EnvironmentDigest:        strings.TrimSpace(b.EnvironmentDigest),
		InstalledPluginsDigest:   strings.TrimSpace(b.InstalledPluginsDigest),
		RevocationSnapshotDigest: strings.TrimSpace(b.RevocationSnapshotDigest),
	})
	return "sha256:" + sha256Hex(payload)
}

// Validate 检查 SolverInput 的必填字段、操作编号、平台、Python/SDK 版本与源地址。
func (i SolverInput) Validate() error {
	_, err := i.validateAndResolve()
	return err
}

func (i SolverInput) validateAndResolve() (resolvedTarget, error) {
	if i.SchemaVersion != candidateSchemaVersion {
		return resolvedTarget{}, fmt.Errorf("unsupported solver input schema version %d", i.SchemaVersion)
	}
	if !protocol.ValidOperationID(i.OperationID) {
		return resolvedTarget{}, errors.New("solver input operationId is not a canonical ULID")
	}
	if strings.TrimSpace(i.Target.SDKVersion) == "" {
		return resolvedTarget{}, errors.New("solver input target.sdkVersion is required")
	}
	pyVer, err := parseExactPythonVersion(strings.TrimSpace(i.Target.PythonVersion))
	if err != nil {
		return resolvedTarget{}, fmt.Errorf("solver input target.pythonVersion: %w", err)
	}
	goos, goarch, err := parseTargetPlatform(i.Target.Platform)
	if err != nil {
		return resolvedTarget{}, fmt.Errorf("solver input target.platform: %w", err)
	}
	if i.Target.TargetSourceCommit != "" && !hex40Pattern.MatchString(i.Target.TargetSourceCommit) {
		return resolvedTarget{}, errors.New("solver input target.targetSourceCommit must be a 40-char lowercase hex sha")
	}
	if i.StagedSourceDir != "" && i.Target.TargetSourceCommit == "" {
		return resolvedTarget{}, errors.New("solver input stagedSourceDir requires target.targetSourceCommit")
	}
	for idx, src := range i.Sources {
		if strings.TrimSpace(src.Key) == "" {
			return resolvedTarget{}, fmt.Errorf("solver input sources[%d].key is required", idx)
		}
		if err := validateIndexURL(src.SimpleURL); err != nil {
			return resolvedTarget{}, fmt.Errorf("solver input sources[%d].simpleUrl: %w", idx, err)
		}
	}
	for pkg, versions := range i.ExcludedVersions {
		if normalizePackageName(pkg) == "" {
			return resolvedTarget{}, errors.New("solver input excludedVersions contains empty package name")
		}
		for _, ver := range versions {
			if strings.TrimSpace(ver) == "" {
				return resolvedTarget{}, fmt.Errorf("solver input excludedVersions[%q] contains empty version", pkg)
			}
		}
	}
	return resolvedTarget{pyVer: pyVer, goos: goos, goarch: goarch}, nil
}

func validateIndexURL(raw string) error {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return fmt.Errorf("index url %q must be http(s) with host", raw)
	}
	return nil
}

func normalizePackageName(name string) string {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return ""
	}
	return strings.ToLower(pep503Splitter.ReplaceAllString(trimmed, "-"))
}

func parseTargetPlatform(platform string) (goos, goarch string, err error) {
	switch strings.ToLower(strings.TrimSpace(platform)) {
	case "win32-x64", "windows-amd64", "windows-x64":
		return "windows", "amd64", nil
	case "linux-x64", "linux-amd64":
		return "linux", "amd64", nil
	case "linux-arm64", "linux-aarch64":
		return "linux", "arm64", nil
	default:
		return "", "", fmt.Errorf("unsupported target platform %q", platform)
	}
}

func normalizeIndexBase(raw string) string { return strings.TrimRight(strings.TrimSpace(raw), "/") }

func truncateEvidenceText(text string) string {
	if len(text) <= maxEvidenceOutputBytes {
		return text
	}
	return text[:maxEvidenceOutputBytes] + "\n[truncated]"
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func computeCandidateDigest(
	input SolverInput,
	lockSHA256 string,
	selectedSource string,
	selectedIndexURL string,
	wheels []LockedWheelRecord,
	recordDigest string,
) string {
	sortedWheels := append([]LockedWheelRecord(nil), wheels...)
	slices.SortFunc(sortedWheels, func(a, b LockedWheelRecord) int {
		if c := strings.Compare(a.Package, b.Package); c != 0 {
			return c
		}
		if c := strings.Compare(a.Version, b.Version); c != 0 {
			return c
		}
		return strings.Compare(a.Filename, b.Filename)
	})
	payload, _ := json.Marshal(struct {
		SolverInputDigest string              `json:"solverInputDigest"`
		LockSHA256        string              `json:"lockSha256"`
		SelectedSource    string              `json:"selectedSource"`
		SelectedIndexURL  string              `json:"selectedIndexUrl"`
		RecordDigest      string              `json:"recordDigest"`
		Wheels            []LockedWheelRecord `json:"wheels"`
	}{
		SolverInputDigest: input.Digest(),
		LockSHA256:        lockSHA256,
		SelectedSource:    selectedSource,
		SelectedIndexURL:  normalizeIndexBase(selectedIndexURL),
		RecordDigest:      recordDigest,
		Wheels:            sortedWheels,
	})
	return "sha256:" + sha256Hex(payload)
}
