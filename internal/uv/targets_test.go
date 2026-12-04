package uv

import "testing"

func TestPOSIXAssets_TargetMatrix(t *testing.T) {
	for _, tc := range []struct{ os, arch, name, hash string }{
		{"linux", "amd64", "uv-x86_64-unknown-linux-gnu.tar.gz", "600cf9a742aca00d292673b16b5acffaa7b8c269a364ad0c2e79498dcb1fe101"},
		{"linux", "arm64", "uv-aarch64-unknown-linux-gnu.tar.gz", "bb66cb52e7b1823aed1183630d8d8e5c958840d584a4c55ec10a4cfc168dcca2"},
	} {
		t.Run(tc.os+"/"+tc.arch, func(t *testing.T) {
			artifact, err := ArtifactFor(tc.os, tc.arch)
			if err != nil || artifact.Name != tc.name || artifact.SHA256 != tc.hash {
				t.Fatalf("got %+v %v, want %s %s", artifact, err, tc.name, tc.hash)
			}
		})
	}
	if _, err := ArtifactFor("linux", "386"); err == nil {
		t.Fatal("got unsupported target, want error")
	}
}
