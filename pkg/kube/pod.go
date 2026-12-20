/*
MIT License

Copyright (c) 2019 Norihiro Seto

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

package kube

import (
	"context"
	"fmt"

	"github.com/go-logr/logr"
	"github.com/norseto/k8s-watchdogs/pkg/generics"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

const (
	reasonEvicted = "Evicted"
)

// Kind constants derived from Kubernetes API types
var (
	// KindStatefulSet is the kind value for StatefulSet resources
	KindStatefulSet = (&appsv1.StatefulSet{}).GetObjectKind().GroupVersionKind().Kind
	// KindDaemonSet is the kind value for DaemonSet resources
	KindDaemonSet = (&appsv1.DaemonSet{}).GetObjectKind().GroupVersionKind().Kind
)

// IsPodReadyRunning checks if a given Pod is both ready and running.
func IsPodReadyRunning(po corev1.Pod) bool {
	if po.Status.Phase != corev1.PodRunning {
		return false
	}
	for _, c := range po.Status.Conditions {
		if c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

// IsPodReadyForEviction reports whether the Pod is a live, identified Ready and Running candidate.
func IsPodReadyForEviction(pod *corev1.Pod) bool {
	return pod.Namespace != "" && pod.Name != "" && pod.UID != "" && pod.ResourceVersion != "" &&
		pod.DeletionTimestamp == nil && IsPodReadyRunning(*pod)
}

// SamePodSnapshot reports whether two snapshots identify the same version of a Pod.
func SamePodSnapshot(first, second *corev1.Pod) bool {
	return first.Namespace == second.Namespace && first.Name == second.Name &&
		first.UID == second.UID && first.ResourceVersion == second.ResourceVersion
}

// GetPodRequestResources calculates the maximum CPU and memory resources
// requested by the containers in a given PodSpec.
// It iterates over each container in the PodSpec and checks if it has requested resources.
// If so, it compares the requested CPU and memory
// with the previously calculated maximums, and updates them if necessary.
// Finally, it returns the maximum CPU and memory resources as a corev1.ResourceList.
func GetPodRequestResources(podSpec corev1.PodSpec) corev1.ResourceList {
	maxCpu := *resource.NewQuantity(0, resource.DecimalSI)
	maxMem := *resource.NewQuantity(0, resource.DecimalSI)
	for _, c := range podSpec.Containers {
		if c.Resources.Requests == nil {
			continue
		}
		if c.Resources.Requests.Cpu().Cmp(maxCpu) > 0 {
			maxCpu = c.Resources.Requests.Cpu().DeepCopy()
		}
		if c.Resources.Requests.Memory().Cmp(maxMem) > 0 {
			maxMem = c.Resources.Requests.Memory().DeepCopy()
		}
	}

	ret := corev1.ResourceList{
		corev1.ResourceCPU:    maxCpu,
		corev1.ResourceMemory: maxMem,
	}
	return ret
}

// DeletePod deletes a pod using the Kubernetes client.
func DeletePod(ctx context.Context, client kubernetes.Interface, pod corev1.Pod) error {
	if err := client.CoreV1().Pods(pod.Namespace).Delete(ctx, pod.Name, metav1.DeleteOptions{}); err != nil {
		return fmt.Errorf("failed to delete Pod %q: %w", pod.Name, err)
	}
	return nil
}

// EvictPod requests eviction with preconditions from the caller's verified Pod snapshot.
func EvictPod(ctx context.Context, client kubernetes.Interface, pod corev1.Pod) error {
	if pod.Namespace == "" || pod.Name == "" || pod.UID == "" || pod.ResourceVersion == "" {
		return fmt.Errorf(
			"cannot evict Pod %q: namespace, name, UID and resourceVersion are required",
			pod.Namespace+"/"+pod.Name,
		)
	}

	eviction := &policyv1.Eviction{
		ObjectMeta: metav1.ObjectMeta{Namespace: pod.Namespace, Name: pod.Name},
		DeleteOptions: &metav1.DeleteOptions{
			Preconditions: &metav1.Preconditions{UID: &pod.UID, ResourceVersion: &pod.ResourceVersion},
		},
	}

	// A later attempt must be based on a fresh verification, even if the server sends Retry-After.
	err := client.CoreV1().RESTClient().Post().
		Namespace(pod.Namespace).Resource("pods").Name(pod.Name).SubResource("eviction").
		MaxRetries(0).Body(eviction).Do(ctx).Error()
	if err != nil {
		return fmt.Errorf("failed to evict Pod %q: %w", pod.Namespace+"/"+pod.Name, err)
	}
	return nil
}

// toleratesTaint checks if a given PodSpec tolerates a specific Taint.
func toleratesTaint(podSpec *corev1.PodSpec, taint corev1.Taint) bool {
	for _, toleration := range podSpec.Tolerations {
		if toleration.ToleratesTaint(logr.Discard(), &taint, false) {
			return true
		}
	}
	return false
}

// IsEvictedPod checks if a given Pod has been evicted.
// It returns true if the Pod's phase is "Failed" and the reason is "Evicted",
// otherwise, it returns false.
func IsEvictedPod(pod *corev1.Pod) bool {
	status := pod.Status
	if status.Phase == corev1.PodFailed && status.Reason == reasonEvicted {
		return true
	}
	return false
}

// CanBeRebalanced determines if a pod can be safely rebalanced.
// It checks various factors that might prevent safe rebalancing, such as:
// - Pod ownership by StatefulSet or DaemonSet
// - Use of local storage (emptyDir, hostPath)
// - Priority and QoS class
// Returns true if the pod can be safely rebalanced, false otherwise.
func CanBeRebalanced(pod *corev1.Pod) bool {
	// Check for ownership by StatefulSet or DaemonSet
	for _, owner := range pod.OwnerReferences {
		if owner.Kind == KindStatefulSet || owner.Kind == KindDaemonSet {
			return false
		}
	}

	// Check for local storage usage
	for _, volume := range pod.Spec.Volumes {
		// Avoid rebalancing pods with memory-based emptyDir volumes
		if volume.EmptyDir != nil && volume.EmptyDir.Medium == corev1.StorageMediumMemory {
			return false
		}

		// Avoid rebalancing pods with hostPath volumes
		if volume.HostPath != nil {
			return false
		}
	}

	// Check if pod has running init containers
	for _, initStatus := range pod.Status.InitContainerStatuses {
		if !initStatus.Ready {
			return false
		}
	}

	// Consider pod QoS class - Guaranteed pods should be handled more carefully
	// For Guaranteed pods, we could implement additional checks
	// or we could still rebalance them, but with lower priority
	// Currently, we allow rebalancing for all QoS classes

	return true
}

// FilterPods filters the given list of Pods using the provided filter function and returns a list of filtered Pods.
func FilterPods(list *corev1.PodList, filter func(*corev1.Pod) bool) []*corev1.Pod {
	var filtered []*corev1.Pod
	generics.Each(list.Items, func(item corev1.Pod) {
		if filter(&item) {
			filtered = append(filtered, &item)
		}
	})
	return filtered
}
