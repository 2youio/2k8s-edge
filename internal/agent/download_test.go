package agent

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
)

func TestDownloadABuild(t *testing.T) {
	kubeAPI := []byte("2k8s-kube-api 0.9.0")
	sums := binarySum + "  kubelet-v1.34.2-linux-arm64\n" + sum(kubeAPI) + "  2k8s-kube-api-0.9.0-linux-arm64\n"
	for name, c := range map[string]struct{ sums, kubeAPI, want string }{
		"good":      {sums, "0.9.0", ""},
		"wrong sum": {strings.Replace(sums, sum(kubeAPI), binarySum, 1), "0.9.0", "sha256 is"},
		"no sum":    {sums, "0.9.1", "no sum for 2k8s-kube-api-0.9.1-linux-arm64"},
		"bad sums":  {"x", "0.9.0", "the build's sums"},
	} {
		t.Run(name, func(t *testing.T) {
			m := newMirror(t)
			m.files["/v0.9.0/2k8s-kube-api-0.9.0-linux-arm64"] = kubeAPI
			dir := t.TempDir()
			err := Download(t.Context(), dir, c.sums, m.releases(t, nil), edgev1.Versions{Kubelet: "v1.34.2", KubeAPI: c.kubeAPI})
			if c.want != "" {
				if err == nil || !strings.Contains(err.Error(), c.want) {
					t.Errorf("%v, want %q", err, c.want)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			for f, want := range map[string][]byte{"kubelet-v1.34.2": binary, "2k8s-kube-api-0.9.0": kubeAPI} {
				path := filepath.Join(dir, "bin", f)
				if b, err := os.ReadFile(path); err != nil || !bytes.Equal(b, want) {
					t.Errorf("%s: %v", f, err)
				}
				if st, err := os.Stat(path); err != nil || st.Mode()&0o111 == 0 {
					t.Errorf("%s cannot be run", f)
				}
			}
		})
	}
}
