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

package rebalancer

import (
	"context"
	"fmt"
	"slices"

	"github.com/norseto/k8s-watchdogs/pkg/generics"
	"github.com/norseto/k8s-watchdogs/pkg/kube"
	"github.com/norseto/k8s-watchdogs/pkg/logger"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	k8s "k8s.io/client-go/kubernetes"
)

// ReplicaState represents the state of a replica set.
// It contains a pointer to a replica set object, an array of Nodes,
// and an array of Pod states.
type ReplicaState struct {
	Replicaset   *appsv1.ReplicaSet
	Nodes        []*corev1.Node
	PodStatus    []*PodStatus
	Workload     *kube.Workload
	readyMembers int
}

// ObservePod records a verified Ready member and adds it as a candidate if it can be safely rebalanced.
func (s *ReplicaState) ObservePod(pod *corev1.Pod) {
	if !kube.IsPodReadyForEviction(pod) || !s.Workload.MatchesPod(pod) {
		return
	}
	s.readyMembers++
	if !kube.CanBeRebalanced(pod) || !slices.ContainsFunc(s.Nodes, func(n *corev1.Node) bool {
		return n != nil && n.Name == pod.Spec.NodeName
	}) {
		return
	}
	s.PodStatus = append(s.PodStatus, &PodStatus{Pod: pod})
}

// PodStatus represents the state of a Pod.
// It contains a pointer to a Pod object, a pointer to a Node object,
// and a boolean flag indicating whether the Pod has been deleted or not.
type PodStatus struct {
	Pod     *corev1.Pod
	deleted bool
}

// Rebalancer represents a Rebalancer object.
type Rebalancer struct {
	current          *ReplicaState
	maxRebalanceRate float32
}

// specReplicas returns the number of replicas specified in the current ReplicaSet.
func (r *Rebalancer) specReplicas() int32 {
	if r.current == nil || r.current.Replicaset == nil || r.current.Replicaset.Spec.Replicas == nil {
		return 0
	}
	return *r.current.Replicaset.Spec.Replicas
}

// currentReplicas returns the number of replicas currently running in the ReplicaSet.
func (r *Rebalancer) currentReplicas() int32 {
	if r.current == nil || r.current.Replicaset == nil {
		return 0
	}
	return r.current.Replicaset.Status.Replicas
}

// filterSchedulables filters the list of scheduleable Nodes based on the Pod specifications.
// It returns a new list of scheduleable Nodes.
// If the current ReplicaState is nil or the length of current.PodStatus is less than 1,
// it returns the original list of Nodes.
// It assigns the first Pod from current.PodStatus to the variable "Pod".
// If "Pod" is nil, it returns the original list of Nodes.
// It calls the k8sutils.FilterScheduleable function to filter the list of Nodes based on the Pod.Spec.
// It assigns the filtered list to the current.Nodes.
func (r *Rebalancer) filterSchedulables(ctx context.Context) {
	if r.current == nil || len(r.current.PodStatus) < 1 {
		return
	}
	firstPod := r.current.PodStatus[0].Pod
	if firstPod == nil {
		return
	}

	res := kube.GetPodRequestResources(firstPod.Spec)
	logger.FromContext(ctx).V(1).Info("Pod requests", "name", firstPod.Name,
		"cpu", res.Cpu(), "mem", res.Memory())

	schedulables := kube.FilterScheduleable(r.current.Nodes, &firstPod.Spec)
	r.current.Nodes = mergeNodes(schedulables, r.current.Nodes, r.current.PodStatus)
}

func mergeNodes(origin, nodes []*corev1.Node, podState []*PodStatus) []*corev1.Node {
	originMap := toNodeMap(origin)
	result := origin
	nodeMap := toNodeMap(nodes)

	for _, pod := range podState {
		if pod == nil || pod.deleted || pod.Pod == nil {
			continue
		}
		name := pod.Pod.Spec.NodeName
		if _, ok := originMap[name]; !ok && nodeMap[name] != nil {
			occupied := nodeMap[name]
			result = append(result, occupied)
			originMap[name] = occupied
		}
	}
	return result
}

// toNodeMap returns a map that maps the name of a node to the node object itself.
// It takes in a slice of nodes and iterates through each node, populating the map
// with the node's name as the key and the node object as the value.
// It then returns the resulting map.
func toNodeMap(nodes []*corev1.Node) map[string]*corev1.Node {
	return generics.MakItemMap(nodes, func(node *corev1.Node) string { return node.Name })
}

// NewRebalancer returns a new instance of the Rebalancer.
// The rate argument sets the maximum fraction of replicas evicted during one run.
func NewRebalancer(ctx context.Context, current *ReplicaState, rate float32) *Rebalancer {
	ret := &Rebalancer{current: current, maxRebalanceRate: rate}
	ret.filterSchedulables(ctx)
	return ret
}

