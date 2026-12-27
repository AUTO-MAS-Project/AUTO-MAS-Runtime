package uv

import (
	"errors"
	"fmt"
	"net/url"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"
)

// officialArtifactHost 是锁内 registry 制品 URL 的官方主机；规划器只认它之下的路径。
const officialArtifactHost = "files.pythonhosted.org"

// LockArtifact 是锁内为本平台选定的一个制品：PyPI 原路径（不含 `/packages/` 前缀）、大小与十六进制 sha256。
type LockArtifact struct {
	Package string
	Path    string
	Size    int64
	SHA256  string
}

// LockPlan 是从锁文件规划出的本平台可安装制品集合（增补 2 C18 第 3 条）。
//
// 它只用于进度总量与探针目标，不参与安装决策：uv 仍按锁自行选择制品，
// 因此 Skipped 记录的是求值不了、按可达处理的 marker 数，方向只会高估。
type LockPlan struct {
	Items      []LockArtifact
	TotalBytes int64
	Largest    LockArtifact
	Skipped    int
}

var errLockPlan = errors.New("lock plan is invalid")

type lockDocument struct {
	SupportedMarkers []string      `toml:"supported-markers"`
	RequiresPython   string        `toml:"requires-python"`
	Packages         []lockPackage `toml:"package"`
}

type lockPackage struct {
	Name                 string                      `toml:"name"`
	Version              string                      `toml:"version"`
	Source               map[string]string           `toml:"source"`
	Dependencies         []lockDependency            `toml:"dependencies"`
	OptionalDependencies map[string][]lockDependency `toml:"optional-dependencies"`
	Sdist                *lockArtifactEntry          `toml:"sdist"`
	Wheels               []lockArtifactEntry         `toml:"wheels"`
}

type lockDependency struct {
	Name    string   `toml:"name"`
	Version string   `toml:"version"`
	Marker  string   `toml:"marker"`
	Extra   []string `toml:"extra"`
}

type lockArtifactEntry struct {
	URL  string `toml:"url"`
	Hash string `toml:"hash"`
	Size int64  `toml:"size"`
}

type wheelTarget struct {
	bundledWheelPrefix           string
	goos, goarch                 string
	macOS                        macOSVersion
	kernelRelease, kernelVersion string
}

type macOSVersion struct {
	major, minor uint16
}

// PlanLock 解析锁文本，从根项目（source 为 virtual / editable "."）的 dependencies 出发，
// 按 marker 求值收集可达包，并为每个包选出本平台制品。
func PlanLock(lock string, pythonVersion PythonVersion) (LockPlan, error) {
	return planLock(lock, pythonVersion, "")
}

func planLock(lock string, pythonVersion PythonVersion, bundledWheelPrefix string) (LockPlan, error) {
	target := wheelTarget{goos: runtime.GOOS, goarch: runtime.GOARCH}
	if target.goos == "darwin" {
		native, err := hostMacOSWheelTarget()
		if err != nil {
			return LockPlan{}, fmt.Errorf("%w: read macos target: %w", errLockPlan, err)
		}
		target = native
	}
	target.bundledWheelPrefix = bundledWheelPrefix
	return planLockFor(lock, pythonVersion, target)
}

func planLockFor(lock string, pythonVersion PythonVersion, target wheelTarget) (LockPlan, error) {
	if target.goos == "darwin" && target.macOS.major == 0 {
		return LockPlan{}, fmt.Errorf("%w: macos version is unavailable", errLockPlan)
	}
	var document lockDocument
	if _, err := toml.Decode(lock, &document); err != nil {
		return LockPlan{}, fmt.Errorf("%w: %w", errLockPlan, err)
	}
	root, index, err := indexLockPackages(&document)
	if err != nil {
		return LockPlan{}, fmt.Errorf("%w: %w", errLockPlan, err)
	}

	env := targetMarkerEnvironment(pythonVersion, target.goos, target.goarch)
	if target.kernelRelease != "" {
		env.values["platform_release"] = target.kernelRelease
	}
	if target.kernelVersion != "" {
		env.values["platform_version"] = target.kernelVersion
	}
	walker := newLockWalker(index, env)
	walker.visit(root, "", root.Dependencies)
	if target.goos == "darwin" && len(walker.missing) > 0 {
		return LockPlan{}, fmt.Errorf("%w: missing exact macos dependency %s", errLockPlan, walker.missing[0])
	}
	if target.goos == "darwin" && walker.skipped > 0 {
		return LockPlan{}, fmt.Errorf("%w: unresolved macos dependency markers", errLockPlan)
	}

	plan := LockPlan{Skipped: walker.skipped}
	for _, entry := range walker.reachedPackages() {
		if target.goos == "darwin" {
			if _, duplicate := index.duplicateNames[entry.Name]; duplicate {
				return LockPlan{}, fmt.Errorf("%w: unresolved macos package revision for %s", errLockPlan, entry.Name)
			}
		}
		// 仅候选临时锁中已按平台核实的本地 wheel 不占中继传输量。普通锁仍只接受官方 URL。
		if target.bundledWheelPrefix != "" && slices.ContainsFunc(entry.Wheels, func(w lockArtifactEntry) bool {
			return strings.HasPrefix(w.URL, target.bundledWheelPrefix)
		}) {
			continue
		}
		artifact, ok, err := selectArtifactFor(entry, pythonVersion, target)
		if err != nil {
			return LockPlan{}, err
		}
		if !ok {
			if target.goos == "darwin" && len(entry.Wheels) != 0 {
				return LockPlan{}, fmt.Errorf("%w: no compatible macos artifact for %s", errLockPlan, entry.Name)
			}
			continue
		}
		plan.Items = append(plan.Items, artifact)
		plan.TotalBytes += artifact.Size
		if artifact.Size > plan.Largest.Size {
			plan.Largest = artifact
		}
	}
	return plan, nil
}

