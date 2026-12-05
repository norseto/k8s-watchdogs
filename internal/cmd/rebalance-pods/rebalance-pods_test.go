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

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/norseto/k8s-watchdogs/internal/pkg/validation"
	"github.com/norseto/k8s-watchdogs/internal/rebalancer"
	"github.com/norseto/k8s-watchdogs/pkg/kube/client"
	"github.com/norseto/k8s-watchdogs/pkg/logger"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	fakerest "k8s.io/client-go/rest/fake"
	ktesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
)

func schedulableNode(name string) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status: corev1.NodeStatus{
			Allocatable: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("2000m"),
				corev1.ResourceMemory: resource.MustParse("8Gi"),
			},
		},
	}
}

func readyPod(name, node string, owner metav1.OwnerReference) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:            name,
			Namespace:       "default",
			UID:             types.UID(name + "-uid"),
			ResourceVersion: "100",
			Labels:          map[string]string{"workload": owner.Name, "app": "web"},
			OwnerReferences: []metav1.OwnerReference{owner},
		},
		Spec: corev1.PodSpec{NodeName: node},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			Conditions: []corev1.PodCondition{{
				Type:   corev1.PodReady,
				Status: corev1.ConditionTrue,
			}},
		},
	}
}

func rebalanceOwner(kind, name string, uid types.UID) metav1.OwnerReference {
	controller := true
	return metav1.OwnerReference{APIVersion: "apps/v1", Kind: kind, Name: name, UID: uid, Controller: &controller}
}

func rebalanceReplicaSet(name string, count int32) *appsv1.ReplicaSet {
	return &appsv1.ReplicaSet{
		TypeMeta: metav1.TypeMeta{APIVersion: "apps/v1", Kind: "ReplicaSet"},
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: "default", UID: types.UID(name + "-uid"), Labels: map[string]string{"app": "web"},
		},
		Spec: appsv1.ReplicaSetSpec{
			Replicas: &count, Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"workload": name}},
		},
		Status: appsv1.ReplicaSetStatus{Replicas: count, ReadyReplicas: count},
	}
}

func TestRebalanceEvictionRequests(t *testing.T) {
	for _, test := range []struct {
		name     string
		rate     float32
		change   func(*rebalanceAPI)
		want     []string
		reported int
	}{
		{name: "rate one", rate: .25, want: []string{"web-0"}, reported: 1},
		{name: "rate three", rate: .5, want: []string{"web-0", "web-1", "web-2"}, reported: 1},
		{name: "PDB rejection", rate: .5, change: func(api *rebalanceAPI) { api.rejectAt = 1 }, want: []string{"web-0"}},
		{name: "success then PDB rejection", rate: .5, change: func(api *rebalanceAPI) {
			api.rejectAt = 2
		}, want: []string{"web-0", "web-1"}, reported: 1},
		{name: "continue with another target", rate: .25, change: func(api *rebalanceAPI) {
			api.rejectAt, api.secondTarget = 1, true
		}, want: []string{"web-0", "other-0"}, reported: 1},
		{name: "replica count changed", rate: .5, change: func(api *rebalanceAPI) { api.changeDesired = true }},
		{name: "ready status count dropped", rate: .5, change: func(api *rebalanceAPI) { api.fewerReady = true }},
		{name: "candidate replaced", rate: .5, change: func(api *rebalanceAPI) { api.changeUID = true }},
		{name: "candidate resourceVersion changed", rate: .5, change: func(api *rebalanceAPI) { api.changeVersion = true }},
		{name: "candidate node changed", rate: .5, change: func(api *rebalanceAPI) { api.changeNode = true }},
		{name: "verified Ready member lost", rate: .5, change: func(api *rebalanceAPI) { api.loseMember = true }},
		{name: "rolling update began", rate: .5, change: func(api *rebalanceAPI) { api.rolling = true }},
		{name: "ReplicaSet labels disagree", rate: .5, change: func(api *rebalanceAPI) { api.badRSLabels = true }},
		{name: "one cordoned node remains", rate: .5, change: func(api *rebalanceAPI) { api.cordon = true }},
	} {
		t.Run(test.name, func(t *testing.T) {
			api := &rebalanceAPI{t: t}
			if test.change != nil {
				test.change(api)
			}
			client, err := kubernetes.NewForConfigAndClient(
				&rest.Config{Host: "https://kubernetes.example"}, fakerest.CreateHTTPClient(api.request),
			)
			require.NoError(t, err)
			var logs bytes.Buffer
			ctx := logger.WithContext(t.Context(), zap.New(zap.WriteTo(&logs)))
			require.NoError(t, rebalancePods(ctx, client, "default", test.rate))
			assert.Equal(t, test.want, api.evicted)
			if len(test.want) != 0 {
				assert.Equal(t, test.reported, reportedRebalances(t, logs.Bytes()))
			}
		})
	}
}

