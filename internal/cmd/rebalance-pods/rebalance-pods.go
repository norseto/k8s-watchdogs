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

package rebalancepods

// Pod Rebalancer
// Deletes pod scheduled biased node.

import (
	"context"
	"fmt"

	"github.com/norseto/k8s-watchdogs/internal/options"
	"github.com/norseto/k8s-watchdogs/internal/pkg/validation"
	"github.com/norseto/k8s-watchdogs/internal/rebalancer"
	"github.com/norseto/k8s-watchdogs/pkg/generics"
	"github.com/norseto/k8s-watchdogs/pkg/kube"
	"github.com/norseto/k8s-watchdogs/pkg/kube/client"
	"github.com/norseto/k8s-watchdogs/pkg/logger"
	"github.com/spf13/cobra"

	appsv1 "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

type rebalancerRunner interface {
	Rebalance(context.Context, kubernetes.Interface) (bool, error)
}

var (
	maxRebalancePerRun = 100
	newRebalancerFunc  = func(ctx context.Context, current *rebalancer.ReplicaState, rate float32) rebalancerRunner {
		return rebalancer.NewRebalancer(ctx, current, rate)
	}
	getCandidatePodsFunc = getCandidatePods
)

// NewCommand returns a new Cobra command for re-balancing pods.
func NewCommand() *cobra.Command {
	opts := &options.Options{}
	var rate float32
	cmd := &cobra.Command{
		Use:   "rebalance-pods",
		Short: "Delete bias scheduled pods",
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()

			// Security: Validate namespace parameter
			if err := validation.ValidateNamespace(opts.Namespace()); err != nil {
				logger.FromContext(ctx).Error(err, "invalid namespace parameter")
				return fmt.Errorf("invalid namespace: %w", err)
			}

			// Security: Validate rate parameter
			if err := validation.ValidateRebalanceRate(rate); err != nil {
				return err
			}

			cmd.SilenceUsage = true

			clnt, err := client.NewClientset(client.FromContext(ctx))
			if err != nil {
				logger.FromContext(ctx).Error(err, "failed to create client")
				return fmt.Errorf("failed to create client: %w", err)
			}
			return rebalancePods(cmd.Context(), clnt, opts.Namespace(), rate)
		},
	}
	opts.BindCommonFlags(cmd)
	cmd.Flags().Float32Var(&rate, "rate", .25, "max rebalance rate")
	return cmd
}

// +kubebuilder:rbac:groups=core,resources=pods,verbs=get;list;delete
// +kubebuilder:rbac:groups=core,resources=pods/status,verbs=get
// +kubebuilder:rbac:groups=core,resources=pods/eviction,verbs=create
// +kubebuilder:rbac:groups=core,resources=nodes,verbs=get;list
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get
// +kubebuilder:rbac:groups=apps,resources=replicasets,verbs=get;list

func rebalancePods(ctx context.Context, client kubernetes.Interface, namespace string, rate float32) error {
	log := logger.FromContext(ctx)

	nodes, err := kube.GetAllNodes(ctx, client)
	if err != nil {
		log.Error(err, "failed to list nodes", "namespace", namespace)
		return fmt.Errorf("failed to list nodes: %w", err)
	}

	replicas, err := getTargetReplicaSets(ctx, client, namespace)
	if err != nil {
		log.Error(err, "failed to get replicaset", "namespace", namespace)
		return fmt.Errorf("failed to get replicasets: %w", err)
	}

	rs, err := getCandidatePodsFunc(ctx, client, namespace, nodes, replicas)
	if err != nil {
		log.Error(err, "failed to list pods", "namespace", namespace)
		return fmt.Errorf("failed to list pods: %w", err)
	}

	if len(rs) < 1 {
		log.Info("No replicasets found for rebalancing")
		return nil
	}

	// Security: Limit the number of replicasets that can be rebalanced in one operation
	if len(rs) > maxRebalancePerRun {
		log.Info("limiting replicasets for safety", "found", len(rs), "limit", maxRebalancePerRun)
		rs = rs[:maxRebalancePerRun]
	}

	numRebalanced := 0
	for _, r := range rs {
		// Security: Additional validation
		if r == nil || r.Replicaset == nil {
			log.V(1).Info("skipping invalid replicaset")
			continue
		}

		name := r.Replicaset.Name
		if r.Workload != nil && r.Workload.RollingReplicaSet(replicas) {
			log.Info("May under rolling update. Leave untouched", "rs", name)
			continue
		}

		result, err := newRebalancerFunc(ctx, r, rate).Rebalance(ctx, client)
		if err != nil {
			log.Error(err, "failed to rebalance", "rs", name)
			// Continue with other replicasets instead of failing completely
		}
		if result {
			log.V(1).Info("Rebalanced", "rs", name)
			numRebalanced++
		} else if err == nil {
			log.V(1).Info("No need to rebalance", "rs", name)
		}
	}

	log.Info("Rebalanced replicasets", "count", numRebalanced, "total", len(rs))
	return nil
}

// getTargetReplicaSets gets target replica sets in a namespace.
func getTargetReplicaSets(ctx context.Context, client kubernetes.Interface, ns string) ([]*appsv1.ReplicaSet, error) {
	all, err := client.AppsV1().ReplicaSets(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to list replicaset: %w", err)
	}

	replicas := generics.Convert(all.Items,
		func(rs appsv1.ReplicaSet) *appsv1.ReplicaSet { return rs.DeepCopy() },
		func(rs appsv1.ReplicaSet) bool {
			return rs.Spec.Replicas != nil &&
				*rs.Spec.Replicas == rs.Status.Replicas &&
				rs.Status.Replicas > 0
		})

	return replicas, nil
}

// getCandidatePods gets pod candidate.
func getCandidatePods(ctx context.Context, client kubernetes.Interface, ns string, nodes []*v1.Node, replicas []*appsv1.ReplicaSet) ([]*rebalancer.ReplicaState, error) {
	pods, err := client.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to list pod for: %s, error: %w", ns, err)
	}
	states := make([]*rebalancer.ReplicaState, 0, len(replicas))
	for _, rs := range replicas {
		workload, err := kube.VerifyReplicaSet(ctx, client, rs)
		if err != nil {
			logger.FromContext(ctx).V(1).Info("skipping unverifiable ReplicaSet", "rs", rs.Name, "reason", err.Error())
			continue
		}
		states = append(states, &rebalancer.ReplicaState{Replicaset: rs, Nodes: nodes, Workload: workload})
	}
	var stats []*rebalancer.ReplicaState
	for i := range pods.Items {
		for _, state := range states {
			before := len(state.PodStatus)
			state.ObservePod(&pods.Items[i])
			if len(state.PodStatus) == before {
				continue
			}
			if before == 0 {
				stats = append(stats, state)
			}
			break
		}
	}
	return stats, nil
}