type lockIndex struct {
	byName         map[string]*lockPackage
	byNameVer      map[string]*lockPackage
	duplicateNames map[string]struct{}
}

func indexLockPackages(document *lockDocument) (*lockPackage, lockIndex, error) {
	index := lockIndex{
		byName:         make(map[string]*lockPackage, len(document.Packages)),
		byNameVer:      make(map[string]*lockPackage, len(document.Packages)),
		duplicateNames: make(map[string]struct{}),
	}
	var root *lockPackage
	for i := range document.Packages {
		entry := &document.Packages[i]
		if entry.Name == "" {
			return nil, lockIndex{}, errors.New("package without name")
		}
		if isRootSource(entry.Source) {
			if root != nil {
				return nil, lockIndex{}, errors.New("multiple root packages")
			}
			root = entry
			continue
		}
		// 无 version 边时保留首个同名包，方向对 PlanLock 仍是高估；多平台分叉边通过 byNameVer 精确匹配。
		if _, exists := index.byName[entry.Name]; !exists {
			index.byName[entry.Name] = entry
		} else {
			index.duplicateNames[entry.Name] = struct{}{}
		}
		if entry.Version != "" {
			index.byNameVer[entry.Name+"\x00"+entry.Version] = entry
		}
	}
	if root == nil {
		return nil, lockIndex{}, errors.New("root package is missing")
	}
	return root, index, nil
}

func isRootSource(source map[string]string) bool {
	for _, key := range []string{"virtual", "editable", "directory"} {
		if value, ok := source[key]; ok && value == "." {
			return true
		}
	}
	return false
}

// lockWalker 沿依赖边做可达性遍历；visited 以「包实例 → 已展开的 extra 集合」记录，避免 extra 边被重复或遗漏。
type lockWalker struct {
	index   lockIndex
	env     markerEnvironment
	reached map[*lockPackage]struct{}
	visited map[*lockPackage]map[string]struct{}
	skipped int
	missing []string
}

func newLockWalker(index lockIndex, env markerEnvironment) *lockWalker {
	return &lockWalker{
		index:   index,
		env:     env,
		reached: make(map[*lockPackage]struct{}),
		visited: make(map[*lockPackage]map[string]struct{}),
	}
}

func (w *lockWalker) visit(from *lockPackage, extra string, edges []lockDependency) {
	key := extra
	if key == "" {
		key = "\x00"
	}
	expanded, ok := w.visited[from]
	if !ok {
		expanded = make(map[string]struct{})
		w.visited[from] = expanded
	}
	if _, done := expanded[key]; done {
		return
	}
	expanded[key] = struct{}{}

	edgeEnv := w.env
	if extra != "" {
		edgeEnv = w.env.withExtra(extra)
	}
	for _, edge := range edges {
		if edge.Marker != "" {
			reachable, err := evaluateMarker(edge.Marker, edgeEnv)
			if err != nil {
				w.skipped++
			} else if !reachable {
				continue
			}
		}
		var target *lockPackage
		if edge.Version != "" {
			// 分叉边指定了精确版本时严禁回退同名包，避免误取另一平台的版本。
			target = w.index.byNameVer[edge.Name+"\x00"+edge.Version]
			if target == nil {
				w.missing = append(w.missing, edge.Name+"=="+edge.Version)
				continue
			}
		} else {
			target = w.index.byName[edge.Name]
			if target == nil {
				// 根包不会被依赖；指向锁外的名字按不可达处理。
				continue
			}
		}
		w.reached[target] = struct{}{}
		w.visit(target, "", target.Dependencies)
		for _, requestedExtra := range edge.Extra {
			w.visit(target, requestedExtra, target.OptionalDependencies[requestedExtra])
		}
	}
}

