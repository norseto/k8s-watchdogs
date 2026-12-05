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

package deleteoldest

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/norseto/k8s-watchdogs/internal/pkg/validation"
	"github.com/norseto/k8s-watchdogs/pkg/kube/client"
	"github.com/norseto/k8s-watchdogs/pkg/logger"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	fakerest "k8s.io/client-go/rest/fake"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
)

const testDeploymentKind = "Deployment"

func TestNewCommandRejectsWorkloadBinding(t *testing.T) {
	for _, test := range []struct {
		name  string
		flags []string
		want  string
	}{
		{"missing", nil, "exactly one"},
		{"duplicate", []string{"--workload=Deployment/web", "--workload=Deployment/web"}, "exactly one"},
		{"unsupported", []string{"--workload=Job/web"}, "unsupported workload"},
		{"empty name", []string{"--workload=Deployment/"}, "expected Kind/name"},
		{"multiple names", []string{"--workload=Deployment/web,Deployment/other"}, "expected Kind/name"},
	} {
		t.Run(test.name, func(t *testing.T) {
			cmd := NewCommand()
			cmd.SetArgs(append([]string{"--prefix", "web"}, test.flags...))
			require.ErrorContains(t, cmd.Execute(), test.want)
		})
	}
}

func TestDeleteOldestEviction(t *testing.T) {
	for _, test := range []struct {
		name   string
		kind   string
		change func(*oldestAPI)
		want   string
	}{
		{name: testDeploymentKind, kind: testDeploymentKind},
		{name: "ReplicaSet", kind: "ReplicaSet"},
		{name: "ReplicaSet with Deployment", kind: "ReplicaSet", change: func(api *oldestAPI) { api.rsHasParent = true }},
		{
			name: "explicit ReplicaSet labels disagree with Deployment", kind: "ReplicaSet",
			change: func(api *oldestAPI) { api.rsHasParent, api.badRSLabels = true, true }, want: "controlling Deployment",
		},
		{name: "StatefulSet", kind: "StatefulSet"},
		{name: "DaemonSet", kind: "DaemonSet"},
		{name: "equal start times", kind: "ReplicaSet", change: func(api *oldestAPI) { api.tie = true }},
		{name: "minimum excludes foreign pods", kind: testDeploymentKind, change: func(api *oldestAPI) { api.min = 3 }, want: "found only 2"},
		{name: "minimum changed", kind: "ReplicaSet", change: func(api *oldestAPI) { api.dropMember = true }, want: "revalidate"},
		{name: "pod changed", kind: "ReplicaSet", change: func(api *oldestAPI) { api.changeVersion = true }, want: "oldest pod changed"},
		{name: "workload changed", kind: "StatefulSet", change: func(api *oldestAPI) { api.changeWorkload = true }, want: "workload StatefulSet/web changed"},
		{name: "ReplicaSet lookup forbidden", kind: testDeploymentKind, change: func(api *oldestAPI) { api.forbidRS = true }, want: "unable to resolve"},
		{name: "ReplicaSet labels disagree", kind: testDeploymentKind, change: func(api *oldestAPI) { api.badRSLabels = true }, want: "found only 0"},
		{name: "PDB", kind: testDeploymentKind, change: func(api *oldestAPI) { api.reject = true }, want: "budget rejection"},
	} {
		t.Run(test.name, func(t *testing.T) {
			api := &oldestAPI{t: t, kind: test.kind, min: 2}
			if test.change != nil {
				test.change(api)
			}
			clnt, err := kubernetes.NewForConfigAndClient(
				&rest.Config{Host: "https://kubernetes.example"}, fakerest.CreateHTTPClient(api.request),
			)
			require.NoError(t, err)
			err = deleteOldestPods(t.Context(), clnt, "apps", "web", api.min, test.kind, "web")
			if test.want != "" {
				require.ErrorContains(t, err, test.want)
			} else {
				require.NoError(t, err)
			}
			if test.want == "" || api.reject {
				assert.Equal(t, 1, api.evictions)
			} else {
				assert.Zero(t, api.evictions)
			}
		})
	}
}

type oldestAPI struct {
	t              *testing.T
	kind           string
	min            int
	podLists       int
	workloadReads  int
	evictions      int
	tie            bool
	dropMember     bool
	changeVersion  bool
	changeWorkload bool
	forbidRS       bool
	badRSLabels    bool
	rsHasParent    bool
	reject         bool
}

