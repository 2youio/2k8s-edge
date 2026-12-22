package convert

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	edgev1 "github.com/2youio/2k8s-edge/api/edge/v1alpha1"
	"github.com/2youio/2k8s-edge/internal/castore"
)

const (
	// serviceAccount is that of the Jobs, without any right.
	serviceAccount = "2k8s-edge-convert"
	// labelNode names the node on its Job and pod.
	labelNode = "edge.2you.io/convert-node"
	// failedPrefix starts the termination message of a script that failed, and says which side the
	// node runs if it was switched. Any other end, such as a killed pod's, tells nothing about it.
	failedPrefix = "failed: "

	// HostSwitched starts the reason of a script whose host has changed sides, but does not run well.
	HostSwitched = "the host was switched"

	jobTTL  = time.Hour
	hostDir = "/var/lib/2k8s-edge-convert"
)

// Jobs makes the Jobs that switch nodes. Each is pinned to its node and gets what it needs in
// files, so that it has no rights in the cluster.
type Jobs struct {
	Client client.Client
	// Reader reads from the apiserver: a cache would hold all Jobs and Secrets of the cluster.
	Reader client.Reader
}

// jobName is the same for each try of an upgrade on a node.
func jobName(u *edgev1.EdgeNodeUpgrade, n *corev1.Node) string {
	sum := sha256.Sum256([]byte(string(u.UID) + "/" + string(n.UID) + "/" + n.Name))
	return fmt.Sprintf("2k8s-edge-%s-%s", strings.ToLower(string(u.Spec.Mode)), hex.EncodeToString(sum[:8]))
}

// Start makes the Job of an upgrade on a node, and for a conversion the node's bootstrap token.
// It can run again after an error; the deadline is when the node must have been switched.
func (j *Jobs) Start(ctx context.Context, s *Settings, u *edgev1.EdgeNodeUpgrade, n *corev1.Node, now, deadline time.Time) error {
	job := s.job(u, n, now, deadline)
	err := j.Client.Create(ctx, job)
	if apierrors.IsAlreadyExists(err) {
		err = j.Reader.Get(ctx, client.ObjectKeyFromObject(job), job)
	}
	if err != nil {
		return err
	}
	if u.Spec.Mode != edgev1.ModeConvert {
		return nil
	}
	token, secret := bootstrapToken(n.Name, deadline)
	if err := j.Client.Create(ctx, secret); err != nil {
		return fmt.Errorf("bootstrap token: %w", err)
	}
	// The pod waits for this one. A try before may have made it, with a token as good as this.
	err = j.Client.Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: job.Name, Namespace: job.Namespace, Labels: job.Labels,
			OwnerReferences: []metav1.OwnerReference{{APIVersion: batchv1.SchemeGroupVersion.String(), Kind: "Job", Name: job.Name, UID: job.UID}}},
		StringData: map[string]string{"token": token},
	})
	return client.IgnoreAlreadyExists(err)
}

// bootstrapToken makes a token for one node to join with; kube-controller-manager deletes it
// once it has expired.
func bootstrapToken(node string, expires time.Time) (string, *corev1.Secret) {
	random := strings.ToLower(rand.Text()) // of a-z and 2-7: 5 bits each
	id, secret := random[:6], random[6:22]
	return id + "." + secret, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "bootstrap-token-" + id, Namespace: metav1.NamespaceSystem},
		Type:       corev1.SecretTypeBootstrapToken,
		StringData: map[string]string{
			"token-id": id, "token-secret": secret,
			"usage-bootstrap-authentication": "true",
			"auth-extra-groups":              edgev1.BootstrapGroup,
			"expiration":                     expires.UTC().Format(time.RFC3339),
			"description":                    "2k8s-edge: conversion of node " + node,
		},
	}
}

func (s *Settings) job(u *edgev1.EdgeNodeUpgrade, n *corev1.Node, now, deadline time.Time) *batchv1.Job {
	env := map[string]string{"NODE_NAME": n.Name, "DEADLINE": strconv.FormatInt(deadline.Unix(), 10)}
	volumes := []corev1.Volume{{Name: "host", VolumeSource: corev1.VolumeSource{
		HostPath: &corev1.HostPathVolumeSource{Path: hostDir, Type: ptr.To(corev1.HostPathDirectoryOrCreate)}}}}
	mounts := []corev1.VolumeMount{{Name: "host", MountPath: "/host"}}
	name := jobName(u, n)
	if u.Spec.Mode == edgev1.ModeConvert {
		maps.Copy(env, s.env)
		env["NODE_LABELS"] = s.nodeLabels(n)
		env["KUBELET_VERSION"], env["KUBE_API_VERSION"] = u.Spec.Versions.Kubelet, u.Spec.Versions.KubeAPI
		volumes = append(volumes, inputs(name, u.Spec.Build))
		mounts = append(mounts, corev1.VolumeMount{Name: "inputs", MountPath: "/inputs", ReadOnly: true})
	}
	podLabels := map[string]string{"app.kubernetes.io/name": serviceAccount, labelNode: n.Name}
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: edgev1.Namespace, Labels: podLabels,
			OwnerReferences: []metav1.OwnerReference{{APIVersion: edgev1.SchemeGroupVersion.String(), Kind: "EdgeNodeUpgrade", Name: u.Name, UID: u.UID}}},
		Spec: batchv1.JobSpec{
			BackoffLimit:            ptr.To[int32](0), // each try is an EdgeNodeUpgrade of its own
			ActiveDeadlineSeconds:   ptr.To(max(1, int64(deadline.Sub(now).Seconds()))),
			TTLSecondsAfterFinished: ptr.To(int32(jobTTL.Seconds())),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: podLabels},
				Spec: corev1.PodSpec{
					NodeName:                     n.Name,
					ServiceAccountName:           serviceAccount,
					AutomountServiceAccountToken: ptr.To(false),
					EnableServiceLinks:           ptr.To(false),
					RestartPolicy:                corev1.RestartPolicyNever,
					PriorityClassName:            "system-node-critical",
					Tolerations:                  []corev1.Toleration{{Operator: corev1.TolerationOpExists}},
					HostPID:                      true, // to run the switch as a unit of the host
					HostNetwork:                  true,
					DNSPolicy:                    corev1.DNSDefault,
					Volumes:                      volumes,
					Containers: []corev1.Container{{
						Name:  "convert",
						Image: s.image,
						Args:  []string{strings.ToLower(string(u.Spec.Mode))},
						Env:   envVars(env),
						// The end of the log, if the script could not say how it ended.
						TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
						SecurityContext:          &corev1.SecurityContext{Privileged: ptr.To(true)},
						VolumeMounts:             mounts,
					}},
				},
			},
		},
	}
}

