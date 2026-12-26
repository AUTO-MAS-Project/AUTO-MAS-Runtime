package uv

import (
	"os"
	"strings"
	"testing"

	"github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/mirror"
)

func TestDependencies_DarwinUnresolvedPlanSkipsRelay(t *testing.T) {
	for _, tc := range []struct {
		name, previous, want string
		rewritten            bool
	}{
		{"first run", "", "pypi", false},
		{"remembered mirror", "aliyun", "aliyun", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			factory := &fakeRelayFactory{session: &fakeRelaySession{baseURL: "http://127.0.0.1:39170"}}
			fixture := newRelayFixture(t, factory)
			locked := strings.ReplaceAll(mirrorTestLock, "py3-none-any.whl", "cp312-cp312-macosx_99_0_universal2.whl")
			if err := os.WriteFile(fixture.layout.UVLockFile(), []byte(locked), 0o600); err != nil {
				t.Fatal(err)
			}
			if tc.previous != "" {
				(mirror.PackageHistory{Layout: fixture.layout}).Remember(t.Context(), tc.previous, "")
			}
			result, err := fixture.service.Sync(t.Context(), fixture.request(t, mirror.PolicySpec{}))
			if err != nil || factory.starts != 0 || result.Source != tc.want || result.LockRewritten != tc.rewritten || result.Relay != nil {
				t.Fatalf("result = %+v, relay starts = %d, error = %v, want direct rotation", result, factory.starts, err)
			}
			original, err := os.ReadFile(fixture.layout.UVLockFile())
			if err != nil || string(original) != locked {
				t.Fatalf("locked input changed during fallback, read error = %v", err)
			}
			fixture.assertNoStagingLeftovers(t)
		})
	}
}