func (w *lockWalker) reachedPackages() []*lockPackage {
	out := make([]*lockPackage, 0, len(w.reached))
	for entry := range w.reached {
		out = append(out, entry)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].Version < out[j].Version
	})
	return out
}

func selectArtifactFor(entry *lockPackage, pythonVersion PythonVersion, target wheelTarget) (LockArtifact, bool, error) {
	bestScore := 0
	var best *lockArtifactEntry
	tied := false
	for index := range entry.Wheels {
		wheel := &entry.Wheels[index]
		score := wheelScoreFor(artifactFileName(wheel.URL), pythonVersion, target)
		if score > bestScore {
			bestScore = score
			best = wheel
			tied = false
		} else if score == bestScore && score > 0 && *wheel != *best {
			tied = true
		}
	}
	if target.goos == "darwin" && tied {
		return LockArtifact{}, false, fmt.Errorf("%w: ambiguous macos wheel for %s", errLockPlan, entry.Name)
	}
	if best == nil {
		if entry.Sdist == nil || entry.Sdist.URL == "" {
			return LockArtifact{}, false, nil
		}
		best = entry.Sdist
	}
	artifact, err := toLockArtifact(entry.Name, best)
	if err != nil {
		return LockArtifact{}, false, err
	}
	return artifact, true, nil
}

func artifactFileName(rawURL string) string {
	if index := strings.LastIndexByte(rawURL, '/'); index >= 0 {
		return rawURL[index+1:]
	}
	return rawURL
}

func wheelScoreFor(fileName string, pythonVersion PythonVersion, target wheelTarget) int {
	if !strings.HasSuffix(fileName, ".whl") {
		return 0
	}
	parts := strings.Split(strings.TrimSuffix(fileName, ".whl"), "-")
	if len(parts) < 5 {
		return 0
	}
	pythonTags := strings.Split(parts[len(parts)-3], ".")
	abiTags := strings.Split(parts[len(parts)-2], ".")
	platformTags := strings.Split(parts[len(parts)-1], ".")

	platformScore := 0
	for _, tag := range platformTags {
		switch tag {
		case "win_amd64":
			if target.goos == "windows" && target.goarch == "amd64" {
				platformScore = max(platformScore, 2)
			}
		default:
			if target.goos == "linux" {
				platformScore = max(platformScore, linuxWheelPlatformScore(tag, target.goarch))
			} else if target.goos == "darwin" {
				platformScore = max(platformScore, macOSWheelPlatformScore(tag, target))
			}
		case "any":
			platformScore = max(platformScore, 1)
		}
	}
	if platformScore == 0 {
		return 0
	}
	cpython := fmt.Sprintf("cp%d%d", pythonVersion.Major, pythonVersion.Minor)
	abiScore := 0
	for _, tag := range abiTags {
		switch tag {
		case cpython:
			abiScore = max(abiScore, 3)
		case "abi3":
			abiScore = max(abiScore, 2)
		case "none":
			abiScore = max(abiScore, 1)
		}
	}
	if abiScore == 0 {
		return 0
	}
	pythonScore := 0
	for _, tag := range pythonTags {
		switch {
		case tag == cpython, tag == fmt.Sprintf("py%d%d", pythonVersion.Major, pythonVersion.Minor):
			pythonScore = max(pythonScore, 2)
		case tag == fmt.Sprintf("py%d", pythonVersion.Major):
			pythonScore = max(pythonScore, 1)
		case strings.HasPrefix(tag, "cp") && abiScore == 2:
			// abi3 wheel 的 python tag 是最低支持版本（cp37-abi3），只要不高于当前版本即可。
			if minor, ok := cpythonMinor(tag); ok && minor <= pythonVersion.Minor {
				pythonScore = max(pythonScore, 1)
			}
		}
	}
	if pythonScore == 0 {
		return 0
	}
	if target.goos == "linux" {
		return abiScore*10000 + pythonScore*1000 + platformScore
	}
	if target.goos == "darwin" {
		return abiScore*1000000 + pythonScore*100000 + platformScore
	}
	return platformScore*100 + abiScore*10 + pythonScore
}

