package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
)

// Download puts the binaries of a build into dir/bin, as <component>-<version>, on a host that
// has no agent yet. The sums are the build's from the ConfigMap ArtifactsName.
func Download(ctx context.Context, dir, sums string, r *Releases, v edgev1.Versions) error {
	a := &Agent{Dir: dir}
	for _, art := range []Artifact{{Kubelet, v.Kubelet}, {KubeAPI, v.KubeAPI}} {
		sum, err := r.sumOf(sums, art)
		if err != nil {
			return fmt.Errorf("the build's sums: %w", err)
		}
		path := a.path(art.Component, art.Version)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		if err := install(ctx, r, path, sum, art); err != nil {
			return err
		}
	}
	return nil
}