// Rebalance evicts verified Pods from overloaded nodes within the configured rate.
// The returned bool reports whether any eviction was accepted.
func (r *Rebalancer) Rebalance(ctx context.Context, client k8s.Interface) (bool, error) {
	if r.current == nil || r.current.Workload == nil {
		return false, nil
	}
	evicted := make(map[types.UID]bool)
	maxEvictions := max(int(float32(r.specReplicas())*r.maxRebalanceRate), 1)

	for range maxEvictions {
		candidate := r.candidate()
		if candidate == nil {
			break
		}
		fresh, err := r.revalidate(ctx, client, candidate.Pod, evicted)
		if err != nil {
			return len(evicted) > 0, err
		}
		if fresh == nil {
			break
		}
		if err := kube.EvictPod(ctx, client, *fresh); err != nil {
			return len(evicted) > 0, err
		}
		candidate.deleted = true
		evicted[fresh.UID] = true
	}

	return len(evicted) > 0, nil
}

func (r *Rebalancer) candidate() *PodStatus {
	node, count := r.getNodeWithMaxPods()
	if !r.canEvictFromNode(node, count) {
		return nil
	}
	for _, status := range r.current.PodStatus {
		if status != nil && !status.deleted && status.Pod != nil && status.Pod.Spec.NodeName == node {
			return status
		}
	}
	return nil
}

func (r *Rebalancer) canEvictFromNode(node string, count int) bool {
	spec := r.specReplicas()
	nodeCount := len(r.current.Nodes)
	return nodeCount >= 2 && spec >= 2 && r.currentReplicas() == spec && node != "" &&
		float32(count) >= float32(spec)/float32(nodeCount)+1
}

func (r *Rebalancer) revalidate(
	ctx context.Context, client k8s.Interface, candidate *corev1.Pod, evicted map[types.UID]bool,
) (*corev1.Pod, error) {
	original := r.current.Replicaset
	ns := original.Namespace
	list, err := client.AppsV1().ReplicaSets(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to revalidate ReplicaSets: %w", err)
	}
	var target *appsv1.ReplicaSet
	siblings := make([]*appsv1.ReplicaSet, 0, len(list.Items))
	for i := range list.Items {
		rs := &list.Items[i]
		if rs.Namespace == ns && rs.Name == original.Name && rs.UID == original.UID {
			target = rs
		}
		siblings = append(siblings, rs)
	}
	spec := r.specReplicas()
	if target == nil || target.Spec.Replicas == nil || *target.Spec.Replicas != spec ||
		target.Status.Replicas != spec || target.Status.ReadyReplicas < spec {
		return nil, nil
	}
	workload, err := kube.VerifyReplicaSet(ctx, client, target)
	if err != nil {
		return nil, fmt.Errorf("failed to revalidate target ReplicaSet: %w", err)
	}
	if !r.current.Workload.SameIdentity(workload) || workload.RollingReplicaSet(siblings) {
		return nil, nil
	}

	nodes, err := kube.GetAllNodes(ctx, client)
	if err != nil {
		return nil, fmt.Errorf("failed to revalidate nodes: %w", err)
	}
	pods, err := client.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to revalidate pods: %w", err)
	}
	state := &ReplicaState{Replicaset: target, Nodes: nodes, Workload: workload}
	for i := range pods.Items {
		state.ObservePod(&pods.Items[i])
	}
	if state.readyMembers < int(spec) {
		return nil, nil
	}
	for _, status := range state.PodStatus {
		status.deleted = evicted[status.Pod.UID]
	}
	node := candidate.Spec.NodeName
	freshCandidate := findCandidate(state, candidate)
	if freshCandidate == nil {
		return nil, nil
	}
	schedulable := kube.FilterScheduleable(nodes, &freshCandidate.Spec)
	if !slices.ContainsFunc(schedulable, func(n *corev1.Node) bool { return n.Name != node }) {
		return nil, nil
	}
	state.Nodes = mergeNodes(schedulable, nodes, state.PodStatus)
	fresh := &Rebalancer{current: state}
	_, maxCount := fresh.getNodeWithMaxPods()
	if !fresh.canEvictFromNode(node, maxCount) || fresh.countPodsPerNode()[node] != maxCount {
		return nil, nil
	}
	return freshCandidate, nil
}

func findCandidate(state *ReplicaState, candidate *corev1.Pod) *corev1.Pod {
	for _, status := range state.PodStatus {
		if !status.deleted && status.Pod.Spec.NodeName == candidate.Spec.NodeName &&
			kube.SamePodSnapshot(candidate, status.Pod) {
			return status.Pod
		}
	}
	return nil
}

// getNodeWithMaxPods returns the Node with the maximum number of non-deleted pods and the corresponding Pod count.
func (r *Rebalancer) getNodeWithMaxPods() (string, int) {
	if r.current == nil {
		return "", 0
	}

	podCounts := r.countPodsPerNode()

	maxPods := 0
	nodeNameWithMaxPods := ""
	for nodeName, podCount := range podCounts {
		if podCount > maxPods {
			maxPods = podCount
			nodeNameWithMaxPods = nodeName
		}
	}
	return nodeNameWithMaxPods, maxPods
}

// countPodsPerNode returns a map containing the count of pods per Node in the current replica state.
func (r *Rebalancer) countPodsPerNode() map[string]int {
	return generics.MakeMap(r.current.PodStatus,
		func(s *PodStatus) string { return s.Pod.Spec.NodeName },
		func(s *PodStatus, v int) int { return v + 1 },
		func(s *PodStatus) bool { return s != nil && !s.deleted && s.Pod != nil })
}
