/*
MIT License

Copyright (c) 2024 Norihiro Seto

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
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	testclient "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	fakerest "k8s.io/client-go/rest/fake"
	k8stesting "k8s.io/client-go/testing"
)

func TestIsPodReadyRunning(t *testing.T) {
	tests := []struct {
		description string
		pod         corev1.Pod
		expected    bool
	}{
		{"Pod ready and running", corev1.Pod{
			Status: corev1.PodStatus{
				Phase: corev1.PodRunning,
				Conditions: []corev1.PodCondition{{
					Type: corev1.PodReady, Status: corev1.ConditionTrue,
				}},
			},
		}, true},
		{"Pod not running", corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodPending}}, false},
		{"Pod running but not ready", corev1.Pod{
			Status: corev1.PodStatus{
				Phase: corev1.PodRunning,
				Conditions: []corev1.PodCondition{{
					Type: corev1.PodReady, Status: corev1.ConditionFalse,
				}},
			},
		}, false},
	}

	for _, test := range tests {
		t.Run(test.description, func(t *testing.T) {
			if IsPodReadyRunning(test.pod) != test.expected {
				t.Errorf("unexpected result for test %v", test.description)
			}
		})
	}
}

// TestDeletePod tests the DeletePod function
func TestDeletePod(t *testing.T) {
	ctx := context.TODO()

	// Define the namespace and name for our test pod.
	ns := "default"
	podName := "my-pod"

	// Create a fake client to mock API calls with.
	client := testclient.NewSimpleClientset()

	// Create a test pod.
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns,
			Name:      podName,
		},
	}

	_, err := client.CoreV1().Pods(ns).Create(ctx, pod, metav1.CreateOptions{})
	if err != nil {
		t.Errorf("Error creating the test pod: %s", err)
	}

	// We call our function DeletePod using our fake client, a new context, and our test pod.
	err = DeletePod(ctx, client, *pod)
	assert.Nil(t, err)

	// We then check if the pod was deleted.
	// If DeletePod works as expected, it should have deleted the pod, so this API call should return an error.
	pods, err := client.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{})
	assert.Nil(t, err)
	assert.Equal(t, 0, len(pods.Items))
}

func TestDeletePodError(t *testing.T) {
	ctx := context.Background()
	client := testclient.NewSimpleClientset()
	deleteErr := fmt.Errorf("delete failed")
	client.PrependReactor("delete", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, deleteErr
	})

	pod := corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "fail"}}
	err := DeletePod(ctx, client, pod)
	if err == nil {
		t.Fatalf("expected error when delete fails")
	}
	if !strings.Contains(err.Error(), "failed to delete Pod") {
		t.Fatalf("expected wrapped delete error, got %v", err)
	}
}

func TestEvictPod(t *testing.T) {
	pod := corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Namespace: "workloads", Name: "target-pod", UID: "pod-uid", ResourceVersion: "123",
	}}
	wantEviction := policyv1.Eviction{
		TypeMeta:   metav1.TypeMeta{APIVersion: "policy/v1", Kind: "Eviction"},
		ObjectMeta: metav1.ObjectMeta{Namespace: pod.Namespace, Name: pod.Name},
		DeleteOptions: &metav1.DeleteOptions{
			Preconditions: &metav1.Preconditions{UID: &pod.UID, ResourceVersion: &pod.ResourceVersion},
		},
	}
	tests := []struct {
		name      string
		rejection *apierrors.StatusError
	}{
		{name: "accepted"},
		{name: "PDB rejection", rejection: apierrors.NewTooManyRequests("disruption budget would be violated", 1)},
		{
			name:      "conflict",
			rejection: apierrors.NewConflict(corev1.Resource("pods"), pod.Name, fmt.Errorf("precondition failed")),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			requests := 0
			httpClient := fakerest.CreateHTTPClient(func(request *http.Request) (*http.Response, error) {
				requests++
				assert.Equal(t, http.MethodPost, request.Method)
				assert.Equal(t, "/api/v1/namespaces/workloads/pods/target-pod/eviction", request.URL.Path)
				var eviction policyv1.Eviction
				assert.NoError(t, json.NewDecoder(request.Body).Decode(&eviction))
				assert.Equal(t, wantEviction, eviction)

				response := httptest.NewRecorder()
				status := metav1.Status{Status: metav1.StatusSuccess, Code: http.StatusOK}
				if requests == 1 && test.rejection != nil {
					status = test.rejection.ErrStatus
					if status.Reason == metav1.StatusReasonTooManyRequests {
						response.Header().Set("Retry-After", "1")
					}
				}
				status.TypeMeta = metav1.TypeMeta{APIVersion: "v1", Kind: "Status"}
				response.Header().Set("Content-Type", "application/json")
				response.WriteHeader(int(status.Code))
				if err := json.NewEncoder(response).Encode(status); err != nil {
					return nil, err
				}
				return response.Result(), nil
			})
			client, err := kubernetes.NewForConfigAndClient(&rest.Config{Host: "https://kubernetes.example"}, httpClient)
			require.NoError(t, err)

			err = EvictPod(t.Context(), client, pod)

			assert.Equal(t, 1, requests)
			if test.rejection == nil {
				assert.NoError(t, err)
				return
			}
			assert.ErrorContains(t, err, `failed to evict Pod "workloads/target-pod"`)
			var apiErr *apierrors.StatusError
			require.ErrorAs(t, err, &apiErr)
			assert.Equal(t, test.rejection.ErrStatus.Reason, apiErr.ErrStatus.Reason)
		})
	}
}

func TestEvictPodRejectsIncompleteIdentity(t *testing.T) {
	tests := []struct {
		name     string
		identity metav1.ObjectMeta
	}{
		{"namespace", metav1.ObjectMeta{Name: "target-pod", UID: "pod-uid", ResourceVersion: "123"}},
		{"name", metav1.ObjectMeta{Namespace: "workloads", UID: "pod-uid", ResourceVersion: "123"}},
		{"UID", metav1.ObjectMeta{Namespace: "workloads", Name: "target-pod", ResourceVersion: "123"}},
		{"resourceVersion", metav1.ObjectMeta{Namespace: "workloads", Name: "target-pod", UID: "pod-uid"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			httpClient := fakerest.CreateHTTPClient(func(request *http.Request) (*http.Response, error) {
				t.Errorf("unexpected API request: %s %s", request.Method, request.URL.Path)
				return nil, fmt.Errorf("unexpected API request")
			})
			client, err := kubernetes.NewForConfigAndClient(&rest.Config{Host: "https://kubernetes.example"}, httpClient)
			require.NoError(t, err)

			err = EvictPod(t.Context(), client, corev1.Pod{ObjectMeta: test.identity})

			assert.ErrorContains(t, err, "namespace, name, UID and resourceVersion are required")
		})
	}
}

func TestToleratesTaint(t *testing.T) {
	myTaint := corev1.Taint{
		Key:   "myTaint",
		Value: "myValue",
	}

	tests := []struct {
		description string
		podSpec     *corev1.PodSpec
		expected    bool
	}{
		{"No tolerance for taint", &corev1.PodSpec{}, false},
		{"Toleration", &corev1.PodSpec{
			Tolerations: []corev1.Toleration{{
				Key: "myTaint", Operator: "Equal", Value: "myValue", Effect: "",
			}},
		}, true},
	}

	for _, test := range tests {
		t.Run(test.description, func(t *testing.T) {
			if toleratesTaint(test.podSpec, myTaint) != test.expected {
				t.Errorf("unexpected result for test %v", test.description)
			}
		})
	}
}

func TestIsEvicted(t *testing.T) {
	tests := []struct {
		name     string
		pod      corev1.Pod
		expected bool
	}{
		{
			name: "PodNotFailed",
			pod: corev1.Pod{
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
				},
			},
			expected: false,
		},
		{
			name: "PodFailedButNotEvicted",
			pod: corev1.Pod{
				Status: corev1.PodStatus{
					Phase:  corev1.PodFailed,
					Reason: "NotEvicted",
				},
			},
			expected: false,
		},
		{
			name: "PodFailedAndEvicted",
			pod: corev1.Pod{
				Status: corev1.PodStatus{
					Phase:  corev1.PodFailed,
					Reason: reasonEvicted,
				},
			},
			expected: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := IsEvictedPod(&tt.pod)
			if got != tt.expected {
				t.Errorf("IsEvicted() = %v, expected %v", got, tt.expected)
			}
		})
	}
}

func TestGetPodRequestResources(t *testing.T) {
	pod := corev1.Pod{
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    *resource.NewQuantity(2000, resource.DecimalSI),
							corev1.ResourceMemory: *resource.NewQuantity(4096, resource.DecimalSI),
						},
					},
				},
				{
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    *resource.NewQuantity(1000, resource.DecimalSI),
							corev1.ResourceMemory: *resource.NewQuantity(2048, resource.DecimalSI),
						},
					},
				},
			},
		},
	}

	expected := corev1.ResourceList{
		corev1.ResourceCPU:    *resource.NewQuantity(2000, resource.DecimalSI),
		corev1.ResourceMemory: *resource.NewQuantity(4096, resource.DecimalSI),
	}

	result := GetPodRequestResources(pod.Spec)

	if result.Cpu().Cmp(*expected.Cpu()) != 0 {
		t.Errorf("CPU resource mismatch, expected: %v, got: %v", expected.Cpu(), result.Cpu())
	}

	if result.Memory().Cmp(*expected.Memory()) != 0 {
		t.Errorf("Memory resource mismatch, expected: %v, got: %v", expected.Memory(), result.Memory())
	}
}

func TestGetPodRequestResourcesDefaults(t *testing.T) {
	pod := corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{{}}}}
	res := GetPodRequestResources(pod.Spec)
	if res.Cpu().Cmp(*resource.NewQuantity(0, resource.DecimalSI)) != 0 {
		t.Fatalf("expected zero cpu request, got %s", res.Cpu().String())
	}
	if res.Memory().Cmp(*resource.NewQuantity(0, resource.BinarySI)) != 0 {
		t.Fatalf("expected zero memory request, got %s", res.Memory().String())
	}
}
func TestCanBeRebalanced(t *testing.T) {
	tests := []struct {
		name     string
		pod      *corev1.Pod
		expected bool
	}{
		{
			name: "StatefulSet owned",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					OwnerReferences: []metav1.OwnerReference{{
						Kind: KindStatefulSet,
					}},
				},
			},
			expected: false,
		},
		{
			name: "DaemonSet owned",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					OwnerReferences: []metav1.OwnerReference{{
						Kind: KindDaemonSet,
					}},
				},
			},
			expected: false,
		},
		{
			name: "hostPath volume",
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					Volumes: []corev1.Volume{{
						VolumeSource: corev1.VolumeSource{
							HostPath: &corev1.HostPathVolumeSource{Path: "/data"},
						},
					}},
				},
			},
			expected: false,
		},
		{
			name: "memory emptyDir",
			pod: &corev1.Pod{
				Spec: corev1.PodSpec{
					Volumes: []corev1.Volume{{
						VolumeSource: corev1.VolumeSource{
							EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory},
						},
					}},
				},
			},
			expected: false,
		},
		{
			name:     "rebalancable pod",
			pod:      &corev1.Pod{},
			expected: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, CanBeRebalanced(tt.pod))
		})
	}
}

func TestFilterPods(t *testing.T) {
	readyPod := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "ready"},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			Conditions: []corev1.PodCondition{{
				Type:   corev1.PodReady,
				Status: corev1.ConditionTrue,
			}},
		},
	}

	notReadyPod := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "not-ready"},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			Conditions: []corev1.PodCondition{{
				Type:   corev1.PodReady,
				Status: corev1.ConditionFalse,
			}},
		},
	}

	pendingPod := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "pending"},
		Status: corev1.PodStatus{
			Phase: corev1.PodPending,
		},
	}

	list := &corev1.PodList{Items: []corev1.Pod{readyPod, notReadyPod, pendingPod}}

	filtered := FilterPods(list, func(p *corev1.Pod) bool { return IsPodReadyRunning(*p) })

	assert.Len(t, filtered, 1)
	assert.Equal(t, "ready", filtered[0].Name)
}
