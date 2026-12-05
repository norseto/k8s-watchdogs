/*
MIT License

Copyright (c) 2019-2024 Norihiro Seto

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in all
copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
SOFTWARE.
*/

package deleteoldest

import (
	"context"
	"fmt"
	"strings"

	"github.com/norseto/k8s-watchdogs/internal/options"
	"github.com/norseto/k8s-watchdogs/internal/pkg/validation"
	"github.com/norseto/k8s-watchdogs/pkg/kube"
	"github.com/norseto/k8s-watchdogs/pkg/kube/client"
	"github.com/norseto/k8s-watchdogs/pkg/logger"
	"github.com/spf13/cobra"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kubevalidation "k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/kubernetes"
)

// NewCommand returns a new Cobra command for evicting the oldest eligible Pod.
func NewCommand() *cobra.Command {
	var prefix string
	var minPods int
	var workloads []string

	opts := &options.Options{}
	cmd := &cobra.Command{
		Use:   "delete-oldest",
		Short: "Delete oldest pod(s)",
		RunE: func(cmd *cobra.Command, args []string) error {
			if prefix == "" || minPods < 1 {
				_ = cmd.Usage()
				return nil
			}

			// Security: Validate prefix parameter
			if err := validation.ValidatePodPrefix(prefix); err != nil {
				logger.FromContext(cmd.Context()).Error(err, "invalid prefix parameter")
				return fmt.Errorf("invalid prefix: %w", err)
			}

			// Security: Validate minPods parameter
			if minPods > 1000 {
				return fmt.Errorf("minPods value too high for safety: %d", minPods)
			}
			if len(workloads) != 1 {
				return fmt.Errorf("specify exactly one --workload Kind/name")
			}
			kind, name, err := parseWorkload(workloads[0])
			if err != nil {
				return err
			}

			cmd.SilenceUsage = true

			ctx := cmd.Context()
			clnt, err := client.NewClientset(client.FromContext(ctx))
			if err != nil {
				logger.FromContext(ctx).Error(err, "failed to create client")
				return fmt.Errorf("failed to create client: %w", err)
			}
			return deleteOldestPods(ctx, clnt, opts.Namespace(), prefix, minPods, kind, name)
		},
	}
	opts.BindCommonFlags(cmd)

	flg := cmd.Flags()
	flg.StringVarP(&prefix, "prefix", "p", "", "Pod name prefix to delete.")
	flg.IntVarP(&minPods, "minPods", "m", 3, "Min pods required.")
	flg.StringArrayVar(&workloads, "workload", nil, "One target workload in Kind/name form.")

	return cmd
}

func parseWorkload(value string) (string, string, error) {
	kind, name, found := strings.Cut(value, "/")
	if !found || len(kubevalidation.IsDNS1123Subdomain(name)) != 0 {
		return "", "", fmt.Errorf("invalid --workload %q: expected Kind/name", value)
	}
	switch kind {
	case "Deployment", "ReplicaSet", "StatefulSet", "DaemonSet":
		return kind, name, nil
	default:
		return "", "", fmt.Errorf("unsupported workload kind %q", kind)
	}
}

// +kubebuilder:rbac:groups=core,resources=pods,verbs=get;list;delete
// +kubebuilder:rbac:groups=core,resources=pods/status,verbs=get
// +kubebuilder:rbac:groups=core,resources=pods/eviction,verbs=create
// +kubebuilder:rbac:groups=apps,resources=deployments;replicasets;statefulsets;daemonsets,verbs=get

func deleteOldestPods(
	ctx context.Context, client kubernetes.Interface, namespace, prefix string, minPods int, kind, name string,
) error {
	// Security: Validate namespace parameter
	if err := validation.ValidateNamespace(namespace); err != nil {
		return fmt.Errorf("invalid namespace: %w", err)
	}

	target, err := kube.GetWorkload(ctx, client, namespace, kind, name)
	if err != nil {
		return fmt.Errorf("failed to resolve workload %s/%s: %w", kind, name, err)
	}
	picked, err := selectOldest(ctx, client, namespace, prefix, minPods, target)
	if err != nil {
		return fmt.Errorf("failed to pick oldest pod: %w", err)
	}

	freshTarget, err := kube.GetWorkload(ctx, client, namespace, kind, name)
	if err != nil {
		return fmt.Errorf("failed to revalidate workload %s/%s: %w", kind, name, err)
	}
	if !target.SameIdentity(freshTarget) {
		return fmt.Errorf("workload %s/%s changed before eviction", kind, name)
	}
	fresh, err := selectOldest(ctx, client, namespace, prefix, minPods, freshTarget)
	if err != nil {
		return fmt.Errorf("failed to revalidate oldest pod: %w", err)
	}
	if !kube.SamePodSnapshot(picked, fresh) {
		return fmt.Errorf("oldest pod changed before eviction")
	}
	if err := kube.EvictPod(ctx, client, *fresh); err != nil {
		return err
	}
	logger.FromContext(ctx).Info("evicted oldest pod", "pod", fresh.Namespace+"/"+fresh.Name)

	return nil
}

func selectOldest(
	ctx context.Context, client kubernetes.Interface, ns, prefix string, minPods int, target *kube.Workload,
) (*corev1.Pod, error) {
	pods, err := client.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to list pods: %w", err)
	}
	candidates := make([]*corev1.Pod, 0, len(pods.Items))
	for i := range pods.Items {
		pod := &pods.Items[i]
		if !strings.HasPrefix(pod.Name, prefix) || !kube.IsPodReadyForEviction(pod) || pod.Status.StartTime.IsZero() {
			continue
		}
		candidates = append(candidates, pod)
	}
	members, err := target.MemberPods(ctx, client, candidates)
	if err != nil {
		return nil, err
	}
	if len(members) == 0 || len(members) < minPods {
		return nil, fmt.Errorf("found only %d eligible Pods, need at least %d", len(members), minPods)
	}
	oldest := members[0]
	for _, pod := range members[1:] {
		if pod.Status.StartTime.Before(oldest.Status.StartTime) ||
			(pod.Status.StartTime.Equal(oldest.Status.StartTime) && pod.Name < oldest.Name) {
			oldest = pod
		}
	}
	return oldest, nil
}