func reportedRebalances(t *testing.T, logs []byte) int {
	t.Helper()
	for _, line := range bytes.Split(bytes.TrimSpace(logs), []byte("\n")) {
		var entry struct {
			Message string `json:"msg"`
			Count   int    `json:"count"`
		}
		require.NoError(t, json.Unmarshal(line, &entry))
		if entry.Message == "Rebalanced replicasets" {
			return entry.Count
		}
	}
	t.Fatal("rebalance report is missing")
	return 0
}

type rebalanceAPI struct {
	t             *testing.T
	rsLists       int
	nodeLists     int
	podLists      int
	evicted       []string
	rejectAt      int
	secondTarget  bool
	changeDesired bool
	fewerReady    bool
	changeUID     bool
	changeVersion bool
	changeNode    bool
	loseMember    bool
	rolling       bool
	badRSLabels   bool
	cordon        bool
}

func (api *rebalanceAPI) request(request *http.Request) (*http.Response, error) {
	const apps = "/apis/apps/v1/namespaces/default/"
	const pods = "/api/v1/namespaces/default/pods"
	var response any
	code := http.StatusOK
	switch {
	case request.Method == http.MethodPost:
		var ev policyv1.Eviction
		require.NoError(api.t, json.NewDecoder(request.Body).Decode(&ev))
		assert.Equal(api.t, pods+"/"+ev.Name+"/eviction", request.URL.Path)
		assert.Equal(api.t, "default", ev.Namespace)
		require.NotNil(api.t, ev.DeleteOptions)
		require.NotNil(api.t, ev.DeleteOptions.Preconditions)
		require.NotNil(api.t, ev.DeleteOptions.Preconditions.UID)
		require.NotNil(api.t, ev.DeleteOptions.Preconditions.ResourceVersion)
		assert.EqualValues(api.t, ev.Name+"-uid", *ev.DeleteOptions.Preconditions.UID)
		assert.Equal(api.t, "100", *ev.DeleteOptions.Preconditions.ResourceVersion)
		api.evicted = append(api.evicted, ev.Name)
		status := metav1.Status{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"}, Status: metav1.StatusSuccess}
		if len(api.evicted) == api.rejectAt {
			code, status.Status, status.Reason = http.StatusTooManyRequests, metav1.StatusFailure, metav1.StatusReasonTooManyRequests
			status.Message = "budget rejection"
		}
		response = status
	case request.Method != http.MethodGet:
		api.t.Fatalf("unexpected request %s %s", request.Method, request.URL.Path)
	case request.URL.Path == "/api/v1/nodes":
		api.nodeLists++
		n1, n2 := schedulableNode("node1"), schedulableNode("node2")
		items := []corev1.Node{*n1, *n2}
		if api.cordon && api.nodeLists > 1 {
			n1.Spec.Unschedulable = true
			items = []corev1.Node{*n1}
		}
		response = &corev1.NodeList{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "NodeList"}, Items: items}
	case request.URL.Path == apps+"replicasets":
		response = api.replicaSets()
	case request.URL.Path == apps+"deployments/web":
		response = appsv1.Deployment{
			TypeMeta:   metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"},
			ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "default", UID: "deploy-uid"},
			Spec:       appsv1.DeploymentSpec{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}}},
		}
	case request.URL.Path == pods:
		response = api.pods()
	default:
		api.t.Fatalf("unexpected request %s %s", request.Method, request.URL.Path)
	}
	recorder := httptest.NewRecorder()
	recorder.Header().Set("Content-Type", "application/json")
	recorder.WriteHeader(code)
	if err := json.NewEncoder(recorder).Encode(response); err != nil {
		return nil, err
	}
	return recorder.Result(), nil
}

