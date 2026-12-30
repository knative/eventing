/*
Copyright 2026 The Knative Authors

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

package broker

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgotesting "k8s.io/client-go/testing"
	"k8s.io/utils/pointer"
	duckv1 "knative.dev/pkg/apis/duck/v1"
	"knative.dev/pkg/configmap"
	"knative.dev/pkg/controller"
	logtesting "knative.dev/pkg/logging/testing"
	pkgreconciler "knative.dev/pkg/reconciler"
	. "knative.dev/pkg/reconciler/testing"

	apisconfig "knative.dev/eventing/pkg/apis/config"
	eventingduckv1 "knative.dev/eventing/pkg/apis/duck/v1"
	"knative.dev/eventing/pkg/apis/eventing"
	eventingv1 "knative.dev/eventing/pkg/apis/eventing/v1"
	fakeeventingclient "knative.dev/eventing/pkg/client/injection/client/fake"
	brokerinformer "knative.dev/eventing/pkg/client/injection/informers/eventing/v1/broker/fake"
	. "knative.dev/eventing/pkg/reconciler/testing/v1"
)

func defaultsConfigMap() *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: apisconfig.DefaultsConfigName},
		Data: map[string]string{apisconfig.BrokerDefaultsKey: `
clusterDefault:
  brokerClass: MTChannelBasedBroker
  apiVersion: v1
  kind: ConfigMap
  name: test-configmap
  namespace: knative-eventing
  delivery:
    retry: 10
namespaceDefaults:
  other-namespace:
    brokerClass: OtherBroker
    apiVersion: v1
    kind: ConfigMap
    name: other-configmap
    namespace: knative-eventing
`},
	}
}

func TestDefaultingReconcile(t *testing.T) {
	config := func(namespace string) *duckv1.KReference {
		return &duckv1.KReference{APIVersion: "v1", Kind: "ConfigMap", Name: configMapName, Namespace: namespace}
	}
	withClass := WithBrokerClass(eventing.MTChannelBrokerClassValue)
	withDelivery := func(b *eventingv1.Broker) {
		b.Spec.Delivery = &eventingduckv1.DeliverySpec{Retry: pointer.Int32(10)}
	}
	// NewBroker fills in an empty config namespace, so clear it afterwards.
	noConfigNamespace := NewBroker(brokerName, testNS, withClass, WithBrokerConfig(config("")))
	noConfigNamespace.Spec.Config.Namespace = ""

	table := TableTest{{
		Name: "bad workqueue key",
		Key:  "too/many/parts",
	}, {
		Name: "broker not found",
		Key:  testKey,
	}, {
		Name:    "no class and no config",
		Key:     testKey,
		Objects: []runtime.Object{NewBroker(brokerName, testNS)},
		WantUpdates: []clientgotesting.UpdateActionImpl{{
			Object: NewBroker(brokerName, testNS, withClass, WithBrokerConfig(config("knative-eventing")), withDelivery),
		}},
	}, {
		Name:    "class without config",
		Key:     testKey,
		Objects: []runtime.Object{NewBroker(brokerName, testNS, withClass)},
		WantUpdates: []clientgotesting.UpdateActionImpl{{
			Object: NewBroker(brokerName, testNS, withClass, WithBrokerConfig(config("knative-eventing")), withDelivery),
		}},
	}, {
		Name:    "config without namespace",
		Key:     testKey,
		Objects: []runtime.Object{noConfigNamespace},
		WantUpdates: []clientgotesting.UpdateActionImpl{{
			Object: NewBroker(brokerName, testNS, withClass, WithBrokerConfig(config(testNS)), withDelivery),
		}},
	}, {
		Name:    "already defaulted, delivery left unset",
		Key:     testKey,
		Objects: []runtime.Object{NewBroker(brokerName, testNS, withClass, WithBrokerConfig(config(testNS)))},
	}, {
		Name:    "other broker class",
		Key:     testKey,
		Objects: []runtime.Object{NewBroker(brokerName, testNS, WithBrokerClass("OtherBroker"))},
	}, {
		Name:    "no class, another class is the default",
		Key:     "other-namespace/" + brokerName,
		Objects: []runtime.Object{NewBroker(brokerName, "other-namespace")},
	}, {
		Name:         "update fails",
		Key:          testKey,
		Objects:      []runtime.Object{NewBroker(brokerName, testNS)},
		WithReactors: []clientgotesting.ReactionFunc{InduceFailure("update", "brokers")},
		WantErr:      true,
		WantUpdates: []clientgotesting.UpdateActionImpl{{
			Object: NewBroker(brokerName, testNS, withClass, WithBrokerConfig(config("knative-eventing")), withDelivery),
		}},
	}}

	logger := logtesting.TestLogger(t)
	table.Test(t, MakeFactory(func(ctx context.Context, listers *Listers, _ configmap.Watcher) controller.Reconciler {
		configStore := apisconfig.NewStore(logger)
		configStore.OnConfigChanged(defaultsConfigMap())
		return &defaultingReconciler{
			eventingClientSet: fakeeventingclient.Get(ctx),
			brokerLister:      listers.GetBrokerLister(),
			configStore:       configStore,
		}
	}, false, logger))
}

func TestNewDefaultingController(t *testing.T) {
	ctx, _ := SetupFakeContext(t)

	c := NewDefaultingController(ctx, configmap.NewStaticWatcher(defaultsConfigMap()))

	// Brokers that exist before this replica becomes leader must be picked up on promotion.
	if err := brokerinformer.Get(ctx).Informer().GetStore().Add(NewBroker(brokerName, testNS)); err != nil {
		t.Fatal(err)
	}
	var enqueued []types.NamespacedName
	err := c.Reconciler.(pkgreconciler.LeaderAware).Promote(pkgreconciler.UniversalBucket(),
		func(_ pkgreconciler.Bucket, key types.NamespacedName) { enqueued = append(enqueued, key) })
	if err != nil {
		t.Fatal(err)
	}
	if len(enqueued) != 1 || enqueued[0].String() != testKey {
		t.Errorf("Promote enqueued %v, want [%s]", enqueued, testKey)
	}
}
