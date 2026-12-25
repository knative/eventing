/*
Copyright 2020 The Knative Authors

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

package statefulset

import (
	"context"
	"fmt"
	"math/rand"
	"reflect"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/wait"
	kubeclient "knative.dev/pkg/client/injection/kube/client/fake"
	_ "knative.dev/pkg/client/injection/kube/informers/apps/v1/statefulset/fake"
	"knative.dev/pkg/controller"
	"knative.dev/pkg/reconciler"

	duckv1alpha1 "knative.dev/eventing/pkg/apis/duck/v1alpha1"
	listers "knative.dev/eventing/pkg/reconciler/testing/v1"
	"knative.dev/eventing/pkg/scheduler"
	"knative.dev/eventing/pkg/scheduler/state"
	tscheduler "knative.dev/eventing/pkg/scheduler/testing"
)

const (
	sfsName       = "statefulset-name"
	vpodName      = "source-name"
	vpodNamespace = "source-namespace"
)

func TestStatefulsetScheduler(t *testing.T) {
	testCases := []struct {
		name              string
		vreplicas         int32
		replicas          int32
		placements        []duckv1alpha1.Placement
		expected          []duckv1alpha1.Placement
		err               error
		pending           map[types.NamespacedName]int32
		initialReserved   map[types.NamespacedName]map[string]int32
		expectedReserved  map[types.NamespacedName]map[string]int32
		unschedulablePods sets.Set[int32]
		capacity          int32
		minReplicas       int32
	}{
		{
			name:      "no replicas, no vreplicas",
			vreplicas: 0,
			replicas:  int32(0),
			expected:  nil,
		},
		{
			name:      "no replicas, 1 vreplicas, fail.",
			vreplicas: 1,
			replicas:  int32(0),
			err:       controller.NewRequeueAfter(5 * time.Second),
		},
		{
			name:      "one replica, one vreplicas",
			vreplicas: 1,
			replicas:  int32(1),
			expected:  []duckv1alpha1.Placement{{PodName: "statefulset-name-0", VReplicas: 1}},
		},
		{
			name:      "one replica, 3 vreplicas",
			vreplicas: 3,
			replicas:  int32(1),
			expected:  []duckv1alpha1.Placement{{PodName: "statefulset-name-0", VReplicas: 3}},
		},
		{
			name:      "one replica, 8 vreplicas, already scheduled on unschedulable pod, add replicas",
			vreplicas: 8,
			replicas:  int32(1),
			placements: []duckv1alpha1.Placement{
				{PodName: "statefulset-name-0", VReplicas: 3},
				{PodName: "statefulset-name-2", VReplicas: 5},
			},
			expected: []duckv1alpha1.Placement{
				{PodName: "statefulset-name-0", VReplicas: 8},
			},
		},
		{
			name:      "one replica, 1 vreplicas, already scheduled on unschedulable pod, remove replicas",
			vreplicas: 1,
			replicas:  int32(1),
			placements: []duckv1alpha1.Placement{
				{PodName: "statefulset-name-0", VReplicas: 3},
				{PodName: "statefulset-name-2", VReplicas: 5},
			},
			expected: []duckv1alpha1.Placement{
				{PodName: "statefulset-name-0", VReplicas: 1},
			},
		},
		{
			name:      "one replica, 15 vreplicas, unschedulable",
			vreplicas: 15,
			replicas:  int32(1),
			err:       controller.NewRequeueAfter(5 * time.Second),
			expected:  []duckv1alpha1.Placement{{PodName: "statefulset-name-0", VReplicas: 10}},
		},
		{
			name:      "two replicas, 15 vreplicas, scheduled",
			vreplicas: 15,
			replicas:  int32(2),
			expected: []duckv1alpha1.Placement{
				{PodName: "statefulset-name-0", VReplicas: 8},
				{PodName: "statefulset-name-1", VReplicas: 7},
			},
		},
		{
			name:      "5 replicas, 4 vreplicas spread, scheduled",
			vreplicas: 4,
			replicas:  int32(5),
			expected: []duckv1alpha1.Placement{
				{PodName: "statefulset-name-0", VReplicas: 1},
				{PodName: "statefulset-name-1", VReplicas: 1},
				{PodName: "statefulset-name-2", VReplicas: 1},
				{PodName: "statefulset-name-3", VReplicas: 1},
			},
		},
		{
			name:      "2 replicas, 4 vreplicas spread, scheduled",
			vreplicas: 4,
			replicas:  int32(2),
			expected: []duckv1alpha1.Placement{
				{PodName: "statefulset-name-0", VReplicas: 2},
				{PodName: "statefulset-name-1", VReplicas: 2},
			},
		},
		{
			name:      "3 replicas, 2 new vreplicas spread, scheduled",
			vreplicas: 5,
			replicas:  int32(3),
			placements: []duckv1alpha1.Placement{
				{PodName: "statefulset-name-0", VReplicas: 1},
			},
			expected: []duckv1alpha1.Placement{
				{PodName: "statefulset-name-0", VReplicas: 2},
				{PodName: "statefulset-name-1", VReplicas: 2},
				{PodName: "statefulset-name-2", VReplicas: 1},
			},
		},
		{
			name:      "two replicas, 15 vreplicas, already scheduled",
			vreplicas: 15,
			replicas:  int32(2),
			placements: []duckv1alpha1.Placement{
				{PodName: "statefulset-name-0", VReplicas: 10},
				{PodName: "statefulset-name-1", VReplicas: 5},
			},
			expected: []duckv1alpha1.Placement{
				{PodName: "statefulset-name-0", VReplicas: 10},
				{PodName: "statefulset-name-1", VReplicas: 5},
			},
		},
		{
			name:      "two replicas, 20 vreplicas, scheduling",
			vreplicas: 20,
			replicas:  int32(2),
			placements: []duckv1alpha1.Placement{
				{PodName: "statefulset-name-0", VReplicas: 5},
				{PodName: "statefulset-name-1", VReplicas: 5},
			},
			expected: []duckv1alpha1.Placement{
				{PodName: "statefulset-name-0", VReplicas: 10},
				{PodName: "statefulset-name-1", VReplicas: 10},
			},
		},
		{
			name:      "two replicas, 15 vreplicas, too much scheduled (scale down)",
			vreplicas: 15,
			replicas:  int32(2),
			placements: []duckv1alpha1.Placement{
				{PodName: "statefulset-name-0", VReplicas: 10},
				{PodName: "statefulset-name-1", VReplicas: 10},
			},
			expected: []duckv1alpha1.Placement{
				{PodName: "statefulset-name-0", VReplicas: 10},
				{PodName: "statefulset-name-1", VReplicas: 5},
			},
		},
		{
			name:      "two replicas, 12 vreplicas, already scheduled on overcommitted pod, remove replicas",
			vreplicas: 12,
			replicas:  int32(2),
			placements: []duckv1alpha1.Placement{
				{PodName: "statefulset-name-0", VReplicas: 12},
			},
			expected: []duckv1alpha1.Placement{
				{PodName: "statefulset-name-0", VReplicas: 10},
				{PodName: "statefulset-name-1", VReplicas: 2},
			},
		},
		{
			name:      "one replica, 12 vreplicas, already scheduled on overcommitted pod, remove replicas",
			vreplicas: 12,
			replicas:  int32(1),
			placements: []duckv1alpha1.Placement{
				{PodName: "statefulset-name-0", VReplicas: 12},
			},
			expected: []duckv1alpha1.Placement{
				{PodName: "statefulset-name-0", VReplicas: 10},
			},
			err: controller.NewRequeueAfter(5 * time.Second),
		},
		{
			name:      "with reserved replicas, same vpod",
			vreplicas: 3,
			replicas:  int32(1),
			expected:  []duckv1alpha1.Placement{{PodName: "statefulset-name-0", VReplicas: 3}},
			initialReserved: map[types.NamespacedName]map[string]int32{
				{Namespace: vpodNamespace, Name: vpodName}: {
					"statefulset-name-0": 3,
				},
			},
		},
		{
			name:      "with reserved replicas, different vpod, not enough replicas",
			vreplicas: 3,
			replicas:  int32(1),
			initialReserved: map[types.NamespacedName]map[string]int32{
				{Namespace: vpodNamespace + "-a", Name: vpodName}: {
					"statefulset-name-0": 10,
				},
			},
			err: controller.NewRequeueAfter(5 * time.Second),
		},
		{
			name:      "with reserved replicas, different vpod, not enough replicas and existing placements",
			vreplicas: 3,
			replicas:  int32(1),
			placements: []duckv1alpha1.Placement{
				{PodName: "statefulset-name-0", VReplicas: 1},
			},
			initialReserved: map[types.NamespacedName]map[string]int32{
				{Namespace: vpodNamespace + "-a", Name: vpodName}: {
					"statefulset-name-0": 10,
				},
			},
			expectedReserved: map[types.NamespacedName]map[string]int32{
				{Namespace: vpodNamespace + "-a", Name: vpodName}: {
					"statefulset-name-0": 10,
				},
			},
			err: controller.NewRequeueAfter(5 * time.Second),
		},
		{
			name:      "with reserved replicas, different vpod, not enough replicas and existing overcommitted placements",
			vreplicas: 3,
			replicas:  int32(1),
			placements: []duckv1alpha1.Placement{
				{PodName: "statefulset-name-0", VReplicas: 1},
			},
			initialReserved: map[types.NamespacedName]map[string]int32{
				{Namespace: vpodNamespace + "-a", Name: vpodName}: {
					"statefulset-name-0": 10,
				},
				{Namespace: vpodNamespace + "-b", Name: vpodName}: {
					"statefulset-name-0": 5,
				},
			},
			expectedReserved: map[types.NamespacedName]map[string]int32{
				{Namespace: vpodNamespace + "-a", Name: vpodName}: {
					"statefulset-name-0": 10,
				},
				{Namespace: vpodNamespace + "-b", Name: vpodName}: {
					"statefulset-name-0": 5,
				},
			},
			err: controller.NewRequeueAfter(5 * time.Second),
		},
		{
			name:      "with reserved replicas, different vpod, with some space",
			vreplicas: 3,
			replicas:  int32(1),
			expected: []duckv1alpha1.Placement{
				{PodName: "statefulset-name-0", VReplicas: 1},
			},
			initialReserved: map[types.NamespacedName]map[string]int32{
				{Namespace: vpodNamespace + "-a", Name: vpodName}: {
					"statefulset-name-0": 9,
				},
			},
			expectedReserved: map[types.NamespacedName]map[string]int32{
				{Namespace: vpodNamespace + "-a", Name: vpodName}: {
					"statefulset-name-0": 9,
				},
				{Namespace: vpodNamespace, Name: vpodName}: {
					"statefulset-name-0": 1,
				},
			},
			err: controller.NewRequeueAfter(5 * time.Second),
		},
		{
			name:      "with reserved replicas, different vpod",
			vreplicas: 2,
			replicas:  int32(4),
			expected: []duckv1alpha1.Placement{
				{PodName: "statefulset-name-3", VReplicas: 2},
			},
			initialReserved: map[types.NamespacedName]map[string]int32{
				{Namespace: vpodNamespace + "-a", Name: vpodName}: {
					"statefulset-name-0": 10,
				},
				{Namespace: vpodNamespace, Name: vpodName}: {
					"statefulset-name-3": 3,
				},
			},
			expectedReserved: map[types.NamespacedName]map[string]int32{
				{Namespace: vpodNamespace + "-a", Name: vpodName}: {
					"statefulset-name-0": 10,
				},
				{Namespace: vpodNamespace, Name: vpodName}: {
					"statefulset-name-3": 2,
				},
			},
		},
		{
			name:      "with reserved replicas, same vpod, no op",
			vreplicas: 2,
			replicas:  int32(4),
			placements: []duckv1alpha1.Placement{
				{PodName: "statefulset-name-1", VReplicas: 1},
				{PodName: "statefulset-name-3", VReplicas: 1},
			},
			expected: []duckv1alpha1.Placement{
				{PodName: "statefulset-name-1", VReplicas: 1},
				{PodName: "statefulset-name-3", VReplicas: 1},
			},
			initialReserved: map[types.NamespacedName]map[string]int32{
				{Namespace: vpodNamespace + "-a", Name: vpodName}: {
					"statefulset-name-0": 10,
				},
				{Namespace: vpodNamespace, Name: vpodName}: {
					"statefulset-name-3": 1,
					"statefulset-name-1": 1,
				},
			},
			expectedReserved: map[types.NamespacedName]map[string]int32{
				{Namespace: vpodNamespace + "-a", Name: vpodName}: {
					"statefulset-name-0": 10,
				},
				{Namespace: vpodNamespace, Name: vpodName}: {
					"statefulset-name-3": 1,
					"statefulset-name-1": 1,
				},
			},
		},
		{
			name:      "with reserved replicas, same vpod, add replica",
			vreplicas: 3,
			replicas:  int32(4),
			placements: []duckv1alpha1.Placement{
				{PodName: "statefulset-name-1", VReplicas: 1},
				{PodName: "statefulset-name-3", VReplicas: 1},
			},
			expected: []duckv1alpha1.Placement{
				{PodName: "statefulset-name-1", VReplicas: 1},
				{PodName: "statefulset-name-2", VReplicas: 1},
				{PodName: "statefulset-name-3", VReplicas: 1},
			},
			initialReserved: map[types.NamespacedName]map[string]int32{
				{Namespace: vpodNamespace + "-a", Name: vpodName}: {
					"statefulset-name-0": 10,
				},
				{Namespace: vpodNamespace, Name: vpodName}: {
					"statefulset-name-1": 1,
					"statefulset-name-3": 1,
				},
			},
			expectedReserved: map[types.NamespacedName]map[string]int32{
				{Namespace: vpodNamespace + "-a", Name: vpodName}: {
					"statefulset-name-0": 10,
				},
				{Namespace: vpodNamespace, Name: vpodName}: {
					"statefulset-name-1": 1,
					"statefulset-name-2": 1,
					"statefulset-name-3": 1,
				},
			},
		},
		{
			name:      "with reserved replicas, same vpod, add replicas (replica reserved)",
			vreplicas: 4,
			replicas:  int32(4),
			placements: []duckv1alpha1.Placement{
				{PodName: "statefulset-name-1", VReplicas: 1},
				{PodName: "statefulset-name-3", VReplicas: 1},
			},
			expected: []duckv1alpha1.Placement{
				{PodName: "statefulset-name-1", VReplicas: 2},
				{PodName: "statefulset-name-2", VReplicas: 1},
				{PodName: "statefulset-name-3", VReplicas: 1},
			},
			initialReserved: map[types.NamespacedName]map[string]int32{
				{Namespace: vpodNamespace + "-a", Name: vpodName}: {
					"statefulset-name-0": 10,
				},
				{Namespace: vpodNamespace, Name: vpodName}: {
					"statefulset-name-1": 1,
					"statefulset-name-3": 1,
				},
			},
			expectedReserved: map[types.NamespacedName]map[string]int32{
				{Namespace: vpodNamespace + "-a", Name: vpodName}: {
					"statefulset-name-0": 10,
				},
				{Namespace: vpodNamespace, Name: vpodName}: {
					"statefulset-name-1": 2,
					"statefulset-name-2": 1,
					"statefulset-name-3": 1,
				},
			},
		},
		{
			name:      "with reserved replicas, same vpod, remove replicas",
			vreplicas: 1,
			replicas:  int32(4),
			placements: []duckv1alpha1.Placement{
				{PodName: "statefulset-name-0", VReplicas: 1},
				{PodName: "statefulset-name-1", VReplicas: 1},
				{PodName: "statefulset-name-2", VReplicas: 3},
				{PodName: "statefulset-name-3", VReplicas: 7},
			},
			expected: []duckv1alpha1.Placement{
				{PodName: "statefulset-name-1", VReplicas: 1},
			},
			initialReserved: map[types.NamespacedName]map[string]int32{
				{Namespace: vpodNamespace + "-a", Name: vpodName}: {
					"statefulset-name-0": 10,
				},
				{Namespace: vpodNamespace, Name: vpodName}: {
					"statefulset-name-0": 1,
					"statefulset-name-1": 1,
					"statefulset-name-2": 3,
					"statefulset-name-3": 7,
				},
			},
			expectedReserved: map[types.NamespacedName]map[string]int32{
				{Namespace: vpodNamespace + "-a", Name: vpodName}: {
					"statefulset-name-0": 10,
				},
				{Namespace: vpodNamespace, Name: vpodName}: {
					"statefulset-name-1": 1,
				},
			},
		},
		{
			name:      "Scale one replica up with many existing placements",
			vreplicas: 32,
			replicas:  int32(2),
			placements: []duckv1alpha1.Placement{
				{PodName: "statefulset-name-0", VReplicas: 1},
			},
			expected: []duckv1alpha1.Placement{
				{PodName: "statefulset-name-0", VReplicas: 13},
				{PodName: "statefulset-name-1", VReplicas: 19},
			},
			initialReserved: map[types.NamespacedName]map[string]int32{
				{Namespace: vpodNamespace + "-a", Name: vpodName}: {
					"statefulset-name-0": 1,
				},
				{Namespace: vpodNamespace + "-b", Name: vpodName}: {
					"statefulset-name-0": 1,
				},
				{Namespace: vpodNamespace + "-c", Name: vpodName}: {
					"statefulset-name-0": 1,
				},
				{Namespace: vpodNamespace + "-d", Name: vpodName}: {
					"statefulset-name-0": 1,
				},
				{Namespace: vpodNamespace + "-e", Name: vpodName}: {
					"statefulset-name-0": 1,
				},
				{Namespace: vpodNamespace + "-f", Name: vpodName}: {
					"statefulset-name-0": 1,
				},
				{Namespace: vpodNamespace + "-g", Name: vpodName}: {
					"statefulset-name-0": 1,
				},
				{Namespace: vpodNamespace, Name: vpodName}: {
					"statefulset-name-0": 1,
				},
			},
			expectedReserved: map[types.NamespacedName]map[string]int32{
				{Namespace: vpodNamespace + "-a", Name: vpodName}: {
					"statefulset-name-0": 1,
				},
				{Namespace: vpodNamespace + "-b", Name: vpodName}: {
					"statefulset-name-0": 1,
				},
				{Namespace: vpodNamespace + "-c", Name: vpodName}: {
					"statefulset-name-0": 1,
				},
				{Namespace: vpodNamespace + "-d", Name: vpodName}: {
					"statefulset-name-0": 1,
				},
				{Namespace: vpodNamespace + "-e", Name: vpodName}: {
					"statefulset-name-0": 1,
				},
				{Namespace: vpodNamespace + "-f", Name: vpodName}: {
					"statefulset-name-0": 1,
				},
				{Namespace: vpodNamespace + "-g", Name: vpodName}: {
					"statefulset-name-0": 1,
				},
				{Namespace: vpodNamespace, Name: vpodName}: {
					"statefulset-name-0": 13,
					"statefulset-name-1": 19,
				},
			},
			capacity: 20,
		},
		{
			name:      "Reserved inconsistent with placements",
			vreplicas: 32,
			replicas:  int32(2),
			placements: []duckv1alpha1.Placement{
				{PodName: "statefulset-name-0", VReplicas: 1},
			},
			expected: []duckv1alpha1.Placement{
				{PodName: "statefulset-name-0", VReplicas: 13},
				{PodName: "statefulset-name-1", VReplicas: 19},
			},
			initialReserved: map[types.NamespacedName]map[string]int32{
				{Namespace: vpodNamespace + "-a", Name: vpodName}: {
					"statefulset-name-0": 7,
				},
				{Namespace: vpodNamespace, Name: vpodName}: {
					"statefulset-name-0": 7,
				},
			},
			expectedReserved: map[types.NamespacedName]map[string]int32{
				{Namespace: vpodNamespace + "-a", Name: vpodName}: {
					"statefulset-name-0": 7,
				},
				{Namespace: vpodNamespace, Name: vpodName}: {
					"statefulset-name-0": 13,
					"statefulset-name-1": 19,
				},
			},
			capacity: 20,
		},
		{
			name:       "Reserved and overcommit",
			vreplicas:  32,
			replicas:   int32(2),
			placements: []duckv1alpha1.Placement{},
			expected: []duckv1alpha1.Placement{
				{PodName: "statefulset-name-0", VReplicas: 9},
				{PodName: "statefulset-name-1", VReplicas: 20},
			},
			initialReserved: map[types.NamespacedName]map[string]int32{
				{Namespace: vpodNamespace + "-a", Name: vpodName}: {
					"statefulset-name-0": 11,
				},
				{Namespace: vpodNamespace, Name: vpodName}: {
					"statefulset-name-0": 17,
				},
			},
			expectedReserved: map[types.NamespacedName]map[string]int32{
				{Namespace: vpodNamespace + "-a", Name: vpodName}: {
					"statefulset-name-0": 11,
				},
				{Namespace: vpodNamespace, Name: vpodName}: {
					"statefulset-name-0": 9,
					"statefulset-name-1": 20,
				},
			},
			capacity: 20,
			err:      controller.NewRequeueAfter(5 * time.Second),
		},
		{
			name:       "Reserved and overcommit, remove the full placement",
			vreplicas:  32,
			replicas:   int32(1),
			placements: []duckv1alpha1.Placement{},
			initialReserved: map[types.NamespacedName]map[string]int32{
				{Namespace: vpodNamespace + "-a", Name: vpodName}: {
					"statefulset-name-0": 18,
				},
				{Namespace: vpodNamespace + "-b", Name: vpodName}: {
					"statefulset-name-0": 2,
				},
				{Namespace: vpodNamespace, Name: vpodName}: {
					"statefulset-name-0": 10,
				},
			},
			expectedReserved: map[types.NamespacedName]map[string]int32{
				{Namespace: vpodNamespace + "-a", Name: vpodName}: {
					"statefulset-name-0": 18,
				},
				{Namespace: vpodNamespace + "-b", Name: vpodName}: {
					"statefulset-name-0": 2,
				},
			},
			capacity: 20,
			err:      controller.NewRequeueAfter(5 * time.Second),
		},
		{
			name:       "Reserved and overcommit, remove the full placement, keep others overcommitted replicas",
			vreplicas:  32,
			replicas:   int32(1),
			placements: []duckv1alpha1.Placement{},
			initialReserved: map[types.NamespacedName]map[string]int32{
				{Namespace: vpodNamespace + "-a", Name: vpodName}: {
					"statefulset-name-0": 18,
				},
				{Namespace: vpodNamespace + "-b", Name: vpodName}: {
					"statefulset-name-0": 3,
				},
				{Namespace: vpodNamespace, Name: vpodName}: {
					"statefulset-name-0": 10,
				},
			},
			expectedReserved: map[types.NamespacedName]map[string]int32{
				{Namespace: vpodNamespace + "-a", Name: vpodName}: {
					"statefulset-name-0": 18,
				},
				{Namespace: vpodNamespace + "-b", Name: vpodName}: {
					"statefulset-name-0": 3,
				},
			},
			capacity: 20,
			err:      controller.NewRequeueAfter(5 * time.Second),
		},
		{
			name:              "Unschedulable pod",
			vreplicas:         20,
			replicas:          int32(1),
			capacity:          20,
			unschedulablePods: sets.New[int32](0),
			err:               controller.NewRequeueAfter(5 * time.Second),
		},
		{
			name:      "Unschedulable pod, with reserved and some space",
			vreplicas: 20,
			replicas:  int32(2),
			capacity:  20,
			expected: []duckv1alpha1.Placement{
				{PodName: "statefulset-name-0", VReplicas: 2},
			},
			initialReserved: map[types.NamespacedName]map[string]int32{
				{Namespace: vpodNamespace + "-a", Name: vpodName}: {
					"statefulset-name-0": 18,
				},
			},
			expectedReserved: map[types.NamespacedName]map[string]int32{
				{Namespace: vpodNamespace + "-a", Name: vpodName}: {
					"statefulset-name-0": 18,
				},
				{Namespace: vpodNamespace, Name: vpodName}: {
					"statefulset-name-0": 2,
				},
			},
			unschedulablePods: sets.New[int32](1),
			err:               controller.NewRequeueAfter(5 * time.Second),
		},
		{
			name:      "Unschedulable middle pod, with reserved and some space",
			vreplicas: 20,
			replicas:  int32(3),
			capacity:  20,
			expected: []duckv1alpha1.Placement{
				{PodName: "statefulset-name-0", VReplicas: 2},
				{PodName: "statefulset-name-2", VReplicas: 18},
			},
			initialReserved: map[types.NamespacedName]map[string]int32{
				{Namespace: vpodNamespace + "-a", Name: vpodName}: {
					"statefulset-name-0": 18,
				},
			},
			expectedReserved: map[types.NamespacedName]map[string]int32{
				{Namespace: vpodNamespace + "-a", Name: vpodName}: {
					"statefulset-name-0": 18,
				},
				{Namespace: vpodNamespace, Name: vpodName}: {
					"statefulset-name-0": 2,
					"statefulset-name-2": 18,
				},
			},
			unschedulablePods: sets.New[int32](1),
		},
		{
			name:        "minReplicas=3, 1 vreplica, 3 replicas, spread across all pods",
			vreplicas:   1,
			replicas:    int32(3),
			minReplicas: 3,
			expected: []duckv1alpha1.Placement{
				{PodName: "statefulset-name-0", VReplicas: 1},
				{PodName: "statefulset-name-1", VReplicas: 1},
				{PodName: "statefulset-name-2", VReplicas: 1},
			},
		},
		{
			name:        "minReplicas=3, 1 vreplica, 1 replica, place what we can",
			vreplicas:   1,
			replicas:    int32(1),
			minReplicas: 3,
			expected: []duckv1alpha1.Placement{
				{PodName: "statefulset-name-0", VReplicas: 1},
			},
		},
		{
			name:        "minReplicas=3, 5 vreplicas, 3 replicas, vreplicas > minReplicas uses normal behavior",
			vreplicas:   5,
			replicas:    int32(3),
			minReplicas: 3,
			expected: []duckv1alpha1.Placement{
				{PodName: "statefulset-name-0", VReplicas: 2},
				{PodName: "statefulset-name-1", VReplicas: 2},
				{PodName: "statefulset-name-2", VReplicas: 1},
			},
		},
		{
			name:        "minReplicas=0, 1 vreplica, 1 replica, disabled minReplicas uses normal behavior",
			vreplicas:   1,
			replicas:    int32(1),
			minReplicas: 0,
			expected: []duckv1alpha1.Placement{
				{PodName: "statefulset-name-0", VReplicas: 1},
			},
		},
		{
			name:        "minReplicas=3, already spread across 3 pods, no change",
			vreplicas:   1,
			replicas:    int32(3),
			minReplicas: 3,
			placements: []duckv1alpha1.Placement{
				{PodName: "statefulset-name-0", VReplicas: 1},
				{PodName: "statefulset-name-1", VReplicas: 1},
				{PodName: "statefulset-name-2", VReplicas: 1},
			},
			expected: []duckv1alpha1.Placement{
				{PodName: "statefulset-name-0", VReplicas: 1},
				{PodName: "statefulset-name-1", VReplicas: 1},
				{PodName: "statefulset-name-2", VReplicas: 1},
			},
		},
		{
			name:        "minReplicas reduced from 3 to 1, scale down placements",
			vreplicas:   1,
			replicas:    int32(3),
			minReplicas: 1,
			placements: []duckv1alpha1.Placement{
				{PodName: "statefulset-name-0", VReplicas: 1},
				{PodName: "statefulset-name-1", VReplicas: 1},
				{PodName: "statefulset-name-2", VReplicas: 1},
			},
			expected: []duckv1alpha1.Placement{
				{PodName: "statefulset-name-0", VReplicas: 1},
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, _ := tscheduler.SetupFakeContext(t)
			podlist := make([]runtime.Object, 0, tc.replicas)

			vpodClient := tscheduler.NewVPodClient()
			vpod := vpodClient.Create(vpodNamespace, vpodName, tc.vreplicas, tc.placements)
			for vPodKey, res := range tc.initialReserved {
				if vPodKey.Namespace == vpodNamespace && vPodKey.Name == vpodName {
					continue
				}
				var placements []duckv1alpha1.Placement
				count := int32(0)
				for pod, vReplicas := range res {
					count += vReplicas
					placements = append(placements, duckv1alpha1.Placement{
						PodName:   pod,
						VReplicas: vReplicas,
					})
				}
				vpodClient.Create(vPodKey.Namespace, vPodKey.Name, count, placements)
			}

			for i := int32(0); i < tc.replicas; i++ {
				nodeName := "node" + fmt.Sprint(i)
				podName := sfsName + "-" + fmt.Sprint(i)
				if tc.unschedulablePods.Has(i) {
					nodeName = ""
				}
				pod, err := kubeclient.Get(ctx).CoreV1().Pods(testNs).Create(ctx, tscheduler.MakePod(testNs, podName, nodeName), metav1.CreateOptions{})
				if err != nil {
					t.Fatal("unexpected error", err)
				}
				podlist = append(podlist, pod)
			}

			capacity := int32(10)
			if tc.capacity > 0 {
				capacity = tc.capacity
			}

			_, err := kubeclient.Get(ctx).AppsV1().StatefulSets(testNs).Create(ctx, tscheduler.MakeStatefulset(testNs, sfsName, tc.replicas), metav1.CreateOptions{})
			if err != nil {
				t.Fatal("unexpected error", err)
			}
			lsp := listers.NewListers(podlist)
			scaleCache := scheduler.NewScaleCache(ctx, testNs, kubeclient.Get(ctx).AppsV1().StatefulSets(testNs), scheduler.ScaleCacheConfig{RefreshPeriod: time.Minute * 5})
			sa := state.NewStateBuilder(sfsName, vpodClient.List, capacity, lsp.GetPodLister().Pods(testNs), scaleCache)
			cfg := &Config{
				StatefulSetNamespace: testNs,
				StatefulSetName:      sfsName,
				VPodLister:           vpodClient.List,
				MinReplicas:          tc.minReplicas,
			}
			s := newStatefulSetScheduler(ctx, cfg, sa, nil)
			err = s.Promote(reconciler.UniversalBucket(), func(bucket reconciler.Bucket, name types.NamespacedName) {})
			if err != nil {
				t.Fatal("unexpected error", err)
			}
			if tc.initialReserved != nil {
				s.reservedMu.Lock()
				s.reserved = tc.initialReserved
				s.reservedMu.Unlock()
			}

			// Give some time for the informer to notify the scheduler and set the number of replicas
			err = wait.PollUntilContextTimeout(ctx, 200*time.Millisecond, time.Second, true, func(ctx context.Context) (bool, error) {
				s.lock.Lock()
				defer s.lock.Unlock()
				return s.replicas == tc.replicas, nil
			})
			if err != nil {
				t.Fatalf("expected number of statefulset replica to be %d (got %d)", tc.replicas, s.replicas)
			}

			placements, err := s.Schedule(ctx, vpod)

			if tc.err == nil && err != nil {
				t.Fatal("unexpected error", err)
			}

			if tc.err != nil && err == nil {
				t.Fatal("expected error, got none")
			}

			if !reflect.DeepEqual(placements, tc.expected) {
				t.Errorf("placements: got %v, want %v", placements, tc.expected)
			}

			if tc.expectedReserved != nil {
				res := s.Reserved()
				if !reflect.DeepEqual(tc.expectedReserved, res) {
					t.Errorf("expected reserved: got %v, want %v", placements, tc.expected)
				}
			}
		})
	}
}

// TestPromoteKeepsPlacements checks that a new leader takes the placements that are already
// committed into account, also when it has an autoscaler that is leader aware.
func TestPromoteKeepsPlacements(t *testing.T) {
	ctx, _ := tscheduler.SetupFakeContext(t)

	const replicas, capacity = int32(2), int32(10)
	_, err := kubeclient.Get(ctx).AppsV1().StatefulSets(testNs).Create(ctx, tscheduler.MakeStatefulset(testNs, sfsName, replicas), metav1.CreateOptions{})
	if err != nil {
		t.Fatal("unexpected error", err)
	}
	podlist := make([]runtime.Object, 0, replicas)
	for i := int32(0); i < replicas; i++ {
		pod, err := kubeclient.Get(ctx).CoreV1().Pods(testNs).Create(ctx, tscheduler.MakePod(testNs, sfsName+"-"+fmt.Sprint(i), "node"+fmt.Sprint(i)), metav1.CreateOptions{})
		if err != nil {
			t.Fatal("unexpected error", err)
		}
		podlist = append(podlist, pod)
	}

	// pod 0 is full, the vreplicas of the other vpod are on pod 1.
	vpodClient := tscheduler.NewVPodClient()
	full := vpodClient.Create(vpodNamespace, vpodName+"-full", capacity, []duckv1alpha1.Placement{{PodName: sfsName + "-0", VReplicas: capacity}})
	other := vpodClient.Create(vpodNamespace, vpodName+"-other", 2, []duckv1alpha1.Placement{{PodName: sfsName + "-1", VReplicas: 2}})

	lsp := listers.NewListers(podlist)
	scaleCache := scheduler.NewScaleCache(ctx, testNs, kubeclient.Get(ctx).AppsV1().StatefulSets(testNs), scheduler.ScaleCacheConfig{RefreshPeriod: time.Minute * 5})
	sa := state.NewStateBuilder(sfsName, vpodClient.List, capacity, lsp.GetPodLister().Pods(testNs), scaleCache)
	cfg := &Config{
		StatefulSetNamespace: testNs,
		StatefulSetName:      sfsName,
		VPodLister:           vpodClient.List,
		PodCapacity:          capacity,
	}
	s := newStatefulSetScheduler(ctx, cfg, sa, newAutoscaler(cfg, sa, scaleCache))
	if err := s.Promote(reconciler.UniversalBucket(), func(reconciler.Bucket, types.NamespacedName) {}); err != nil {
		t.Fatal("unexpected error", err)
	}

	want := map[types.NamespacedName]map[string]int32{
		full.GetKey():  {sfsName + "-0": capacity},
		other.GetKey(): {sfsName + "-1": 2},
	}
	if got := s.Reserved(); !reflect.DeepEqual(want, got) {
		t.Errorf("reserved after promotion: got %v, want %v", got, want)
	}

	// Nothing has changed, so the placements must stay as they are.
	placements, err := s.Schedule(ctx, other)
	if err != nil {
		t.Fatal("unexpected error", err)
	}
	if !reflect.DeepEqual(placements, other.GetPlacements()) {
		t.Errorf("placements: got %v, want %v", placements, other.GetPlacements())
	}
}

func BenchmarkSchedule(b *testing.B) {
	ctx, _ := tscheduler.SetupFakeContext(b)

	_, err := kubeclient.Get(ctx).AppsV1().StatefulSets(testNs).Create(ctx, tscheduler.MakeStatefulset(testNs, sfsName, 10000), metav1.CreateOptions{})
	if err != nil {
		b.Fatal("unexpected error", err)
	}

	vpodClient := tscheduler.NewVPodClient()
	for i := 0; i < 1000; i++ {
		vpodClient.Create(vpodNamespace, vpodName, rand.Int31n(100), nil)
	}
	k8s := kubeclient.Get(ctx).CoreV1()

	podlist := make([]runtime.Object, 0)
	for i := int32(0); i < 10000; i++ {
		nodeName := "node" + fmt.Sprint(i)
		podName := sfsName + "-" + fmt.Sprint(i)
		pod, err := k8s.Pods(testNs).Create(ctx, tscheduler.MakePod(testNs, podName, nodeName), metav1.CreateOptions{})
		if err != nil {
			b.Fatal("unexpected error", err)
		}
		podlist = append(podlist, pod)
	}
	lsp := listers.NewListers(podlist)
	scaleCache := scheduler.NewScaleCache(ctx, testNs, kubeclient.Get(ctx).AppsV1().StatefulSets(testNs), scheduler.ScaleCacheConfig{RefreshPeriod: time.Minute * 5})
	sa := state.NewStateBuilder(sfsName, vpodClient.List, 20, lsp.GetPodLister().Pods(testNs), scaleCache)
	cfg := &Config{
		StatefulSetNamespace: testNs,
		StatefulSetName:      sfsName,
		VPodLister:           vpodClient.List,
	}
	s := newStatefulSetScheduler(ctx, cfg, sa, nil)
	err = s.Promote(reconciler.UniversalBucket(), func(bucket reconciler.Bucket, name types.NamespacedName) {})
	if err != nil {
		b.Fatal("unexpected error", err)
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := s.Schedule(ctx, vpodClient.Random()); err != nil {
			b.Fatal("unexpected error", err)
		}
	}
}
