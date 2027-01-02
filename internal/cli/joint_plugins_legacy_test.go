package cli

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/config"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/gitrepo"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/protocol"
	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/uv"
)

func TestLegacyMutationRejectsJointManagedEnvironment(t *testing.T) {
	for _, args := range [][]string{
		{"bootstrap", "--version", "v5.4.0", "--if-needed"},
		{"bootstrap", "--version", "v5.4.0", "--reuse-ready-environment"},
		{"dependencies", "sync"},
		{"dependencies", "rebuild"},
		{"repair"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			root := t.TempDir()
			layout, err := config.NewLayout(root, root)
			if err != nil {
				t.Fatal(err)
			}
			if err = os.MkdirAll(layout.VenvDir(), 0700); err != nil {
				t.Fatal(err)
			}
			if err = os.WriteFile(filepath.Join(layout.VenvDir(), uv.ManagedPluginsMarker), nil, 0600); err != nil {
				t.Fatal(err)
			}
			log := &m5TestLog{}
			env := &m5TestEnvironment{calls: &log.calls, dependencyCheckEnabled: true}
			store := &m5TestStateStore{calls: &log.calls, recordTransactions: true}
			workspace := &m5TestWorkspace{calls: &log.calls}
			var stdout, stderr bytes.Buffer
			code := Execute(t.Context(), append([]string{"--app-root", root, "--offline", "--output", "ndjson"}, args...), IO{In: strings.NewReader(""), Out: &stdout, Err: &stderr}, WithCWD(root),
				WithEnvironmentFactory(func(*config.Layout) (environmentService, error) { return env, nil }),
				WithWorkspaceFactory(func(*config.Layout) (workspaceService, error) { return workspace, nil }),
				WithEnvironmentStateStoreFactory(func(context.Context, *config.Layout, func() time.Time) (environmentStateStore, error) {
					return store, nil
				}),
				WithMutationCoordinatorFactory(func(context.Context, *config.Layout) (gitrepo.MutationCoordinator, error) {
					return &m5TestCoordinator{calls: &log.calls}, nil
				}),
				WithWorkspaceLoggerFactory(func(context.Context, *config.Layout, io.Writer, string, string, func() time.Time) (workspaceLogger, error) {
					return log, nil
				}))
			events := parseNDJSON(t, stdout.String())
			result := events[len(events)-1]
			details, _ := result.object["details"].(map[string]any)
			if code != protocol.ExitCodeInvalidArgument || eventString(result, "code") != string(protocol.CodeUnsupportedMode) || details["reason"] != "managed_plugin_environment" || result.object["retryable"] != false || result.object["success"] != false {
				t.Errorf("legacy command did not explicitly decline joint environment: code=%d result=%#v", code, result.object)
			}
			if got := strings.Join(log.calls, ","); got != "acquire,lease-close,coordinator-close,store-close" {
				t.Errorf("legacy command ran preparation or transaction: %s", got)
			}
			if len(store.writes) != 0 || store.transactionActive || store.removeCalls != 0 {
				t.Errorf("legacy command modified ready state/transaction: %#v", store)
			}
			marked, err := uv.HasManagedPluginsMarker(layout.VenvDir())
			if err != nil || !marked {
				t.Errorf("joint marker lost: %v %v", marked, err)
			}
		})
	}
}
