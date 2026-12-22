package atomicfile

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWrite(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a")
	for _, s := range []string{"longer", "new"} {
		if err := Write(path, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
		if b, _ := os.ReadFile(path); string(b) != s {
			t.Fatalf("%q", b)
		}
	}
	if st, _ := os.Stat(path); st.Mode() != 0o644 {
		t.Errorf("mode %s", st.Mode())
	}
	if l, _ := os.ReadDir(dir); len(l) != 1 {
		t.Errorf("left %v", l)
	}
}

// An error that names a random file would make each retry look new.
func TestWriteErrorsAreStable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gone", "file")
	a, b := Write(path, nil, 0o600), Write(path, nil, 0o600)
	if !errors.Is(a, os.ErrNotExist) || a.Error() != b.Error() || !strings.Contains(a.Error(), path) {
		t.Fatalf("%v, then %v", a, b)
	}
}