func (api *rebalanceAPI) replicaSets() *appsv1.ReplicaSetList {
	api.rsLists++
	rs := rebalanceReplicaSet("web-rs", 6)
	owner := rebalanceOwner("Deployment", "web", "deploy-uid")
	rs.OwnerReferences = []metav1.OwnerReference{owner}
	if api.badRSLabels {
		rs.Labels = map[string]string{"app": "other"}
	}
	if api.rsLists > 1 && api.changeDesired {
		*rs.Spec.Replicas = 5
		rs.Status.Replicas, rs.Status.ReadyReplicas = 5, 5
	}
	if api.rsLists > 1 && api.fewerReady {
		rs.Status.ReadyReplicas = 5
	}
	items := []appsv1.ReplicaSet{*rs}
	if api.rsLists > 1 && api.rolling {
		sibling := rebalanceReplicaSet("web-new-rs", 1)
		sibling.OwnerReferences = []metav1.OwnerReference{owner}
		items = append(items, *sibling)
	}
	if api.secondTarget {
		items = append(items, *rebalanceReplicaSet("other-rs", 6))
	}
	return &appsv1.ReplicaSetList{TypeMeta: metav1.TypeMeta{APIVersion: "apps/v1", Kind: "ReplicaSetList"}, Items: items}
}

func (api *rebalanceAPI) pods() *corev1.PodList {
	api.podLists++
	items := make([]corev1.Pod, 0, 6)
	for i := range 6 {
		pod := readyPod(fmt.Sprintf("web-%d", i), "node1", rebalanceOwner("ReplicaSet", "web-rs", "web-rs-uid"))
		if api.podLists > 1 && i == 0 {
			if api.changeUID {
				pod.UID = "new-uid"
			}
			if api.changeVersion {
				pod.ResourceVersion = "101"
			}
			if api.changeNode {
				pod.Spec.NodeName = "node2"
			}
			if api.loseMember {
				pod.OwnerReferences[0].Controller = nil
			}
		}
		items = append(items, *pod)
	}
	if api.secondTarget {
		for i := range 6 {
			pod := readyPod(fmt.Sprintf("other-%d", i), "node1", rebalanceOwner("ReplicaSet", "other-rs", "other-rs-uid"))
			items = append(items, *pod)
		}
	}
	return &corev1.PodList{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "PodList"}, Items: items}
}

type fakeRebalancer struct {
	result bool
	err    error
}

func (f fakeRebalancer) Rebalance(context.Context, kubernetes.Interface) (bool, error) {
	return f.result, f.err
}

func TestRebalancePods_NoNodes(t *testing.T) {
	ctx := context.Background()
	client := fake.NewSimpleClientset()

	err := rebalancePods(ctx, client, "default", .25)
	assert.NoError(t, err)
}

func TestRebalancePods_NoReplicaSets(t *testing.T) {
	ctx := context.Background()
	testNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-node",
		},
	}
	client := fake.NewSimpleClientset(testNode)

	err := rebalancePods(ctx, client, "default", .25)
	assert.NoError(t, err)
}

func TestRebalancePods_ReplicaSetUnderRollingUpdate(t *testing.T) {
	ctx := context.Background()
	testNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-node",
		},
	}

	replicas := int32(1)
	testRS := &appsv1.ReplicaSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-rs",
			Namespace: "default",
			UID:       "1234567890",
			Annotations: map[string]string{
				"kubectl.kubernetes.io/last-applied-configuration": "{}",
			},
			OwnerReferences: []metav1.OwnerReference{
				{
					Kind: "Deployment",
					Name: "test-job",
					UID:  "abcdefghij",
				},
				{
					Kind: "Deployment",
					Name: "test-job-w",
					UID:  "abcdefghij",
				},
			},
		},
		Status: appsv1.ReplicaSetStatus{
			ObservedGeneration: 1,
		},
		Spec: appsv1.ReplicaSetSpec{
			Replicas: &replicas,
		},
	}
	testPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pod",
			Namespace: "default",
			OwnerReferences: []metav1.OwnerReference{
				{
					Kind: "Job",
					Name: "test-job",
					UID:  "1234567890",
				},
			},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			Conditions: []corev1.PodCondition{
				{
					Type:   corev1.PodReady,
					Status: corev1.ConditionTrue,
				},
			},
		},
	}
	client := fake.NewSimpleClientset(testNode, testRS, testPod)

	err := rebalancePods(ctx, client, "default", .25)
	assert.NoError(t, err)
}

