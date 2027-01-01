package cli

import (
	"slices"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol"
)

func platformCommands() []string {
	return []string{
		"backend supervise", "bootstrap", "candidate prepare", "candidate solve", "candidate verify", "cleanup",
		"dependencies check", "dependencies rebuild", "dependencies sync",
		"doctor", "environment check", "environment ensure", "environment repair",
		"mirror probe", "mirror report", "mirror resolve",
		"operation backup-quiescent", "operation baseline-digest", "operation discard-candidate", "operation identity", "operation latest-backup", "operation lease", "operation prune-backups", "operation recover", "operation restore-backup", "operation settle", "operation swap", "operation verify-takeover",
		"repair", "version", "workspace check", "workspace stage", "workspace sync",
	}
}

func TestPlatformCommandRegistry(t *testing.T) {
	var registered []string
	var visit func(*cobra.Command)
	visit = func(parent *cobra.Command) {
		for _, child := range parent.Commands() {
			if child.Hidden {
				continue
			}
			if child.Runnable() {
				_, path, _ := strings.Cut(child.CommandPath(), " ")
				registered = append(registered, path)
			}
			visit(child)
		}
	}
	visit(newRoot(&deps{}))
	slices.Sort(registered)
	if want := platformCommands(); !slices.Equal(registered, want) {
		t.Fatalf("registered platform commands = %v, want %v", registered, want)
	}
}

func TestPlatformCommandError(t *testing.T) {
	for _, goos := range []string{"windows", "darwin", "linux", "freebsd"} {
		for _, arch := range []string{"arm64", "amd64", "386"} {
			for _, command := range append(platformCommands(), "workspace check --remote", "backend supervise development") {
				t.Run(goos+"/"+arch+"/"+command, func(t *testing.T) {
					err := platformCommandError(goos, arch, command, protocol.StageBootstrap)
					darwinSupported := goos == "darwin" && (arch == "arm64" || arch == "amd64") &&
						!strings.HasPrefix(command, "candidate ") && !strings.HasPrefix(command, "operation ")
					if goos == "windows" || goos == "linux" || command == "version" || darwinSupported {
						if err != nil {
							t.Fatalf("got %v, want nil", err)
						}
						return
					}
					failure, ok := err.(operationError)
					if !ok || failure.Code() != protocol.CodeUnsupportedMode || failure.Stage() != protocol.StageBootstrap {
						t.Fatalf("got %v, want UNSUPPORTED_MODE at bootstrap", err)
					}
				})
			}
		}
	}
}