func (api *oldestAPI) request(request *http.Request) (*http.Response, error) {
	const apps = "/apis/apps/v1/namespaces/apps/"
	const pods = "/api/v1/namespaces/apps/pods"
	path := request.URL.Path
	var response any
	code := http.StatusOK
	switch {
	case request.Method == http.MethodPost:
		api.evictions++
		assert.Equal(api.t, pods+"/web-a/eviction", path)
		var ev policyv1.Eviction
		require.NoError(api.t, json.NewDecoder(request.Body).Decode(&ev))
		assert.Equal(api.t, "web-a", ev.Name)
		require.NotNil(api.t, ev.DeleteOptions)
		require.NotNil(api.t, ev.DeleteOptions.Preconditions)
		assert.EqualValues(api.t, "web-a-uid", *ev.DeleteOptions.Preconditions.UID)
		assert.Equal(api.t, "100", *ev.DeleteOptions.Preconditions.ResourceVersion)
		response = oldestStatus(metav1.StatusSuccess, "", "", code)
		if api.reject {
			code = http.StatusTooManyRequests
			response = oldestStatus(metav1.StatusFailure, metav1.StatusReasonTooManyRequests, "budget rejection", code)
		}
	case request.Method != http.MethodGet:
		api.t.Fatalf("unexpected request %s %s", request.Method, path)
	case path == pods:
		response = api.listPods()
	case path == apps+"replicasets/web-rs":
		response = api.replicaSet()
	case path == apps+"deployments/parent" && api.rsHasParent:
		response = appsv1.Deployment{
			TypeMeta:   metav1.TypeMeta{APIVersion: "apps/v1", Kind: testDeploymentKind},
			ObjectMeta: metav1.ObjectMeta{Name: "parent", Namespace: "apps", UID: "parent-uid"},
			Spec: appsv1.DeploymentSpec{
				Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}},
			},
		}
	case path == apps+"replicasets/unverified":
		code = http.StatusNotFound
		response = oldestStatus(metav1.StatusFailure, metav1.StatusReasonNotFound, "missing", code)
		if api.forbidRS {
			code = http.StatusForbidden
			response = oldestStatus(metav1.StatusFailure, metav1.StatusReasonForbidden, "unable to resolve ReplicaSet", code)
		}
	case path == apps+strings.ToLower(api.kind)+"s/web":
		response = api.workload()
	default:
		api.t.Fatalf("unexpected request %s %s", request.Method, path)
	}
	recorder := httptest.NewRecorder()
	recorder.Header().Set("Content-Type", "application/json")
	recorder.WriteHeader(code)
	if err := json.NewEncoder(recorder).Encode(response); err != nil {
		return nil, err
	}
	return recorder.Result(), nil
}

func oldestStatus(status string, reason metav1.StatusReason, message string, code int) metav1.Status {
	return metav1.Status{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Status"}, Status: status, Reason: reason, Message: message,
		Code: int32(code),
	}
}

func (api *oldestAPI) workload() any {
	api.workloadReads++
	meta := metav1.ObjectMeta{Name: "web", Namespace: "apps", UID: "target-uid"}
	if api.changeWorkload && api.workloadReads > 1 {
		meta.UID = "new-target-uid"
	}
	typ := metav1.TypeMeta{APIVersion: "apps/v1", Kind: api.kind}
	sel := &metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}}
	switch api.kind {
	case testDeploymentKind:
		return appsv1.Deployment{TypeMeta: typ, ObjectMeta: meta, Spec: appsv1.DeploymentSpec{Selector: sel}}
	case "ReplicaSet":
		if api.rsHasParent {
			meta.OwnerReferences = []metav1.OwnerReference{oldestOwner(testDeploymentKind, "parent", "parent-uid")}
			meta.Labels = map[string]string{"app": "web"}
			if api.badRSLabels {
				meta.Labels["app"] = "other"
			}
		}
		return appsv1.ReplicaSet{TypeMeta: typ, ObjectMeta: meta, Spec: appsv1.ReplicaSetSpec{Selector: sel}}
	case "StatefulSet":
		return appsv1.StatefulSet{TypeMeta: typ, ObjectMeta: meta, Spec: appsv1.StatefulSetSpec{Selector: sel}}
	default:
		return appsv1.DaemonSet{TypeMeta: typ, ObjectMeta: meta, Spec: appsv1.DaemonSetSpec{Selector: sel}}
	}
}