func TestRebalancePods_PodNotReadyRunning(t *testing.T) {
	ctx := context.Background()
	testNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-node",
		},
	}
	testRS := &appsv1.ReplicaSet{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-rs",
		},
	}
	testPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-pod",
			OwnerReferences: []metav1.OwnerReference{
				{
					Kind: "ReplicaSet",
					Name: "test-rs",
				},
			},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodPending,
		},
	}
	client := fake.NewSimpleClientset(testNode, testRS, testPod)

	err := rebalancePods(ctx, client, "default", .25)
	assert.NoError(t, err)
}

func TestRebalancePods_ListNodesError(t *testing.T) {
	ctx := context.Background()
	client := fake.NewSimpleClientset()
	listErr := errors.New("list nodes fail")
	client.PrependReactor("list", "nodes", func(action ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, listErr
	})

	err := rebalancePods(ctx, client, "default", .25)
	if err == nil || !strings.Contains(err.Error(), "failed to list nodes") {
		t.Fatalf("expected wrapped list nodes error, got %v", err)
	}
}

func TestRebalancePods_ListReplicaSetsError(t *testing.T) {
	ctx := context.Background()
	client := fake.NewSimpleClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node"}})
	listErr := errors.New("list rs fail")
	client.PrependReactor("list", "replicasets", func(action ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, listErr
	})

	err := rebalancePods(ctx, client, "default", .25)
	if err == nil || !strings.Contains(err.Error(), "failed to get replicasets") {
		t.Fatalf("expected wrapped replicasets error, got %v", err)
	}
}

func TestRebalancePods_ListPodsError(t *testing.T) {
	ctx := context.Background()
	replicas := int32(1)
	rs := &appsv1.ReplicaSet{
		ObjectMeta: metav1.ObjectMeta{Name: "rs", Namespace: "default", UID: "uid"},
		Spec:       appsv1.ReplicaSetSpec{Replicas: &replicas},
		Status:     appsv1.ReplicaSetStatus{Replicas: 1},
	}
	client := fake.NewSimpleClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node"}}, rs)
	listErr := errors.New("list pods fail")
	client.PrependReactor("list", "pods", func(action ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, listErr
	})

	err := rebalancePods(ctx, client, "default", .25)
	if err == nil || !strings.Contains(err.Error(), "failed to list pods") {
		t.Fatalf("expected wrapped pods error, got %v", err)
	}
}

func TestNewCommandInvalidNamespace(t *testing.T) {
	cmd := NewCommand()
	ctx := logger.WithContext(context.Background(), zap.New())
	ctx = client.WithContext(ctx, &client.Options{})
	cmd.SetContext(ctx)
	cmd.SetArgs([]string{"--namespace", "Invalid_Namespace"})

	err := cmd.Execute()
	if err == nil {
		t.Fatalf("expected namespace validation error")
	}
	if !strings.Contains(err.Error(), "invalid namespace") {
		t.Fatalf("expected invalid namespace message, got %v", err)
	}
}

func TestNewCommandClientError(t *testing.T) {
	t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "missing", "config"))
	t.Setenv("HOME", filepath.Join(t.TempDir(), "home"))

	cmd := NewCommand()
	ctx := logger.WithContext(context.Background(), zap.New())
	ctx = client.WithContext(ctx, &client.Options{})
	cmd.SetContext(ctx)
	cmd.SetArgs([]string{"--rate", "0.5"})

	err := cmd.Execute()
	if err == nil {
		t.Fatalf("expected client creation error")
	}
	if !strings.Contains(err.Error(), "failed to create client") {
		t.Fatalf("expected client creation error message, got %v", err)
	}
}

func TestNewCommandInvalidRate(t *testing.T) {
	cmd := NewCommand()
	ctx := logger.WithContext(context.Background(), zap.New())
	cmd.SetContext(ctx)
	cmd.SetArgs([]string{"--rate", "1.5"})

	err := cmd.Execute()
	if err == nil {
		t.Fatalf("expected rate validation error")
	}
	if !strings.Contains(err.Error(), "rate") {
		t.Fatalf("expected error mentioning rate, got %v", err)
	}
}

