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

package kube

import (
	"context"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
)

const deploymentKind = "Deployment"

// Workload holds a live controller identity and the selectors its Pod members must satisfy.
type Workload struct {
	UID      types.UID
	kind     string
	name     string
	ns       string
	selector labels.Selector
	parent   *Workload
}

// GetWorkload resolves an operator-selected workload and verifies any controlling Deployment.
func GetWorkload(ctx context.Context, client kubernetes.Interface, ns, kind, name string) (*Workload, error) {
	apps := client.AppsV1()
	opts := metav1.GetOptions{}
	var object metav1.Object
	var selector *metav1.LabelSelector
	switch kind {
	case deploymentKind:
		deployment, err := apps.Deployments(ns).Get(ctx, name, opts)
		if err != nil {
			return nil, err
		}
		object, selector = deployment, deployment.Spec.Selector
	case "ReplicaSet":
		rs, err := apps.ReplicaSets(ns).Get(ctx, name, opts)
		if err != nil {
			return nil, err
		}
		if rs.Namespace != ns || rs.Name != name {
			return nil, fmt.Errorf("ReplicaSet identity does not match %s/%s", ns, name)
		}
		return VerifyReplicaSet(ctx, client, rs)
	case "StatefulSet":
		statefulSet, err := apps.StatefulSets(ns).Get(ctx, name, opts)
		if err != nil {
			return nil, err
		}
		object, selector = statefulSet, statefulSet.Spec.Selector
	case "DaemonSet":
		daemonSet, err := apps.DaemonSets(ns).Get(ctx, name, opts)
		if err != nil {
			return nil, err
		}
		object, selector = daemonSet, daemonSet.Spec.Selector
	default:
		return nil, fmt.Errorf("unsupported workload kind %q", kind)
	}
	if object.GetNamespace() != ns || object.GetName() != name {
		return nil, fmt.Errorf("%s identity does not match %s/%s", kind, ns, name)
	}
	return newWorkload(kind, object, selector)
}

func newWorkload(kind string, object metav1.Object, specSelector *metav1.LabelSelector) (*Workload, error) {
	if object.GetNamespace() == "" || object.GetName() == "" || object.GetUID() == "" ||
		object.GetDeletionTimestamp() != nil {
		return nil, fmt.Errorf("invalid live %s %s/%s", kind, object.GetNamespace(), object.GetName())
	}
	selector, err := metav1.LabelSelectorAsSelector(specSelector)
	if err != nil {
		return nil, fmt.Errorf("invalid %s selector: %w", kind, err)
	}
	if specSelector == nil || selector.Empty() {
		return nil, fmt.Errorf("missing %s selector", kind)
	}
	return &Workload{
		UID: object.GetUID(), kind: kind, name: object.GetName(), ns: object.GetNamespace(), selector: selector,
	}, nil
}

// VerifyReplicaSet validates a ReplicaSet returned by the API server and its controlling Deployment, if any.
func VerifyReplicaSet(ctx context.Context, client kubernetes.Interface, rs *appsv1.ReplicaSet) (*Workload, error) {
	workload, err := newWorkload("ReplicaSet", rs, rs.Spec.Selector)
	if err != nil {
		return nil, err
	}
	owner, err := uniqueController(rs.OwnerReferences)
	if err != nil {
		return nil, err
	}
	if owner == nil {
		return workload, nil
	}
	if owner.Kind != deploymentKind {
		return nil, fmt.Errorf("unsupported ReplicaSet controller kind %q", owner.Kind)
	}
	parent, err := GetWorkload(ctx, client, rs.Namespace, owner.Kind, owner.Name)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve controlling Deployment: %w", err)
	}
	if parent.UID != owner.UID || !parent.selector.Matches(labels.Set(rs.Labels)) {
		return nil, fmt.Errorf("ReplicaSet does not match controlling Deployment identity and selector")
	}
	workload.parent = parent
	return workload, nil
}