func (api *oldestAPI) replicaSet() appsv1.ReplicaSet {
	meta := metav1.ObjectMeta{
		Name: "web-rs", Namespace: "apps", UID: "rs-uid", Labels: map[string]string{"app": "web"},
		OwnerReferences: []metav1.OwnerReference{oldestOwner(testDeploymentKind, "web", "target-uid")},
	}
	if api.badRSLabels {
		meta.Labels = map[string]string{"app": "other"}
	}
	return appsv1.ReplicaSet{
		TypeMeta: metav1.TypeMeta{APIVersion: "apps/v1", Kind: "ReplicaSet"}, ObjectMeta: meta,
		Spec: appsv1.ReplicaSetSpec{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"rs": "web"}}},
	}
}

func (api *oldestAPI) listPods() corev1.PodList {
	api.podLists++
	owner := oldestOwner(api.kind, "web", "target-uid")
	if api.kind == testDeploymentKind {
		owner = oldestOwner("ReplicaSet", "web-rs", "rs-uid")
	}
	start := time.Unix(100, 0)
	a, b := oldestPod("web-a", owner, start), oldestPod("web-b", owner, start.Add(time.Minute))
	if api.tie {
		b.Status.StartTime = a.Status.StartTime
	}
	if api.changeVersion && api.podLists > 1 {
		a.ResourceVersion = "101"
	}
	if api.dropMember && api.podLists > 1 {
		b.Status.StartTime = nil
	}
	missingStart := oldestPod("web-no-start", owner, start)
	missingStart.Status.StartTime = nil
	deleted := oldestPod("web-deleting", owner, start.Add(-time.Minute))
	deleted.DeletionTimestamp = &metav1.Time{Time: start}
	foreign := oldestPod("web-unverified", oldestOwner("ReplicaSet", "unverified", "foreign"), start.Add(-time.Minute))
	items := []corev1.Pod{b, foreign, a, missingStart, deleted}
	if api.podLists > 1 {
		items[0], items[2] = items[2], items[0]
	}
	return corev1.PodList{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "PodList"}, Items: items}
}

func oldestOwner(kind, name string, uid types.UID) metav1.OwnerReference {
	controller := true
	return metav1.OwnerReference{APIVersion: "apps/v1", Kind: kind, Name: name, UID: uid, Controller: &controller}
}

func oldestPod(name string, owner metav1.OwnerReference, start time.Time) corev1.Pod {
	return corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: "apps", UID: types.UID(name + "-uid"), ResourceVersion: "100",
			OwnerReferences: []metav1.OwnerReference{owner}, Labels: map[string]string{"app": "web", "rs": "web"},
			CreationTimestamp: metav1.NewTime(time.Unix(400-start.Unix(), 0)),
		},
		Status: corev1.PodStatus{
			StartTime: &metav1.Time{Time: start}, Phase: corev1.PodRunning,
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
		},
	}
}

func TestNewCommandUsageWhenMissingFlags(t *testing.T) {
	cmd := NewCommand()
	buf := &bytes.Buffer{}
	cmd.SetOut(buf)
	cmd.SetErr(buf)

	if err := cmd.Execute(); err != nil {
		t.Fatalf("expected nil error, got %v", err)
	}
	if buf.Len() == 0 {
		t.Fatalf("expected usage output when required flags missing")
	}
}

func TestNewCommandInvalidPrefix(t *testing.T) {
	cmd := NewCommand()
	ctx := logger.WithContext(context.Background(), zap.New())
	ctx = client.WithContext(ctx, &client.Options{})
	cmd.SetContext(ctx)
	cmd.SetArgs([]string{"--prefix", "INVALID", "--minPods", "1"})

	err := cmd.Execute()
	if err == nil {
		t.Fatalf("expected validation error")
	}
	if !strings.Contains(err.Error(), "invalid prefix") {
		t.Fatalf("expected invalid prefix error, got %v", err)
	}
}