func cpythonMinor(tag string) (int, bool) {
	digits := strings.TrimPrefix(tag, "cp")
	if len(digits) < 2 || digits[0] != '3' {
		return 0, false
	}
	minor := 0
	for _, character := range digits[1:] {
		if character < '0' || character > '9' {
			return 0, false
		}
		minor = minor*10 + int(character-'0')
	}
	return minor, true
}

func toLockArtifact(name string, entry *lockArtifactEntry) (LockArtifact, error) {
	parsed, err := url.Parse(entry.URL)
	if err != nil || parsed.Host != officialArtifactHost || !strings.HasPrefix(parsed.Path, "/packages/") {
		return LockArtifact{}, fmt.Errorf("%w: artifact url %q is not an official pypi url", errLockPlan, entry.URL)
	}
	digest, ok := strings.CutPrefix(entry.Hash, "sha256:")
	if !ok || len(digest) != 64 {
		return LockArtifact{}, fmt.Errorf("%w: artifact %q has no sha256", errLockPlan, entry.URL)
	}
	if entry.Size <= 0 {
		return LockArtifact{}, fmt.Errorf("%w: artifact %q has no size", errLockPlan, entry.URL)
	}
	return LockArtifact{
		Package: name,
		Path:    strings.TrimPrefix(parsed.Path, "/packages/"),
		Size:    entry.Size,
		SHA256:  strings.ToLower(digest),
	}, nil
}

// linuxWheelPlatformScore 使用本轮唯一支持的 Ubuntu 24.04 glibc 2.39 基线。
// 兼容标签按 glibc 下限从高到低排序，原生 linux 标签排在 manylinux 之后。
func linuxWheelPlatformScore(tag, goarch string) int {
	arch := "x86_64"
	minimum := 5
	if goarch == "arm64" {
		arch = "aarch64"
		minimum = 17
	} else if goarch != "amd64" {
		return 0
	}
	if tag == "linux_"+arch {
		return 2
	}
	if !strings.HasSuffix(tag, "_"+arch) {
		return 0
	}
	base := strings.TrimSuffix(tag, "_"+arch)
	minor := 0
	switch base {
	case "manylinux1":
		if goarch == "amd64" {
			minor = 5
		}
	case "manylinux2010":
		if goarch == "amd64" {
			minor = 12
		}
	case "manylinux2014":
		minor = 17
	default:
		parts := strings.Split(strings.TrimPrefix(base, "manylinux_"), "_")
		if !strings.HasPrefix(base, "manylinux_") || len(parts) != 2 || parts[0] != "2" {
			return 0
		}
		parsed, err := strconv.Atoi(parts[1])
		if err != nil {
			return 0
		}
		minor = parsed
	}
	if minor < minimum || minor > 39 {
		return 0
	}
	return 100 + minor
}

func matchesMacOSWheel(tag string, target wheelTarget) bool {
	return macOSWheelPlatformScore(tag, target) > 0
}

// macOSWheelPlatformScore 对齐 uv 0.12.3 的 macOS 标签优先级：部署版本高者优先，
// 同部署版本下再按原生架构 > universal2 > 旧版通用架构排序。
func macOSWheelPlatformScore(tag string, target wheelTarget) int {
	parts := strings.SplitN(tag, "_", 4)
	if len(parts) != 4 || parts[0] != "macosx" {
		return 0
	}
	minimum := parseMacOSVersion(parts[1], parts[2])
	if minimum.major < 10 || minimum.major > target.macOS.major ||
		minimum.major >= 11 && minimum.minor != 0 ||
		minimum.major == target.macOS.major && minimum.minor > target.macOS.minor {
		return 0
	}
	versionScore := min(int(minimum.major), 99)*100 + min(int(minimum.minor), 99)
	archRank := 0
	switch target.goarch {
	case "arm64":
		if minimum.major >= 11 && parts[3] == "arm64" {
			archRank = 3
		} else if parts[3] == "universal2" {
			archRank = 2
		}
	case "amd64":
		switch parts[3] {
		case "x86_64":
			archRank = 3
		case "universal2":
			archRank = 2
		case "intel", "universal", "fat3", "fat64":
			archRank = 1
		}
	}
	if archRank == 0 {
		return 0
	}
	return versionScore*10 + archRank
}

func parseMacOSVersion(majorPart, minorPart string) macOSVersion {
	major, majorErr := strconv.ParseUint(majorPart, 10, 16)
	minor, minorErr := strconv.ParseUint(minorPart, 10, 16)
	if majorErr != nil || minorErr != nil {
		return macOSVersion{}
	}
	return macOSVersion{major: uint16(major), minor: uint16(minor)}
}