func TestRebalancePods_PodNotOwnedByReplicaSet(t *testing.T) {
	ctx := context.Background()
	testNode := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-node",
		},
	}
	testRS := &appsv1.ReplicaSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-rs",
			Namespace: "default",
			UID:       "0123456789",
		},
	}
	testPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pod",
			Namespace: "default",
			OwnerReferences: []metav1.OwnerReference{
				{
					Kind: "Job",
					Name: "test-job",
					UID:  "9876543210",
				},
			},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			Conditions: []corev1.PodCondition{
				{
					Type:   corev1.PodReady,
					Status: corev1.ConditionTrue,
				},
			},
		},
	}
	client := fake.NewSimpleClientset(testNode, testRS, testPod)

	err := rebalancePods(ctx, client, "default", .25)
	assert.NoError(t, err)
}

func TestRebalancePods_NoNeedToRebalance(t *testing.T) {
	ctx := context.Background()

	node1 := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node1"}}
	node2 := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node2"}}

	replicas := int32(2)
	rs := &appsv1.ReplicaSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "rs",
			Namespace: "default",
			UID:       "rs-uid",
		},
		Spec: appsv1.ReplicaSetSpec{
			Replicas: &replicas,
		},
		Status: appsv1.ReplicaSetStatus{
			Replicas: 2,
		},
	}

	pod1 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pod1",
			Namespace: "default",
			OwnerReferences: []metav1.OwnerReference{
				{
					Kind: "ReplicaSet",
					Name: rs.Name,
					UID:  rs.UID,
				},
			},
		},
		Spec: corev1.PodSpec{NodeName: node1.Name},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			Conditions: []corev1.PodCondition{
				{
					Type:   corev1.PodReady,
					Status: corev1.ConditionTrue,
				},
			},
		},
	}

	pod2 := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "pod2",
			Namespace: "default",
			OwnerReferences: []metav1.OwnerReference{
				{
					Kind: "ReplicaSet",
					Name: rs.Name,
					UID:  rs.UID,
				},
			},
		},
		Spec: corev1.PodSpec{NodeName: node2.Name},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			Conditions: []corev1.PodCondition{
				{
					Type:   corev1.PodReady,
					Status: corev1.ConditionTrue,
				},
			},
		},
	}

	client := fake.NewSimpleClientset(node1, node2, rs, pod1, pod2)
	client.PrependReactor("delete", "pods", func(action ktesting.Action) (bool, runtime.Object, error) {
		t.Fatalf("unexpected delete action: %#v", action)
		return true, nil, nil
	})

	err := rebalancePods(ctx, client, "default", .25)
	assert.NoError(t, err)
}

func TestRebalancePods_LimitsMaxRebalancePerRun(t *testing.T) {
	ctx := context.Background()
	node1 := schedulableNode("node1")
	node2 := schedulableNode("node2")
	client := fake.NewSimpleClientset(node1, node2)
	originalLimit := maxRebalancePerRun
	maxRebalancePerRun = 10
	t.Cleanup(func() { maxRebalancePerRun = originalLimit })

	total := 105
	replicaItems := make([]appsv1.ReplicaSet, total)
	podItems := make([]corev1.Pod, total)
	for i := 0; i < total; i++ {
		name := fmt.Sprintf("rs-%d", i)
		replicas := int32(1)
		replicaItems[i] = appsv1.ReplicaSet{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", UID: types.UID(name)},
			Spec:       appsv1.ReplicaSetSpec{Replicas: &replicas},
			Status:     appsv1.ReplicaSetStatus{Replicas: 1},
		}
		owner := metav1.OwnerReference{Kind: "ReplicaSet", Name: name, UID: types.UID(name)}
		podItems[i] = *readyPod(fmt.Sprintf("pod-%d", i), node1.Name, owner)
	}

	client.PrependReactor("list", "replicasets", func(action ktesting.Action) (bool, runtime.Object, error) {
		return true, &appsv1.ReplicaSetList{Items: replicaItems}, nil
	})
	client.PrependReactor("list", "pods", func(action ktesting.Action) (bool, runtime.Object, error) {
		return true, &corev1.PodList{Items: podItems}, nil
	})

	err := rebalancePods(ctx, client, "default", .25)
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
}

