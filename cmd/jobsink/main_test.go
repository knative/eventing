/*
Copyright 2024 The Knative Authors

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/metric/noop"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/validation"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	clientgotesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	duckv1 "knative.dev/pkg/apis/duck/v1"

	"knative.dev/eventing/pkg/apis/feature"
	sinksv "knative.dev/eventing/pkg/apis/sinks/v1alpha1"
	"knative.dev/eventing/pkg/auth"
	sinkslister "knative.dev/eventing/pkg/client/listers/sinks/v1alpha1"
	"knative.dev/eventing/pkg/utils"
)

type testCase struct {
	JobSinkName string
	Source      string
	Id          string
}

func TestToJobName(t *testing.T) {
	testcases := []testCase{
		{
			JobSinkName: "job-sink-success",
			Source:      "mysource3/myservice",
			Id:          "2234-5678",
		},
		{
			JobSinkName: "a",
			Source:      "0",
			Id:          "0",
		},
	}

	for _, tc := range testcases {
		t.Run(tc.JobSinkName+"_"+tc.Source+"_"+tc.Id, func(t *testing.T) {
			if errs := validation.NameIsDNS1035Label(tc.JobSinkName, false); len(errs) != 0 {
				t.Errorf("Invalid JobSinkName: %v", errs)
			}

			name := toJobName(tc.JobSinkName, tc.Source, tc.Id)
			doubleName := toJobName(tc.JobSinkName, tc.Source, tc.Id)
			if name != doubleName {
				t.Errorf("Before: %q, after: %q", name, doubleName)
			}

			if got := utils.ToDNS1123Subdomain(name); got != name {
				t.Errorf("ToDNS1123Subdomain(Want) returns a different result, Want: %q, Got: %q", name, got)
			}

			if errs := validation.NameIsDNS1035Label(name, false); len(errs) != 0 {
				t.Errorf("toJobName produced invalid name %q given %q, %q, %q: errors: %#v", name, tc.JobSinkName, tc.Source, tc.Id, errs)
			}
		})
	}
}

func FuzzToJobName(f *testing.F) {
	testcases := []testCase{
		{
			JobSinkName: "job-sink-success",
			Source:      "mysource3/myservice",
			Id:          "2234-5678",
		},
		{
			JobSinkName: "a",
			Source:      "0",
			Id:          "0",
		},
	}

	for _, tc := range testcases {
		f.Add(tc.JobSinkName, tc.Source, tc.Id) // Use f.Add to provide a seed corpus
	}
	f.Fuzz(func(t *testing.T, js, source, id string) {
		if errs := validation.NameIsDNSLabel(js, false); len(errs) != 0 {
			t.Skip("Prerequisite: invalid jobsink name")
		}

		name := toJobName(js, source, id)
		doubleName := toJobName(js, source, id)
		if name != doubleName {
			t.Errorf("Before: %q, after: %q", name, doubleName)
		}

		if got := utils.ToDNS1123Subdomain(name); got != name {
			t.Errorf("ToDNS1123Subdomain(Want) returns a different result, Want: %q, Got: %q", name, got)
		}

		if errs := validation.NameIsDNSLabel(name, false); len(errs) != 0 {
			t.Errorf("toJobName produced invalid name %q given %q, %q, %q: errors: %#v", name, js, source, id, errs)
		}
	})
}

func TestLocationHeaderRoundTrip(t *testing.T) {
	testCases := map[string]struct {
		ref    types.NamespacedName
		source string
		id     string
	}{
		"simple": {
			ref: types.NamespacedName{
				Namespace: "test-namespace",
				Name:      "job-sink",
			},
			source: "mysource3",
			id:     "2234-5678",
		},
		"slashes in source and id": {
			ref: types.NamespacedName{
				Namespace: "test-namespace",
				Name:      "job-sink",
			},
			source: "https://example.com/sources/my/source",
			id:     "event/id/with/slashes",
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			location := locationHeader(tc.ref, tc.source, tc.id)

			gotRef, gotSource, gotID, err := parseLocation(location)
			if err != nil {
				t.Fatal("unexpected error:", err)
			}

			if gotRef != tc.ref {
				t.Fatalf("unexpected ref: got %#v want %#v", gotRef, tc.ref)
			}
			if gotSource != tc.source {
				t.Fatalf("unexpected source: got %q want %q", gotSource, tc.source)
			}
			if gotID != tc.id {
				t.Fatalf("unexpected id: got %q want %q", gotID, tc.id)
			}
		})
	}
}

func TestParseLocationRejectsUnescapedSourceSlashes(t *testing.T) {
	_, _, _, err := parseLocation("/namespaces/test-namespace/name/job-sink/sources/https://example.com/source/ids/event-id")
	if err == nil {
		t.Fatal("expected error for malformed location")
	}
}

func TestServeHTTPEnsuresEventSecret(t *testing.T) {
	const jobUID = types.UID("job-uid")

	jobName := toJobName("my-jobsink", "/my/source", "1")
	existingJob := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: jobName, Namespace: "ns", UID: jobUID}}

	failOnce := func() clientgotesting.ReactionFunc {
		failed := false
		return func(clientgotesting.Action) (bool, runtime.Object, error) {
			if failed {
				return false, nil, nil
			}
			failed = true
			return true, nil, errors.New("transient error")
		}
	}

	tests := []struct {
		name         string
		objects      []runtime.Object
		setup        func(client *fake.Clientset)
		wantStatuses []int
	}{{
		name:         "new event",
		wantStatuses: []int{http.StatusAccepted},
	}, {
		name:         "same event delivered twice",
		wantStatuses: []int{http.StatusAccepted, http.StatusAccepted},
	}, {
		name: "event retried after the secret could not be created",
		setup: func(client *fake.Clientset) {
			client.PrependReactor("create", "secrets", failOnce())
		},
		wantStatuses: []int{http.StatusInternalServerError, http.StatusAccepted},
	}, {
		name: "event retried after the job could not be created",
		setup: func(client *fake.Clientset) {
			client.PrependReactor("create", "jobs", failOnce())
		},
		wantStatuses: []int{http.StatusInternalServerError, http.StatusAccepted},
	}, {
		name: "job created concurrently",
		// No labels, so the job isn't found by the list call.
		objects:      []runtime.Object{existingJob},
		wantStatuses: []int{http.StatusAccepted},
	}}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client := fake.NewClientset(tc.objects...)
			client.PrependReactor("create", "jobs", func(action clientgotesting.Action) (bool, runtime.Object, error) {
				action.(clientgotesting.CreateAction).GetObject().(*batchv1.Job).UID = jobUID
				return false, nil, nil
			})
			if tc.setup != nil {
				tc.setup(client)
			}
			h := newTestHandler(t, client)

			for i, want := range tc.wantStatuses {
				w := httptest.NewRecorder()
				h.ServeHTTP(w, newEventRequest())
				if w.Code != want {
					t.Fatalf("Delivery %d: want status %d, got %d", i+1, want, w.Code)
				}
			}

			jobs, err := client.BatchV1().Jobs("ns").List(t.Context(), metav1.ListOptions{})
			if err != nil {
				t.Fatal("Failed to list jobs:", err)
			}
			if len(jobs.Items) != 1 {
				t.Errorf("Want 1 job, got %d", len(jobs.Items))
			}

			secret, err := client.CoreV1().Secrets("ns").Get(t.Context(), jobName, metav1.GetOptions{})
			if err != nil {
				t.Fatal("Failed to get secret:", err)
			}
			if event := string(secret.Data["event"]); !strings.Contains(event, `"hello":"world"`) {
				t.Errorf("Secret doesn't have the event data, got %q", event)
			}
			owner := metav1.GetControllerOf(secret)
			if owner == nil || owner.Name != jobName || owner.UID != jobUID {
				t.Errorf("Want secret owned by job %s with UID %s, got %+v", jobName, jobUID, owner)
			}
		})
	}
}

func newTestHandler(t *testing.T, client *fake.Clientset) *Handler {
	t.Helper()

	js := &sinksv.JobSink{
		ObjectMeta: metav1.ObjectMeta{Name: "my-jobsink", Namespace: "ns", UID: "jobsink-uid"},
		Spec: sinksv.JobSinkSpec{
			Job: &batchv1.Job{Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: "main", Image: "image"}},
			}}}},
		},
	}
	js.Status.Address = &duckv1.Addressable{}

	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	if err := indexer.Add(js); err != nil {
		t.Fatal("Failed to add JobSink:", err)
	}
	dispatchDuration, err := noop.NewMeterProvider().Meter(ScopeName).Float64Histogram("test")
	if err != nil {
		t.Fatal("Failed to create histogram:", err)
	}

	return &Handler{
		k8s:              client,
		lister:           sinkslister.NewJobSinkLister(indexer),
		withContext:      func(ctx context.Context) context.Context { return feature.ToContext(ctx, feature.Flags{}) },
		authVerifier:     &auth.Verifier{},
		dispatchDuration: dispatchDuration,
	}
}

func newEventRequest() *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/ns/my-jobsink", strings.NewReader(`{"hello":"world"}`))
	r.Header.Set("Ce-Specversion", "1.0")
	r.Header.Set("Ce-Id", "1")
	r.Header.Set("Ce-Source", "/my/source")
	r.Header.Set("Ce-Type", "my.type")
	r.Header.Set("Content-Type", "application/json")
	return r
}
