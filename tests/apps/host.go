package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// commander runs a program of this host. Tests have their own.
type commander func(ctx context.Context, stdout, stderr io.Writer, name string, args ...string) error

func command(ctx context.Context, stdout, stderr io.Writer, name string, args ...string) error {
	c := exec.CommandContext(ctx, name, args...)
	c.Stdout, c.Stderr = stdout, stderr
	c.Cancel = func() error { return c.Process.Signal(os.Interrupt) }
	c.WaitDelay = 20 * time.Second
	return c.Run()
}

// box runs scripts in containers on this host, so that it needs nothing but Docker.
type box struct {
	command    commander
	kubeconfig string // a file with one context
	results    string // the run's directory
	cache      string // kept from run to run
	id         string
	log        io.Writer
}

// labelRun is on the containers of a run.
const labelRun = "apps.2you.io/run"

// script is what to run: a file of the app or the runner, in an image.
type script struct {
	app   *app
	image string
	path  string // in the container
	args  []string
	env   map[string]string
	limit time.Duration
}

// run runs a script with the rights of the kubeconfig, and keeps its output in the log of the run.
func (b *box) run(ctx context.Context, s script) error {
	ctx, cancel := context.WithTimeoutCause(ctx, s.limit, fmt.Errorf("%s: not done after %s", s.path, s.limit))
	defer cancel()
	dir, err := filepath.Abs(s.app.dir)
	if err != nil {
		return err
	}
	name := "apps-" + b.id + "-" + strings.TrimSuffix(filepath.Base(s.path), ".sh")
	args := []string{"run", "--rm", "--name", name, "--network", "host", "--label", labelRun + "=" + b.id,
		"-v", b.kubeconfig + ":/kube/config:ro", "-e", "KUBECONFIG=/kube/config",
		"-v", dir + ":/app:ro", "-v", b.scripts() + ":/runner:ro", "-v", b.results + ":/results", "-v", b.cache + ":/cache",
		"-e", "NS=" + s.app.Namespace, "-e", "VERSION=" + s.app.Version, "-e", "COMMIT=" + s.app.Source.Commit, "-e", "REPO=" + s.app.Source.Repo}
	if common := filepath.Join(dir, "..", "..", commonDir); isDir(common) {
		args = append(args, "-v", common+":/"+commonDir+":ro")
	}
	var images []string
	for _, name := range s.app.nodeImages() {
		images = append(images, localImage(name))
	}
	args = append(args, "-e", "IMAGES="+strings.Join(images, " "))
	for k, v := range s.env {
		if v != "" {
			args = append(args, "-e", k+"="+v)
		}
	}
	args = append(append(args, "--entrypoint", "sh", s.image, s.path), s.args...)
	fmt.Fprintf(b.log, "\n=== %s %s %s\n", time.Now().UTC().Format(time.TimeOnly), s.path, strings.Join(s.args, " "))
	var tail tailWriter
	out := io.MultiWriter(b.log, &tail)
	err = b.command(ctx, out, out, "docker", args...)
	if ctx.Err() != nil {
		// The client is gone, the container may not be.
		_ = b.command(context.WithoutCancel(ctx), io.Discard, io.Discard, "docker", "rm", "-f", name)
		return context.Cause(ctx)
	}
	if err != nil {
		return fmt.Errorf("%s %s: %w: %s", s.path, strings.Join(s.args, " "), err, tail.last())
	}
	return nil
}

// stop removes the containers that a killed run has left.
func (b *box) stop(ctx context.Context) error {
	var ids strings.Builder
	if err := b.command(ctx, &ids, b.log, "docker", "ps", "-aq", "--filter", "label="+labelRun+"="+b.id); err != nil || ids.Len() == 0 {
		return err
	}
	return b.command(ctx, b.log, b.log, "docker", append([]string{"rm", "-f"}, strings.Fields(ids.String())...)...)
}

// close removes the kubeconfig.
func (b *box) close() { _ = os.RemoveAll(filepath.Dir(b.kubeconfig)) }

// scripts is where the run has the runner's own scripts.
func (b *box) scripts() string { return filepath.Join(b.results, "scripts") }

func isDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// localImage is the reference of an image that is built here. Its tag is not latest, so that nodes do not pull it.
func localImage(name string) string { return "2k8s-edge-apps-" + name + ":local" }

// load builds an image for the app's commit, and loads it onto nodes.
func (b *box) load(ctx context.Context, l *link, a *app, name string, nodes []string) error {
	tag, err := b.image(ctx, a, name)
	if err != nil {
		return err
	}
	killed, _ := filepath.Glob(filepath.Join(b.cache, "image-*")) // what a killed run has left
	for _, d := range killed {
		if info, err := os.Stat(d); err == nil && time.Since(info.ModTime()) > 24*time.Hour {
			_ = os.RemoveAll(d)
		}
	}
	dir, err := os.MkdirTemp(b.cache, "image-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	file := filepath.Join(dir, "image.tar")
	if err = b.command(ctx, b.log, b.log, "docker", "save", "-o", file, tag); err != nil {
		return fmt.Errorf("save the image %s: %w", tag, err)
	}
	for _, n := range nodes { // one after another: they may share a slow way
		if err = l.do(ctx, "load", n, file); err != nil {
			return err
		}
	}
	return nil
}

// image returns the reference of an image, and builds one of the directory images.
func (b *box) image(ctx context.Context, a *app, name string) (string, error) {
	dir, ok := a.imageDir(name)
	if !ok {
		return name, nil
	}
	tag := localImage(name)
	var tail tailWriter
	out := io.MultiWriter(b.log, &tail)
	if err := b.command(ctx, out, out, "docker", "build", "--network", "host", "-t", tag,
		"--build-arg", "REPO="+a.Source.Repo, "--build-arg", "COMMIT="+a.Source.Commit, "--build-arg", "VERSION="+a.Version, dir); err != nil {
		return "", fmt.Errorf("build the image %s: %w: %s", name, err, tail.last())
	}
	return tag, nil
}

// tailWriter keeps the end of an output, for a message.
type tailWriter struct{ data []byte }

func (t *tailWriter) Write(p []byte) (int, error) {
	t.data = append(t.data, p...)
	if len(t.data) > 4096 {
		t.data = slices.Clone(t.data[len(t.data)-2048:])
	}
	return len(p), nil
}

// last is the last lines that say something.
func (t *tailWriter) last() string {
	lines := strings.Split(strings.TrimSpace(strings.ToValidUTF8(string(t.data), "")), "\n")
	return strings.Join(lines[max(0, len(lines)-3):], " | ")
}

// link breaks the way between the core and the edge, and acts on the hosts of the nodes: the program of -link.
type link struct {
	command commander
	program string
	log     io.Writer
}

// linkLimit is for one call, such as the restart of a host.
const linkLimit = 10 * time.Minute

var errNoLink = errors.New("not told how to cut the link: no -link")

func (l *link) do(ctx context.Context, args ...string) error {
	ctx, cancel := context.WithTimeoutCause(ctx, linkLimit, fmt.Errorf("link %s: not done after %s", args[0], linkLimit))
	defer cancel()
	if l.program == "" {
		return errNoLink
	}
	fmt.Fprintf(l.log, "\n=== %s link %s\n", time.Now().UTC().Format(time.TimeOnly), strings.Join(args, " "))
	var tail tailWriter
	out := io.MultiWriter(l.log, &tail)
	if err := l.command(ctx, out, out, l.program, args...); ctx.Err() != nil {
		return context.Cause(ctx)
	} else if err != nil {
		return fmt.Errorf("link %s: %w: %s", strings.Join(args, " "), err, tail.last())
	}
	return nil
}

// crictl runs crictl on a node, without a line in the log: it is asked again and again.
func (l *link) crictl(ctx context.Context, node string, args ...string) (string, error) {
	var out strings.Builder
	var tail tailWriter
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := l.command(ctx, &out, &tail, l.program, append([]string{"crictl", node}, args...)...); err != nil {
		return out.String(), fmt.Errorf("crictl %s on %s: %w: %s", args[0], node, err, tail.last())
	}
	return out.String(), nil
}