func TestRebalancePods_SkipsInvalidReplicaState(t *testing.T) {
	ctx := context.Background()
	replicas := int32(1)
	rs := &appsv1.ReplicaSet{
		ObjectMeta: metav1.ObjectMeta{Name: "rs", Namespace: "default"},
		Spec:       appsv1.ReplicaSetSpec{Replicas: &replicas},
		Status:     appsv1.ReplicaSetStatus{Replicas: 1},
	}
	client := fake.NewSimpleClientset(schedulableNode("node"), rs)

	originalCandidate := getCandidatePodsFunc
	getCandidatePodsFunc = func(ctx context.Context, c kubernetes.Interface, ns string, nodes []*corev1.Node, replicas []*appsv1.ReplicaSet) ([]*rebalancer.ReplicaState, error) {
		return []*rebalancer.ReplicaState{
			nil,
			{Replicaset: replicas[0]},
		}, nil
	}
	t.Cleanup(func() { getCandidatePodsFunc = originalCandidate })

	originalReb := newRebalancerFunc
	newRebalancerFunc = func(ctx context.Context, current *rebalancer.ReplicaState, rate float32) rebalancerRunner {
		return fakeRebalancer{result: false, err: nil}
	}
	t.Cleanup(func() { newRebalancerFunc = originalReb })

	err := rebalancePods(ctx, client, "default", .25)
	if err != nil {
		t.Fatalf("expected nil error, got %v", err)
	}
}

func TestRebalancePods_LimitsRebalanceLoop(t *testing.T) {
	ctx := context.Background()
	replicas := int32(1)
	rs := &appsv1.ReplicaSet{
		ObjectMeta: metav1.ObjectMeta{Name: "rs", Namespace: "default"},
		Spec:       appsv1.ReplicaSetSpec{Replicas: &replicas},
		Status:     appsv1.ReplicaSetStatus{Replicas: 1},
	}
	client := fake.NewSimpleClientset(schedulableNode("node"), rs)

	originalLimit := maxRebalancePerRun
	maxRebalancePerRun = 1
	t.Cleanup(func() { maxRebalancePerRun = originalLimit })

	originalCandidate := getCandidatePodsFunc
	getCandidatePodsFunc = func(ctx context.Context, c kubernetes.Interface, ns string, nodes []*corev1.Node, replicas []*appsv1.ReplicaSet) ([]*rebalancer.ReplicaState, error) {
		return []*rebalancer.ReplicaState{
			{Replicaset: replicas[0]},
			{Replicaset: replicas[0]},
		}, nil
	}
	t.Cleanup(func() { getCandidatePodsFunc = originalCandidate })

	var calls int
	originalReb := newRebalancerFunc
	newRebalancerFunc = func(ctx context.Context, current *rebalancer.ReplicaState, rate float32) rebalancerRunner {
		calls++
		return fakeRebalancer{result: false, err: nil}
	}
	t.Cleanup(func() { newRebalancerFunc = originalReb })

	err := rebalancePods(ctx, client, "default", .25)
	if err != nil {
		t.Fatalf("expected nil error, got %v", err)
	}
	if calls != 1 {
		t.Fatalf("expected rebalancer to be invoked once, got %d", calls)
	}
}

// TestNewCommand verifies default flags and validations
func TestNewCommand(t *testing.T) {
	cmd := NewCommand()
	assert.Equal(t, "rebalance-pods", cmd.Use)

	nsFlag := cmd.Flag("namespace")
	if assert.NotNil(t, nsFlag) {
		assert.Equal(t, metav1.NamespaceDefault, nsFlag.DefValue)
		assert.Equal(t, "namespace", nsFlag.Usage)
	}

	rateFlag := cmd.Flag("rate")
	if assert.NotNil(t, rateFlag) {
		assert.Equal(t, "0.25", rateFlag.DefValue)
		assert.Equal(t, "max rebalance rate", rateFlag.Usage)
	}

	// invalid namespace
	err := cmd.Flags().Set("namespace", "invalid#ns")
	assert.NoError(t, err)
	err = cmd.Execute()
	assert.Error(t, err)

	// invalid rate
	cmd = NewCommand()
	err = cmd.Flags().Set("rate", "1.5")
	assert.NoError(t, err)
	err = cmd.Execute()
	assert.Error(t, err)
}

func TestNewCommand_ClientsetError(t *testing.T) {
	missingKubeconfig := filepath.Join(t.TempDir(), "non-existent", "config")
	t.Setenv("KUBECONFIG", missingKubeconfig)

	cmd := NewCommand()
	cmd.SetArgs([]string{})

	err := cmd.Execute()
	if assert.Error(t, err) {
		assert.Contains(t, err.Error(), "failed to create client")
	}
}

