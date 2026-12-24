package uv

import (
	"strings"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/mirror"
)

const (
	// officialIndexPrefix 是 uv.lock 中 registry 条目的官方索引前缀。
	officialIndexPrefix = "https://pypi.org/simple"
	// officialArtifactPrefix 是 uv.lock 中 sdist/wheel URL 的官方 artifact 前缀。
	officialArtifactPrefix = "https://files.pythonhosted.org/packages/"
)

// lockRewriteResult 保存改写后的锁文本与两处前缀各自的替换次数。
type lockRewriteResult struct {
	Lock      string
	Indexes   int
	Artifacts int
}

// Total 返回两处前缀的替换总次数。
func (r lockRewriteResult) Total() int {
	return r.Indexes + r.Artifacts
}

// rewriteLockfile 把锁文本中的官方前缀替换为镜像前缀；目标是回环中继时只替换 artifact 前缀。
//
// uv 按索引地址给缓存分目录，而中继端口每次不同：索引跟着改写就等于每次换一份空缓存，
// 因此经中继时 registry 保留官方地址，只作稳定的缓存身份（增补 2 C17 第 2 条）。
// uv 逐字比较这个身份，而候选锁可能带尾斜杠（随包求解输入如此），这里一并归一。
//
// 这是纯字符串前缀替换：不解析 TOML、不使用正则、不触碰 hash 与 size 字段。
// 锁内每个 artifact 的 sha256 因此逐字保留，由 uv 在 --frozen 安装时逐个校验——
// 镜像返回了不同的字节就会被拒装，Runtime 不需要再做额外校验。
//
// 用单遍 strings.Replacer 而不是两次 ReplaceAll：单遍扫描保证替换产生的文本
// 不会再被第二个模式命中，改写结果与两个模式的先后无关。
func rewriteLockfile(lock string, rewrite mirror.PackageIndexRewrite) lockRewriteResult {
	simpleBase := rewrite.SimpleBase()
	packagesBase := rewrite.PackagesBase()
	if simpleBase == "" || packagesBase == "" {
		return lockRewriteResult{Lock: lock}
	}
	if mirror.IsLoopbackBase(simpleBase) {
		replacer := strings.NewReplacer(
			officialArtifactPrefix, packagesBase,
			`"`+officialIndexPrefix+`/"`, `"`+officialIndexPrefix+`"`,
		)
		return lockRewriteResult{
			Lock:      replacer.Replace(lock),
			Artifacts: strings.Count(lock, officialArtifactPrefix),
		}
	}
	replacer := strings.NewReplacer(
		officialArtifactPrefix, packagesBase,
		officialIndexPrefix, simpleBase,
	)
	return lockRewriteResult{
		Lock:      replacer.Replace(lock),
		Indexes:   strings.Count(lock, officialIndexPrefix),
		Artifacts: strings.Count(lock, officialArtifactPrefix),
	}
}

// managedLockCopy 将内置镜像的临时锁还原为中继识别的前缀。只匹配目录中登记的索引，
// 不信任外部传入的镜像名称，不改写原生锁或来源证据。
func managedLockCopy(raw []byte, index string) ([]byte, bool) {
	index = strings.TrimRight(index, "/")
	if index == officialIndexPrefix {
		return raw, true
	}
	catalog, err := mirror.DefaultCatalog()
	if err != nil {
		return raw, false
	}
	for _, source := range catalog.Sources(mirror.KindPackageIndex) {
		rw, ok := source.PackageIndexRewrite()
		if !ok || index != rw.SimpleBase() || rw.PackagesBase() == "" {
			continue
		}
		replace := strings.NewReplacer(`"`+rw.PackagesBase(), `"`+officialArtifactPrefix, `"`+rw.SimpleBase()+`"`, `"`+officialIndexPrefix+`"`, `"`+rw.SimpleBase()+`/"`, `"`+officialIndexPrefix+`/"`)
		return []byte(replace.Replace(string(raw))), true
	}
	return raw, false
}