func uniqueController(refs []metav1.OwnerReference) (*metav1.OwnerReference, error) {
	var owner *metav1.OwnerReference
	for i := range refs {
		ref := &refs[i]
		if ref.Controller == nil || !*ref.Controller {
			continue
		}
		if owner != nil || ref.APIVersion != appsv1.SchemeGroupVersion.String() || ref.Name == "" || ref.UID == "" {
			return nil, fmt.Errorf("invalid controlling reference")
		}
		owner = ref
	}
	return owner, nil
}

func (w *Workload) controls(namespace string, owner *metav1.OwnerReference) bool {
	return owner != nil && w.ns == namespace && w.kind == owner.Kind && w.name == owner.Name && w.UID == owner.UID
}

// SameIdentity reports whether the workload and its optional parent still have the same identities.
func (w *Workload) SameIdentity(other *Workload) bool {
	if w == nil || other == nil {
		return w == other
	}
	return w.UID == other.UID && w.kind == other.kind && w.ns == other.ns && w.name == other.name &&
		w.parent.SameIdentity(other.parent)
}

// MatchesPod reports direct membership and, for a Deployment-controlled ReplicaSet, selector agreement with both.
func (w *Workload) MatchesPod(pod *corev1.Pod) bool {
	owner, err := uniqueController(pod.OwnerReferences)
	if err != nil || !w.controls(pod.Namespace, owner) || !w.selector.Matches(labels.Set(pod.Labels)) {
		return false
	}
	return w.parent == nil || w.parent.selector.Matches(labels.Set(pod.Labels))
}

// MemberPods returns Pods whose live controller chain and selectors match the workload.
func (w *Workload) MemberPods(
	ctx context.Context, client kubernetes.Interface, pods []*corev1.Pod,
) ([]*corev1.Pod, error) {
	var members []*corev1.Pod
	replicaSets := make(map[string]*Workload)
	for _, pod := range pods {
		if w.kind != deploymentKind {
			if w.MatchesPod(pod) {
				members = append(members, pod)
			}
			continue
		}
		owner, err := uniqueController(pod.OwnerReferences)
		if err != nil || owner == nil || owner.Kind != "ReplicaSet" || pod.Namespace != w.ns ||
			!w.selector.Matches(labels.Set(pod.Labels)) {
			continue
		}
		rs, lookedUp := replicaSets[owner.Name]
		if !lookedUp {
			rs, err = w.deploymentReplicaSet(ctx, client, owner.Name)
			if err != nil {
				return nil, err
			}
			replicaSets[owner.Name] = rs
		}
		if rs != nil && rs.MatchesPod(pod) {
			members = append(members, pod)
		}
	}
	return members, nil
}

func (w *Workload) deploymentReplicaSet(
	ctx context.Context, client kubernetes.Interface, name string,
) (*Workload, error) {
	rs, err := client.AppsV1().ReplicaSets(w.ns).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to resolve ReplicaSet %s/%s: %w", w.ns, name, err)
	}
	if rs.Name != name || !w.selector.Matches(labels.Set(rs.Labels)) {
		return nil, nil
	}
	owner, err := uniqueController(rs.OwnerReferences)
	if err != nil || !w.controls(rs.Namespace, owner) {
		return nil, nil
	}
	workload, err := newWorkload("ReplicaSet", rs, rs.Spec.Selector)
	if err != nil {
		return nil, nil
	}
	workload.parent = w
	return workload, nil
}

// RollingReplicaSet reports whether the same live Deployment controls another active ReplicaSet.
func (w *Workload) RollingReplicaSet(replicaSets []*appsv1.ReplicaSet) bool {
	if w.parent == nil {
		return false
	}
	for _, rs := range replicaSets {
		if rs.UID == "" || rs.UID == w.UID || rs.Spec.Replicas == nil || *rs.Spec.Replicas == 0 {
			continue
		}
		owner, err := uniqueController(rs.OwnerReferences)
		if err == nil && w.parent.controls(rs.Namespace, owner) && w.parent.selector.Matches(labels.Set(rs.Labels)) {
			return true
		}
	}
	return false
}
