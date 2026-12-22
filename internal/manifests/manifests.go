// Package manifests makes the manifests of a release from deploy/.
package manifests

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"sigs.k8s.io/kustomize/api/krusty"
	"sigs.k8s.io/kustomize/kyaml/filesys"
)

// hubImage is the placeholder of 2k8s-hub's image in deploy/.
const hubImage = "image: 2k8s-hub\n"

// Presets returns the directories in deploy/presets.
func Presets(deploy string) ([]string, error) {
	dirs, err := os.ReadDir(filepath.Join(deploy, "presets"))
	var names []string
	for _, d := range dirs {
		names = append(names, d.Name())
	}
	return names, err
}

// Render builds a kustomization in deploy/, in the order in which it can be applied: Namespaces
// and CRDs first, as kubectl does it.
func Render(deploy, dir string) ([]byte, error) {
	opts := krusty.MakeDefaultOptions()
	opts.Reorder = krusty.ReorderOptionLegacy
	res, err := krusty.MakeKustomizer(opts).Run(filesys.MakeFsOnDisk(), filepath.Join(deploy, dir))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", dir, err)
	}
	return res.AsYaml()
}

// Write writes a release's manifests into the directory out: one file per preset, the
// DaemonSets of the edge, what conversions from KubeEdge need, and what a host needs to join.
func Write(deploy, out, version, image string) error {
	presets, err := Presets(deploy)
	if err != nil {
		return err
	}
	dirs := map[string]string{"2k8s-edge-daemonsets.yaml": "edge", "2k8s-edge-kubeedge.yaml": "kubeedge"}
	for _, p := range presets {
		dirs["2k8s-edge-"+p+".yaml"] = "presets/" + p
	}
	for file, dir := range dirs {
		b, err := Render(deploy, dir)
		if err != nil {
			return err
		}
		b = bytes.ReplaceAll(b, []byte(hubImage), []byte("image: "+image+"\n"))
		if err := os.WriteFile(filepath.Join(out, file), b, 0o644); err != nil {
			return err
		}
	}
	name := "2k8s-edge-deploy-" + version
	b, err := archive(os.DirFS(deploy), name)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(out, name+".tar.gz"), b, 0o644)
}

// archive packs deploy/ without its tests, the same bytes every time.
func archive(deploy fs.FS, root string) ([]byte, error) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := fs.WalkDir(deploy, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || strings.HasSuffix(p, ".go") {
			return err
		}
		b, err := fs.ReadFile(deploy, p)
		if err != nil {
			return err
		}
		mode := int64(0o644)
		if strings.HasSuffix(p, ".sh") {
			mode = 0o755
		}
		if err := tw.WriteHeader(&tar.Header{Name: path.Join(root, p), Mode: mode, Size: int64(len(b))}); err != nil {
			return err
		}
		_, err = tw.Write(b)
		return err
	}); err != nil {
		return nil, err
	}
	if err := errors.Join(tw.Close(), gz.Close()); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
