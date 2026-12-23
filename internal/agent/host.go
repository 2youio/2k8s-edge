package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

// runner runs a command and returns its output; nil runs it on the host.
type runner func(ctx context.Context, name string, args ...string) (string, error)

func (r runner) run(ctx context.Context, name string, args ...string) (string, error) {
	if r != nil {
		return r(ctx, name, args...)
	}
	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	if err != nil {
		err = fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, brief(strings.TrimSpace(string(out)), 1000))
	}
	return string(out), err
}

// brief leaves out the middle of a long text, for conditions and logs.
func brief(s string, most int) string {
	valid := func(s string) string { return strings.ToValidUTF8(s, "") }
	if len(s) <= most {
		return valid(s)
	}
	return valid(s[:most/2]) + " … " + valid(s[len(s)-most/2:])
}

// Systemctl is Systemd through systemctl and systemd-run.
type Systemctl struct{ Run runner }

// Restart implements Systemd.
func (s Systemctl) Restart(ctx context.Context, unit string) error {
	s.resetFailed(ctx, unit)
	_, err := s.Run.run(ctx, "systemctl", "restart", unit)
	return err
}

// RestartSoon implements Systemd. systemctl is a process of the unit too, so the stop it has asked for
// may end it before it returns: that is no error, and neither is the end of ctx by that stop.
func (s Systemctl) RestartSoon(ctx context.Context, unit string) error {
	s.resetFailed(ctx, unit)
	if ctx.Err() != nil { // someone else stops the unit: a restart would undo that
		return ctx.Err()
	}
	_, err := s.Run.run(context.WithoutCancel(ctx), "systemctl", "restart", "--no-block", unit)
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() && status.Signal() == syscall.SIGTERM {
			return nil
		}
	}
	return err
}

// resetFailed lets a unit that hit its start limit start again.
func (s Systemctl) resetFailed(ctx context.Context, unit string) {
	_, _ = s.Run.run(ctx, "systemctl", "reset-failed", unit)
}

// Failed implements Systemd.
func (s Systemctl) Failed(ctx context.Context, unit string) (bool, error) {
	out, err := s.Run.run(ctx, "systemctl", "show", "--property=ActiveState", "--value", unit)
	return strings.TrimSpace(out) == "failed", err
}

// RunAfter implements Systemd.
func (s Systemctl) RunAfter(ctx context.Context, name string, after time.Duration, argv ...string) error {
	if err := s.Cancel(ctx, name); err != nil {
		return err
	}
	args := []string{"--unit=" + name, fmt.Sprintf("--on-active=%ds", int(after.Seconds())),
		"--timer-property=AccuracySec=1s", "--collect", "--"}
	_, err := s.Run.run(ctx, "systemd-run", append(args, argv...)...)
	return err
}

// Reload implements Systemd.
func (s Systemctl) Reload(ctx context.Context) error {
	_, err := s.Run.run(ctx, "systemctl", "daemon-reload")
	return err
}

// Cancel implements Systemd.
func (s Systemctl) Cancel(ctx context.Context, name string) error {
	out, err := s.Run.run(ctx, "systemctl", "stop", name+".timer")
	if err != nil && strings.Contains(out, "not loaded") {
		return nil
	}
	return err
}

const healthTimeout = 5 * time.Second

// HTTPHealth checks components by a GET that must answer 200.
type HTTPHealth struct {
	Client *http.Client
	URLs   map[Component]string
}

// Healthy implements Health.
func (h HTTPHealth) Healthy(ctx context.Context, c Component) error {
	url, ok := h.URLs[c]
	if !ok {
		return fmt.Errorf("no health URL for %s", c)
	}
	ctx, cancel := context.WithTimeout(ctx, healthTimeout) // a hung component is not healthy
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := h.Client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 200))
		return fmt.Errorf("%s: %s: %s", url, resp.Status, strings.TrimSpace(string(b)))
	}
	return nil
}
