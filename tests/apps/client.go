package main

import (
	"context"
	"embed"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
	"k8s.io/utils/ptr"

	"github.com/2youio/2k8s-edge/tests/internal/target"
)

//go:embed scripts
var scripts embed.FS

const (
	clientName = "apps-client" // of the pods, with the node's name, and of all they need
	askName    = "client"      // the container with the app's client
	apiName    = "api"         // the container that asks the node's API
	curlImage  = "quay.io/curl/curl:8.24.0@sha256:7e4453d5b75226300a567e6b7b865d8c0da503d1550bbf5cd57849d69c8d9d4c"
	// deletedName is the ConfigMap that is deleted on the core during the outage.
	deletedName = "apps-deleted"
)

// writeScripts puts the runner's scripts where containers can read them.
func writeScripts(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	files, err := scripts.ReadDir("scripts")
	if err != nil {
		return err
	}
	for _, f := range files {
		data, err := scripts.ReadFile("scripts/" + f.Name())
		if err == nil {
			err = os.WriteFile(filepath.Join(dir, f.Name()), data, 0o755)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func clientPod(a *app, id, node string) *corev1.Pod {
	env := []corev1.EnvVar{{Name: "NODE", Value: node}, {Name: "NS", Value: a.Namespace}}
	for k, v := range a.Client.Env {
		env = append(env, corev1.EnvVar{Name: k, Value: v})
	}
	var from []corev1.EnvFromSource
	for _, s := range a.Client.Secrets {
		from = append(from, corev1.EnvFromSource{SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: s}}})
	}
	mounts := []corev1.VolumeMount{{Name: "scripts", MountPath: "/scripts"}, {Name: "state", MountPath: "/state"}}
	container := func(name, image string, command ...string) corev1.Container {
		return corev1.Container{Name: name, Image: image, ImagePullPolicy: corev1.PullIfNotPresent, Command: command, VolumeMounts: mounts}
	}
	ask := container(askName, a.Client.Image, "sh", "/scripts/client.sh")
	ask.Env, ask.EnvFrom = env, from
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: clientName + "-" + node, Namespace: a.Namespace, Labels: map[string]string{target.KeyRun: id}},
		Spec: corev1.PodSpec{
			NodeName:                      node,
			ServiceAccountName:            clientName,
			TerminationGracePeriodSeconds: ptr.To[int64](1),
			Containers:                    []corev1.Container{ask, container(apiName, curlImage, "sleep", "2147483")},
			Volumes: []corev1.Volume{
				{Name: "scripts", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: clientName}}}},
				{Name: "state", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
			},
		},
	}
}

// startClients puts a client on each node, and waits until each has had an answer of the app.
func (c *cluster) startClients(ctx context.Context, a *app, id string, nodes []string) error {
	smoke, err := os.ReadFile(filepath.Join(a.dir, a.Smoke))
	if err != nil {
		return err
	}
	data := map[string]string{"smoke.sh": string(smoke)}
	for _, name := range []string{"client.sh", "api.sh"} {
		content, err := scripts.ReadFile("scripts/" + name)
		if err != nil {
			return err
		}
		data[name] = string(content)
	}
	named := metav1.ObjectMeta{Name: clientName, Labels: map[string]string{target.KeyRun: id}}
	core, rbac := c.Kube.CoreV1(), c.Kube.RbacV1()
	opts := metav1.CreateOptions{}
	_, err = core.ConfigMaps(a.Namespace).Create(ctx, &corev1.ConfigMap{ObjectMeta: named, Data: data}, opts)
	if err == nil {
		_, err = core.ConfigMaps(a.Namespace).Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: deletedName}}, opts)
	}
	if err == nil {
		_, err = core.ServiceAccounts(a.Namespace).Create(ctx, &corev1.ServiceAccount{ObjectMeta: named}, opts)
	}
	if err == nil {
		_, err = rbac.Roles(a.Namespace).Create(ctx, &rbacv1.Role{ObjectMeta: named, Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{""}, Resources: []string{"configmaps"}, Verbs: []string{"get"}}}}, opts)
	}
	if err == nil {
		_, err = rbac.RoleBindings(a.Namespace).Create(ctx, &rbacv1.RoleBinding{ObjectMeta: named,
			RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: clientName},
			Subjects: []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: clientName, Namespace: a.Namespace}}}, opts)
	}
	if err != nil {
		return fmt.Errorf("the client: %w", err)
	}
	for _, n := range nodes {
		// The ServiceAccount's token may not be there yet.
		if err := c.Within(ctx, c.ready, "make the client on "+n, func() (bool, error) {
			_, err := core.Pods(a.Namespace).Create(ctx, clientPod(a, id, n), opts)
			if apierrors.IsForbidden(err) {
				return false, nil
			}
			return err == nil, err
		}); err != nil {
			return err
		}
	}
	for _, n := range nodes {
		if err := c.Until(ctx, c.ready, "the app does not answer the client on "+n, func() error {
			_, err := c.ask(ctx, a, n, "ping")
			return err
		}); err != nil {
			return fmt.Errorf("%w%s", err, c.whyNot(ctx, a))
		}
	}
	return nil
}

// ask runs the smoke script in the client on a node, by the core.
func (c *cluster) ask(ctx context.Context, a *app, node string, args ...string) (string, error) {
	return c.inPod(ctx, a.Namespace, clientName+"-"+node, askName, smokeCommand(args...)...)
}

func smokeCommand(args ...string) []string {
	return append([]string{"sh", "/scripts/smoke.sh"}, args...)
}

func (c *cluster) inPod(ctx context.Context, namespace, pod, container string, command ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	var out, stderr strings.Builder
	err := c.exec(ctx, namespace, pod, container, command, &out, &stderr)
	if err != nil {
		return out.String(), fmt.Errorf("%s in %s: %w: %s", strings.Join(command, " "), pod, err, strings.TrimSpace(stderr.String()+" "+out.String()))
	}
	return out.String(), nil
}

// execFunc runs a command in a container of a pod.
type execFunc func(ctx context.Context, namespace, pod, container string, command []string, stdout, stderr io.Writer) error

func podExec(c *target.Cluster, conf *rest.Config) execFunc {
	return func(ctx context.Context, namespace, pod, container string, command []string, stdout, stderr io.Writer) error {
		req := c.Kube.CoreV1().RESTClient().Post().Namespace(namespace).Resource("pods").Name(pod).SubResource("exec").
			VersionedParams(&corev1.PodExecOptions{Container: container, Command: command, Stdout: true, Stderr: true}, scheme.ParameterCodec)
		ws, err := remotecommand.NewWebSocketExecutor(conf, "GET", req.URL().String())
		if err != nil {
			return err
		}
		return ws.StreamWithContext(ctx, remotecommand.StreamOptions{Stdout: stdout, Stderr: stderr})
	}
}

// answers reads the times at which a client had an answer, as its file has them.
func answers(text string) []time.Time {
	var out []time.Time
	for l := range strings.Lines(text) {
		if n, err := strconv.ParseInt(strings.TrimSpace(l), 10, 64); err == nil {
			out = append(out, time.Unix(n, 0))
		}
	}
	return out
}

// gap is the longest time between two times without an answer, of all in order.
func gap(all []time.Time, from, to time.Time) time.Duration {
	last, longest := from, time.Duration(0)
	for _, t := range all {
		if t.Before(from) {
			continue
		}
		if t.After(to) {
			break
		}
		longest = max(longest, t.Sub(last))
		last = t
	}
	return max(longest, to.Sub(last))
}
