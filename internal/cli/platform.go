package cli

import "github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol"

// platformCommandError 在调用业务工厂前检查平台与该命令的能力边界。
func platformCommandError(goos, goarch, command string, stage protocol.Stage) error {
	if goos == "windows" || goos == "linux" || command == "version" {
		return nil
	}
	if goos == "darwin" && (goarch == "arm64" || goarch == "amd64") {
		switch command {
		case "workspace check", "mirror resolve", "mirror probe", "mirror report":
			return nil
		case "doctor", "workspace check --remote", "workspace stage", "workspace sync",
			"environment check", "environment ensure", "environment repair", "backend supervise", "backend supervise development",
			"dependencies check", "dependencies sync", "dependencies rebuild", "bootstrap", "repair", "cleanup":
			return nil
		}
	}
	return &commandError{
		code:    protocol.CodeUnsupportedMode,
		stage:   stage,
		message: "当前平台的运行时能力尚未完成原生验收",
		details: map[string]any{"platform": goos, "reason": "platform_not_validated"},
	}
}