// nodeLabels are those a new node of this site would join with. The node's own win: a kubelet
// sets some, such as the zone, on a Node that is there already.
func (s *Settings) nodeLabels(n *corev1.Node) string {
	all := maps.Clone(s.labels)
	for _, k := range append(slices.Collect(maps.Keys(all)), edgev1.LabelSite, corev1.LabelTopologyZone) {
		if v, ok := n.Labels[k]; ok {
			all[k] = v
		}
	}
	return labels.Set(all).String()
}

// inputs are the files of a conversion. The script says which one is missing; a pod that waits
// for a ConfigMap would not.
func inputs(token, build string) corev1.Volume {
	from := func(name, key, path string) corev1.VolumeProjection {
		return corev1.VolumeProjection{ConfigMap: &corev1.ConfigMapProjection{LocalObjectReference: corev1.LocalObjectReference{Name: name},
			Items: []corev1.KeyToPath{{Key: key, Path: path}}, Optional: ptr.To(true)}}
	}
	return corev1.Volume{Name: "inputs", VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{
		DefaultMode: ptr.To[int32](0o400),
		Sources: []corev1.VolumeProjection{
			{Secret: &corev1.SecretProjection{LocalObjectReference: corev1.LocalObjectReference{Name: token},
				Items: []corev1.KeyToPath{{Key: "token", Path: "token"}}}},
			from(edgev1.ArtifactsName, build, "sums"),
			from(castore.HubCA, castore.CertKey, "hub-ca.crt"),
			from("kube-root-ca.crt", "ca.crt", "cluster-ca.crt"),
			from(SettingsName, keyClientCA, "client-ca.crt"),
			from(edgev1.KubeletConfigName, edgev1.KubeletConfigKey, "kubelet-config.yaml"),
		}}}}
}

func envVars(env map[string]string) []corev1.EnvVar {
	out := make([]corev1.EnvVar, 0, len(env))
	for _, k := range slices.Sorted(maps.Keys(env)) {
		out = append(out, corev1.EnvVar{Name: k, Value: env[k]})
	}
	return out
}

// Result is how far a Job is.
type Result struct {
	// Active is true while the Job may still do something.
	Active bool
	// Failure is why the script gave up, or what does not run on a node that it has switched.
	Failure string
	// Detail is why the pod does not run or how it ended; empty while it runs.
	Detail string
}

// Result reads how far a node's Job is.
func (j *Jobs) Result(ctx context.Context, u *edgev1.EdgeNodeUpgrade, n *corev1.Node) (Result, error) {
	var job batchv1.Job
	err := j.Reader.Get(ctx, client.ObjectKey{Namespace: edgev1.Namespace, Name: jobName(u, n)}, &job)
	if err != nil {
		return Result{}, client.IgnoreNotFound(err)
	}
	r := Result{Active: true}
	for _, c := range job.Status.Conditions {
		if c.Status == corev1.ConditionTrue && (c.Type == batchv1.JobComplete || c.Type == batchv1.JobFailed) {
			r.Active, r.Detail = false, c.Message
		}
	}
	if r.Active && ptr.Deref(job.Status.Ready, 0) > 0 {
		return r, nil
	}
	var pods corev1.PodList
	if err := j.Reader.List(ctx, &pods, client.InNamespace(edgev1.Namespace), client.MatchingLabels{labelNode: n.Name}); err != nil {
		return Result{}, err
	}
	if r.Active {
		r.Detail = "its Job has no pod yet"
	}
	for i := range pods.Items {
		p := &pods.Items[i]
		switch {
		case !metav1.IsControlledBy(p, &job):
		case len(p.Status.ContainerStatuses) == 0:
			if r.Active {
				r.Detail = "the node has not started the pod " + p.Name + " of its Job"
			}
		default:
			switch st := p.Status.ContainerStatuses[0].State; {
			case st.Running != nil:
				r.Detail = ""
			case st.Waiting != nil:
				r.Detail = strings.TrimSuffix(st.Waiting.Reason+": "+st.Waiting.Message, ": ")
			case st.Terminated != nil && strings.HasPrefix(st.Terminated.Message, failedPrefix):
				r.Failure = strings.TrimSpace(strings.TrimPrefix(st.Terminated.Message, failedPrefix))
			case st.Terminated != nil && strings.TrimSpace(st.Terminated.Message) != "":
				r.Detail = lastLines(st.Terminated.Message)
			}
		}
	}
	return r, nil
}

// lastLines returns the end of a log as one line.
func lastLines(log string) string {
	lines := strings.Split(strings.TrimSpace(log), "\n")
	return strings.Join(lines[max(0, len(lines)-3):], "; ")
}
