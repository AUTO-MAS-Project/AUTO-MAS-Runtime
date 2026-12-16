package uv

import (
	"context"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/filesystem"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/gitrepo"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/mirror"
)

type startupEnvironment interface {
	PreparePython(context.Context, PythonRequest) (PythonResult, error)
	SyncDependencies(context.Context, DependenciesRequest) (DependenciesResult, error)
}

// PrepareStartupTools 在主根复用受管解释器、下载缓存和镜像策略，只向候选 tools 安装启动组。
func PrepareStartupTools(ctx context.Context, layout *config.Layout, service startupEnvironment, id, commit string, policy mirror.Policy, line LineFunc) error {
	repo, err := layout.CandidateRepoDir(id)
	if err != nil {
		return err
	}
	if err = gitrepo.VerifyTrackedCheckout(ctx, layout, repo, commit); err != nil {
		return err
	}
	tools, err := layout.CandidateToolsDir(id)
	if err != nil {
		return err
	}
	dir, err := filesystem.EnsureManagedDirectory(ctx, layout, tools)
	if err != nil {
		return err
	}
	if err = dir.Close(); err != nil {
		return err
	}
	py, err := service.PreparePython(ctx, PythonRequest{
		ProjectDir: repo, ProjectEnvDir: tools, PythonInstallDir: layout.PythonDir(), CacheDir: layout.UVCacheDir(),
		Commit: commit, MirrorPolicy: policy, Line: line,
	})
	if err != nil {
		return err
	}
	_, err = service.SyncDependencies(ctx, DependenciesRequest{
		OperationID: id, ProjectDir: repo, ProjectEnvDir: tools, PythonVersion: py.Spec.Version.String(),
		Commit: commit, MirrorPolicy: policy, Line: line, frozen: true, startupOnly: true,
	})
	return err
}
