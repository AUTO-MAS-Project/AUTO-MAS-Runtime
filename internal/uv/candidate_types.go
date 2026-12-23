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
	canonicalDistribution = regexp.MustCompile("^[a-z0-9]+(-[a-z0-9]+)*$")
	hex40Pattern          = regexp.MustCompile(`^[0-9a-f]{40}$`)
	pep503Splitter        = regexp.MustCompile(`[-_.]+`)
	pep440Pattern         = regexp.MustCompile(
		`(?i)^v?` +
			`(?:(?P<epoch>[0-9]+)!)?` +
			`(?P<release>[0-9]+(?:\.[0-9]+)*)` +
			`(?:[-_.]?(?P<pre_l>alpha|beta|preview|pre|rc|a|b|c)[-_.]?(?P<pre_n>[0-9]+)?)?` +
			`(?:-(?P<post_n1>[0-9]+)|[-_.]?(?P<post_l>post|rev|r)[-_.]?(?P<post_n2>[0-9]+)?)?` +
			`(?:[-_.]?(?P<dev_l>dev)[-_.]?(?P<dev_n>[0-9]+)?)?` +
			`(?:\+(?P<local>[a-z0-9]+(?:[-_.][a-z0-9]+)*))?$`,
	)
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
	AllowSDKRanges    bool                `json:"allowSdkRanges,omitempty"`
	ExcludedPackages  []string            `json:"excludedPackages,omitempty"`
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
	SchemaVersion     int             `json:"schemaVersion"`
	OperationID       string          `json:"operationId"`
	GeneratedAt       string          `json:"generatedAt"`
	UVVersion         string          `json:"uvVersion"`
	Outcome           string          `json:"outcome"`
	SolverInputDigest string          `json:"solverInputDigest"`
	SelectedSource    string          `json:"selectedSource,omitempty"`
	SelectedIndexURL  string          `json:"selectedIndexUrl,omitempty"`
	LockSHA256        string          `json:"lockSha256,omitempty"`
	SourceAttempts    []SourceAttempt `json:"sourceAttempts"`
}

