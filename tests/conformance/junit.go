package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/2youio/2k8s-edge/tests/internal/results"
	"github.com/2youio/2k8s-edge/tests/internal/target"
)

// run is a finished run, as read from its directory.
type run struct {
	meta
	dir string
	// results holds every test of the suite by its full name, also those the profile left out.
	results map[string]results.Result
	// broken are failures of the suite's own steps, before and after the tests.
	broken []string
	// chosen reports whether the profile has a test.
	chosen func(test string) bool
}

func loadRun(dir string) (*run, error) {
	r := &run{dir: dir}
	data, err := os.ReadFile(filepath.Join(dir, metaFile))
	if err != nil {
		return nil, err
	}
	if err = json.Unmarshal(data, &r.meta); err != nil {
		return nil, fmt.Errorf("%s: %w", filepath.Join(dir, metaFile), err)
	}
	if r.chosen, err = selector(r.Focus, r.Skip); err != nil {
		return nil, fmt.Errorf("%s: %w", filepath.Join(dir, metaFile), err)
	}
	data, err = os.ReadFile(filepath.Join(dir, junitFile))
	if errors.Is(err, fs.ErrNotExist) {
		return r, nil // the suite did not get as far as its results
	}
	if err != nil {
		return nil, err
	}
	if r.results, r.broken, err = results.Tests(data); err != nil {
		return nil, fmt.Errorf("%s: %w", filepath.Join(dir, junitFile), err)
	}
	return r, nil
}

// title names a run in a comparison.
func (r *run) title() string {
	t := string(r.Target)
	if r.Target == target.Edge && !r.SiteLocal {
		t += ", site-local off"
	}
	if r.AutonomySeconds != nil {
		t += fmt.Sprintf(", autonomy %d s", *r.AutonomySeconds)
	}
	return t + ", " + r.Started.Format("2006-01-02 15:04")
}
