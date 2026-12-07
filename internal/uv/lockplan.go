package uv

import (
	"errors"
	"fmt"
	"net/url"
	"runtime"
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
	Packages []lockPackage `toml:"package"`
}

type lockPackage struct {
	Name                 string                      `toml:"name"`
	Source               map[string]string           `toml:"source"`
	Dependencies         []lockDependency            `toml:"dependencies"`
	OptionalDependencies map[string][]lockDependency `toml:"optional-dependencies"`
	Sdist                *lockArtifactEntry          `toml:"sdist"`
	Wheels               []lockArtifactEntry         `toml:"wheels"`
}

type lockDependency struct {
	Name   string   `toml:"name"`
	Marker string   `toml:"marker"`
	Extra  []string `toml:"extra"`
}

type lockArtifactEntry struct {
	URL  string `toml:"url"`
	Hash string `toml:"hash"`
	Size int64  `toml:"size"`
}

type wheelTarget struct {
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
	target := wheelTarget{goos: runtime.GOOS, goarch: runtime.GOARCH}
	if target.goos == "darwin" {
		native, err := hostMacOSWheelTarget()
		if err != nil {
			return LockPlan{}, fmt.Errorf("%w: read macos target: %w", errLockPlan, err)
		}
		target = native
	}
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
	packages := make(map[string]*lockPackage, len(document.Packages))
	duplicateNames := make(map[string]struct{})
	var root *lockPackage
	for index := range document.Packages {
		entry := &document.Packages[index]
		if entry.Name == "" {
			return LockPlan{}, fmt.Errorf("%w: package without name", errLockPlan)
		}
		if isRootSource(entry.Source) {
			if root != nil {
				return LockPlan{}, fmt.Errorf("%w: multiple root packages", errLockPlan)
			}
			root = entry
			continue
		}
		if _, exists := packages[entry.Name]; !exists {
			packages[entry.Name] = entry
		} else if target.goos == "darwin" {
			duplicateNames[entry.Name] = struct{}{}
		}
	}
	if root == nil {
		return LockPlan{}, fmt.Errorf("%w: root package is missing", errLockPlan)
	}

	env := targetMarkerEnvironment(pythonVersion, target.goos, target.goarch)
	if target.kernelRelease != "" {
		env.values["platform_release"] = target.kernelRelease
	}
	if target.kernelVersion != "" {
		env.values["platform_version"] = target.kernelVersion
	}
	walker := &lockWalker{packages: packages, env: env, visited: make(map[string]map[string]struct{})}
	walker.visit(root, "", root.Dependencies)
	if target.goos == "darwin" && walker.skipped > 0 {
		return LockPlan{}, fmt.Errorf("%w: unresolved macos dependency markers", errLockPlan)
	}

	plan := LockPlan{Skipped: walker.skipped}
	names := make([]string, 0, len(walker.reached))
	for name := range walker.reached {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if _, duplicate := duplicateNames[name]; duplicate {
			return LockPlan{}, fmt.Errorf("%w: unresolved macos package revision for %s", errLockPlan, name)
		}
		entry := packages[name]
		artifact, ok, err := selectArtifactFor(entry, pythonVersion, target)
		if err != nil {
			return LockPlan{}, err
		}
		if !ok {
			if target.goos == "darwin" && len(entry.Wheels) != 0 {
				return LockPlan{}, fmt.Errorf("%w: no compatible macos artifact for %s", errLockPlan, name)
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

func isRootSource(source map[string]string) bool {
	for _, key := range []string{"virtual", "editable", "directory"} {
		if value, ok := source[key]; ok && value == "." {
			return true
		}
	}
	return false
}

// lockWalker 沿依赖边做可达性遍历；visited 以「包名 → 已展开的 extra 集合」记录，避免 extra 边被重复或遗漏。
type lockWalker struct {
	packages map[string]*lockPackage
	env      markerEnvironment
	reached  map[string]struct{}
	visited  map[string]map[string]struct{}
	skipped  int
}

func (w *lockWalker) visit(from *lockPackage, extra string, edges []lockDependency) {
	if w.reached == nil {
		w.reached = make(map[string]struct{})
	}
	key := extra
	if key == "" {
		key = "\x00"
	}
	expanded, ok := w.visited[from.Name]
	if !ok {
		expanded = make(map[string]struct{})
		w.visited[from.Name] = expanded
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
		target, exists := w.packages[edge.Name]
		if !exists {
			// 根包不会被依赖；指向锁外的名字说明锁本身有问题，按不可达处理。
			continue
		}
		w.reached[target.Name] = struct{}{}
		w.visit(target, "", target.Dependencies)
		for _, requestedExtra := range edge.Extra {
			w.visit(target, requestedExtra, target.OptionalDependencies[requestedExtra])
		}
	}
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
			} else if target.goos == "darwin" && matchesMacOSWheel(tag, target) {
				platformScore = max(platformScore, 2)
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
	parts := strings.SplitN(tag, "_", 4)
	if len(parts) != 4 || parts[0] != "macosx" {
		return false
	}
	minimum := parseMacOSVersion(parts[1], parts[2])
	if minimum.major < 10 || minimum.major > target.macOS.major ||
		minimum.major >= 11 && minimum.minor != 0 ||
		minimum.major == target.macOS.major && minimum.minor > target.macOS.minor {
		return false
	}
	switch target.goarch {
	case "arm64":
		return parts[3] == "universal2" || minimum.major >= 11 && parts[3] == "arm64"
	case "amd64":
		switch parts[3] {
		case "x86_64", "universal2", "intel", "universal", "fat3", "fat64":
			return true
		}
	}
	return false
}

func parseMacOSVersion(majorPart, minorPart string) macOSVersion {
	major, majorErr := strconv.ParseUint(majorPart, 10, 16)
	minor, minorErr := strconv.ParseUint(minorPart, 10, 16)
	if majorErr != nil || minorErr != nil {
		return macOSVersion{}
	}
	return macOSVersion{major: uint16(major), minor: uint16(minor)}
}