func TestNewCommandClientError(t *testing.T) {
	t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "missing", "config"))
	t.Setenv("HOME", filepath.Join(t.TempDir(), "home"))

	cmd := NewCommand()
	ctx := logger.WithContext(context.Background(), zap.New())
	ctx = client.WithContext(ctx, &client.Options{})
	cmd.SetContext(ctx)
	cmd.SetArgs([]string{"--prefix", "ok", "--minPods", "1", "--workload", "ReplicaSet/target"})

	err := cmd.Execute()
	if err == nil {
		t.Fatalf("expected client creation error")
	}
	if !strings.Contains(err.Error(), "failed to create client") {
		t.Fatalf("expected client failure message, got %v", err)
	}
}

func TestNewCommand(t *testing.T) {
	cmd := NewCommand()
	if cmd == nil {
		t.Errorf("Expected command, but got nil")
	}
}

func TestNewCommand_ClientCreationError(t *testing.T) {
	t.Setenv("KUBECONFIG", "/invalid/path")
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	t.Setenv("KUBERNETES_SERVICE_PORT", "")

	cmd := NewCommand()
	if cmd == nil {
		t.Fatalf("expected command, but got nil")
	}

	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)

	ctx := client.WithContext(context.Background(), &client.Options{})
	cmd.SetContext(ctx)
	cmd.SetArgs([]string{"--namespace", "valid-ns", "--prefix", "test", "--minPods", "1", "--workload", "ReplicaSet/target"})

	err := cmd.Execute()
	if err == nil {
		t.Fatalf("expected error, but got nil")
	}

	if !strings.Contains(err.Error(), "failed to create client") {
		t.Fatalf("expected client creation error, but got %v", err)
	}

	if !cmd.SilenceUsage {
		t.Fatalf("expected SilenceUsage to be true after attempting client creation")
	}
}

func TestNewCommand_EarlyExitWithoutPrefix(t *testing.T) {
	cmd := NewCommand()
	if cmd == nil {
		t.Fatalf("expected command, but got nil")
	}

	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetArgs([]string{"--namespace", "test-ns"})

	err := cmd.Execute()
	if err != nil {
		t.Fatalf("expected nil error, but got %v", err)
	}

	if buf.Len() == 0 {
		t.Fatalf("expected usage output, but buffer was empty")
	}

	if cmd.SilenceUsage {
		t.Fatalf("expected SilenceUsage to remain false")
	}
}

func TestNewCommand_MinPodsTooHigh(t *testing.T) {
	cmd := NewCommand()
	if cmd == nil {
		t.Fatalf("expected command, but got nil")
	}

	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetArgs([]string{"--namespace", "test-ns", "--prefix", "test", "--minPods", "1001"})

	err := cmd.Execute()
	if err == nil {
		t.Fatalf("expected error, but got nil")
	}

	if !strings.Contains(err.Error(), "minPods value too high for safety") {
		t.Fatalf("expected minPods safety error, but got %v", err)
	}

	if cmd.SilenceUsage {
		t.Fatalf("expected SilenceUsage to remain false when guard triggers")
	}
}

func TestValidatePodPrefix(t *testing.T) {
	tests := []struct {
		name    string
		prefix  string
		wantErr bool
	}{
		{name: "valid", prefix: "valid-prefix", wantErr: false},
		{name: "empty", prefix: "", wantErr: true},
		{name: "too-long", prefix: strings.Repeat("a", 51), wantErr: true},
		{name: "invalid-pattern", prefix: "Invalid_Prefix", wantErr: true},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			err := validation.ValidatePodPrefix(tt.prefix)
			if (err != nil) != tt.wantErr {
				t.Errorf("validatePodPrefix(%q) error = %v, wantErr %v", tt.prefix, err, tt.wantErr)
			}
		})
	}
}

func TestValidateNamespace(t *testing.T) {
	tests := []struct {
		name      string
		namespace string
		wantErr   bool
	}{
		{name: "valid", namespace: "valid-ns", wantErr: false},
		{name: "empty", namespace: "", wantErr: true},
		{name: "invalid-chars", namespace: "Invalid_Namespace", wantErr: true},
	}
	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			err := validation.ValidateNamespace(tt.namespace)
			if (err != nil) != tt.wantErr {
				t.Errorf("validateNamespace(%q) error = %v, wantErr %v", tt.namespace, err, tt.wantErr)
			}
		})
	}
}