func TestValidateNamespace(t *testing.T) {
	assert.Error(t, validation.ValidateNamespace(""))
	assert.Error(t, validation.ValidateNamespace("Invalid*"))
	assert.NoError(t, validation.ValidateNamespace("test-ns"))
}

func TestGetTargetReplicaSets(t *testing.T) {
	ctx := context.Background()
	r1rep := int32(2)
	validRS := &appsv1.ReplicaSet{
		ObjectMeta: metav1.ObjectMeta{Name: "valid", Namespace: "default"},
		Spec:       appsv1.ReplicaSetSpec{Replicas: &r1rep},
		Status:     appsv1.ReplicaSetStatus{Replicas: 2},
	}
	invalidRS := &appsv1.ReplicaSet{
		ObjectMeta: metav1.ObjectMeta{Name: "invalid", Namespace: "default"},
		Spec:       appsv1.ReplicaSetSpec{Replicas: &r1rep},
		Status:     appsv1.ReplicaSetStatus{Replicas: 1},
	}
	client := fake.NewSimpleClientset(validRS, invalidRS)
	rs, err := getTargetReplicaSets(ctx, client, "default")
	assert.NoError(t, err)
	if assert.Len(t, rs, 1) {
		assert.Equal(t, "valid", rs[0].Name)
	}

	client = fake.NewSimpleClientset()
	client.PrependReactor("list", "replicasets", func(action ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, assert.AnError
	})
	_, err = getTargetReplicaSets(ctx, client, "default")
	assert.Error(t, err)
}

func TestGetCandidatePods(t *testing.T) {
	ctx := context.Background()
	node1 := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node1"}}
	node2 := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node2"}}
	rs := rebalanceReplicaSet("rs", 2)
	owner := rebalanceOwner("ReplicaSet", rs.Name, rs.UID)
	goodPod := readyPod("good", "node1", owner)
	notReady := readyPod("notready", "node1", owner)
	notReady.Status.Phase = corev1.PodPending
	hostPath := readyPod("host", "node2", owner)
	hostPath.Spec.Volumes = []corev1.Volume{
		{Name: "h", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/tmp"}}},
	}
	badSelector := readyPod("bad-selector", "node1", owner)
	badSelector.Labels["workload"] = "other"
	badOwner := readyPod("bad-owner", "node1", owner)
	badOwner.OwnerReferences[0].APIVersion = "other/v1"
	duplicateOwner := readyPod("duplicate-owner", "node1", owner)
	duplicateOwner.OwnerReferences = append(duplicateOwner.OwnerReferences, owner)
	client := fake.NewSimpleClientset(node1, node2, rs, goodPod, notReady, hostPath, badSelector, badOwner, duplicateOwner)
	nodes := []*corev1.Node{node1, node2}
	rsList := []*appsv1.ReplicaSet{rs}
	ret, err := getCandidatePods(ctx, client, "default", nodes, rsList)
	assert.NoError(t, err)
	if assert.Len(t, ret, 1) {
		assert.Len(t, ret[0].PodStatus, 1)
		assert.Equal(t, "good", ret[0].PodStatus[0].Pod.Name)
		assert.Equal(t, 2, len(ret[0].Nodes))
	}

	client = fake.NewSimpleClientset()
	client.PrependReactor("list", "pods", func(action ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, assert.AnError
	})
	_, err = getCandidatePods(ctx, client, "default", nodes, rsList)
	assert.Error(t, err)
}

func TestRebalancePods_ErrorCases(t *testing.T) {
	ctx := context.Background()
	client := fake.NewSimpleClientset()
	client.PrependReactor("list", "nodes", func(action ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, assert.AnError
	})
	err := rebalancePods(ctx, client, "default", .25)
	assert.Error(t, err)

	client = fake.NewSimpleClientset()
	client.PrependReactor("list", "replicasets", func(action ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, assert.AnError
	})
	err = rebalancePods(ctx, client, "default", .25)
	assert.Error(t, err)

	client = fake.NewSimpleClientset()
	client.PrependReactor("list", "pods", func(action ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, assert.AnError
	})
	err = rebalancePods(ctx, client, "default", .25)
	assert.Error(t, err)
}