// SourceAttempt 记录单个包索引源上一次 uv 求解尝试的退出状态、分类与受限原始输出。
type SourceAttempt struct {
	Tool            string `json:"tool"`
	Source          string `json:"source"`
	IndexURL        string `json:"indexUrl"`
	ExitCode        int    `json:"exitCode"`
	HTTPStatus      int    `json:"httpStatus,omitempty"`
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

// 暂存路径只描述源码位置，提交与 SDK 另行强校验，不参与环境复用摘要。
// Digest 计算 SolverInput 的规范 sha256 摘要（"sha256:<64hex>"），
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
		AllowSDKRanges    bool                `json:"allowSdkRanges,omitempty"`
		ExcludedPackages  []string            `json:"excludedPackages,omitempty"`
		ExcludedVersions  map[string][]string `json:"excludedVersions"`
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
		AllowSDKRanges:    i.AllowSDKRanges,
		ExcludedVersions:  excluded,
		ExcludedPackages:  normSlice(i.ExcludedPackages, true),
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
	if _, err := parsePEP440(i.Target.SDKVersion); err != nil {
		return resolvedTarget{}, fmt.Errorf("solver input target.sdkVersion: %w", err)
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
	for _, pkg := range i.ExcludedPackages {
		if !canonicalDistribution.MatchString(pkg) || pkg == "auto-mas-core" {
			return resolvedTarget{}, errors.New("invalid excluded plugin distribution")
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

type pep440Version struct {
	epoch   string
	release []string
	preKind string
	preNum  string
	hasPost bool
	postNum string
	hasDev  bool
	devNum  string
	local   []string
}

func trimLeadingZeros(digits string) string {
	res := strings.TrimLeft(digits, "0")
	if res == "" {
		return "0"
	}
	return res
}

func isAllDigits(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func compareDecimalStrings(a, b string) int {
	a, b = trimLeadingZeros(a), trimLeadingZeros(b)
	if len(a) != len(b) {
		if len(a) < len(b) {
			return -1
		}
		return 1
	}
	return strings.Compare(a, b)
}

// parsePEP440 按 PEP 440 解析精确版本号，用于 SDK 与插件版本说明符严格比对。
func parsePEP440(raw string) (pep440Version, error) {
	trimmed := strings.TrimSpace(raw)
	match := pep440Pattern.FindStringSubmatch(trimmed)
	if match == nil {
		return pep440Version{}, fmt.Errorf("invalid PEP 440 version %q", raw)
	}
	sub := func(name string) string {
		if idx := pep440Pattern.SubexpIndex(name); idx >= 0 {
			return match[idx]
		}
		return ""
	}

	v := pep440Version{epoch: "0"}
	if epoch := sub("epoch"); epoch != "" {
		v.epoch = trimLeadingZeros(epoch)
	}
	releaseParts := strings.Split(sub("release"), ".")
	v.release = make([]string, len(releaseParts))
	for i, part := range releaseParts {
		v.release[i] = trimLeadingZeros(part)
	}
	if preLabel := strings.ToLower(sub("pre_l")); preLabel != "" {
		switch preLabel {
		case "alpha", "a":
			v.preKind = "a"
		case "beta", "b":
			v.preKind = "b"
		default:
			v.preKind = "rc"
		}
		v.preNum = trimLeadingZeros(sub("pre_n"))
	}
	if postN1 := sub("post_n1"); postN1 != "" {
		v.hasPost = true
		v.postNum = trimLeadingZeros(postN1)
	} else if sub("post_l") != "" {
		v.hasPost = true
		v.postNum = trimLeadingZeros(sub("post_n2"))
	}
	if sub("dev_l") != "" {
		v.hasDev = true
		v.devNum = trimLeadingZeros(sub("dev_n"))
	}
	if local := strings.ToLower(sub("local")); local != "" {
		segments := pep503Splitter.Split(local, -1)
		v.local = make([]string, len(segments))
		for i, seg := range segments {
			if isAllDigits(seg) {
				v.local[i] = trimLeadingZeros(seg)
			} else {
				v.local[i] = seg
			}
		}
	}
	return v, nil
}

func (v pep440Version) releaseAt(i int) string {
	if i < len(v.release) {
		return v.release[i]
	}
	return "0"
}

func (v pep440Version) compareRelease(other pep440Version) int {
	n := max(len(v.release), len(other.release))
	for i := 0; i < n; i++ {
		if c := compareDecimalStrings(v.releaseAt(i), other.releaseAt(i)); c != 0 {
			return c
		}
	}
	return 0
}

// matchesExact 实现 PEP 440 的 == 版本匹配：自动零补齐不同长度发布段（如 5.10b1 匹配 5.10.0b1），
// 且仅当说明符自身声明 local 段时才校验 candidate 的 local 段。
func (candidate pep440Version) matchesExact(spec pep440Version) bool {
	if candidate.epoch != spec.epoch || candidate.compareRelease(spec) != 0 {
		return false
	}
	if candidate.preKind != spec.preKind || candidate.preNum != spec.preNum {
		return false
	}
	if candidate.hasPost != spec.hasPost || candidate.postNum != spec.postNum {
		return false
	}
	if candidate.hasDev != spec.hasDev || candidate.devNum != spec.devNum {
		return false
	}
	if len(spec.local) > 0 {
		return slices.Equal(candidate.local, spec.local)
	}
	return true
}

// matchesPrefix 实现 PEP 440 的通配前缀匹配（==V.* / !=V.*）：
// 比较 epoch 与 prefix 声明的前 N 段发布号（不足补零）及可选 pre/post/dev 段。
func (candidate pep440Version) matchesPrefix(prefix pep440Version) bool {
	if len(prefix.local) > 0 || candidate.epoch != prefix.epoch {
		return false
	}
	for i, seg := range prefix.release {
		if compareDecimalStrings(candidate.releaseAt(i), seg) != 0 {
			return false
		}
	}
	if prefix.preKind != "" && (candidate.preKind != prefix.preKind || candidate.preNum != prefix.preNum) {
		return false
	}
	if prefix.hasPost && (!candidate.hasPost || candidate.postNum != prefix.postNum) {
		return false
	}
	if prefix.hasDev && (!candidate.hasDev || candidate.devNum != prefix.devNum) {
		return false
	}
	return true
}

// compare 按 PEP 440 全序比较两个版本（与 Python packaging.version.Version 排序一致）。
func (v pep440Version) compare(other pep440Version) int {
	if c := compareDecimalStrings(v.epoch, other.epoch); c != 0 {
		return c
	}
	if c := v.compareRelease(other); c != 0 {
		return c
	}
	preRank := func(x pep440Version) (int, string) {
		switch {
		case x.preKind == "" && !x.hasPost && x.hasDev:
			return 0, "0"
		case x.preKind == "a":
			return 1, x.preNum
		case x.preKind == "b":
			return 2, x.preNum
		case x.preKind == "rc":
			return 3, x.preNum
		default:
			return 4, "0"
		}
	}
	aPre, aPreN := preRank(v)
	bPre, bPreN := preRank(other)
	if aPre != bPre {
		if aPre < bPre {
			return -1
		}
		return 1
	}
	if c := compareDecimalStrings(aPreN, bPreN); c != 0 {
		return c
	}
	if v.hasPost != other.hasPost {
		if !v.hasPost {
			return -1
		}
		return 1
	}
	if v.hasPost {
		if c := compareDecimalStrings(v.postNum, other.postNum); c != 0 {
			return c
		}
	}
	if v.hasDev != other.hasDev {
		if v.hasDev {
			return -1
		}
		return 1
	}
	if v.hasDev {
		if c := compareDecimalStrings(v.devNum, other.devNum); c != 0 {
			return c
		}
	}
	n := min(len(v.local), len(other.local))
	for i := 0; i < n; i++ {
		aNum, bNum := isAllDigits(v.local[i]), isAllDigits(other.local[i])
		switch {
		case aNum && bNum:
			if c := compareDecimalStrings(v.local[i], other.local[i]); c != 0 {
				return c
			}
		case aNum != bNum:
			if aNum {
				return 1
			}
			return -1
		default:
			if c := strings.Compare(v.local[i], other.local[i]); c != 0 {
				return c
			}
		}
	}
	if len(v.local) != len(other.local) {
		if len(v.local) < len(other.local) {
			return -1
		}
		return 1
	}
	return 0
}

func samePEP440Version(left, right string) bool {
	a, errA := parsePEP440(left)
	b, errB := parsePEP440(right)
	return errA == nil && errB == nil && a.compare(b) == 0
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
