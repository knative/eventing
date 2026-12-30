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

	"go.uber.org/zap"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrs "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"
	"knative.dev/pkg/configmap"
	"knative.dev/pkg/controller"
	"knative.dev/pkg/logging"
	pkgreconciler "knative.dev/pkg/reconciler"

	apisconfig "knative.dev/eventing/pkg/apis/config"
	"knative.dev/eventing/pkg/apis/eventing"
	clientset "knative.dev/eventing/pkg/client/clientset/versioned"
	eventingclient "knative.dev/eventing/pkg/client/injection/client"
	brokerinformer "knative.dev/eventing/pkg/client/injection/informers/eventing/v1/broker"
	eventingv1listers "knative.dev/eventing/pkg/client/listers/eventing/v1"
)

// defaultingReconciler applies the defaults a Broker missed because the
// defaulting webhook was not serving when it was created.
type defaultingReconciler struct {
	pkgreconciler.LeaderAwareFuncs

	eventingClientSet clientset.Interface
	brokerLister      eventingv1listers.BrokerLister
	configStore       *apisconfig.Store
}

var _ pkgreconciler.LeaderAware = (*defaultingReconciler)(nil)

// NewDefaultingController returns a controller that defaults the Brokers the webhook missed.
func NewDefaultingController(ctx context.Context, cmw configmap.Watcher) *controller.Impl {
	logger := logging.FromContext(ctx)
	brokerInformer := brokerinformer.Get(ctx)

	configStore := apisconfig.NewStore(logger.Named("config-br-defaults-store"))
	configStore.WatchConfigs(cmw)

	r := &defaultingReconciler{
		LeaderAwareFuncs: pkgreconciler.LeaderAwareFuncs{
			PromoteFunc: func(bkt pkgreconciler.Bucket, enq func(pkgreconciler.Bucket, types.NamespacedName)) error {
				brokers, err := brokerInformer.Lister().List(labels.Everything())
				if err != nil {
					return err
				}
				for _, b := range brokers {
					enq(bkt, types.NamespacedName{Namespace: b.Namespace, Name: b.Name})
				}
				return nil
			},
		},
		eventingClientSet: eventingclient.Get(ctx),
		brokerLister:      brokerInformer.Lister(),
		configStore:       configStore,
	}
	impl := controller.NewContext(ctx, r, controller.ControllerOptions{
		WorkQueueName: "BrokerDefaulting",
		Logger:        logger,
	})
	brokerInformer.Informer().AddEventHandler(controller.HandleAll(impl.Enqueue))

	return impl
}

// Reconcile implements controller.Reconciler.
func (r *defaultingReconciler) Reconcile(ctx context.Context, key string) error {
	namespace, name, err := cache.SplitMetaNamespaceKey(key)
	if err != nil {
		logging.FromContext(ctx).Errorw("Invalid resource key", zap.String("key", key), zap.Error(err))
		return nil
	}
	if !r.IsLeaderFor(types.NamespacedName{Namespace: namespace, Name: name}) {
		return controller.NewSkipKey(key)
	}

	b, err := r.brokerLister.Brokers(namespace).Get(name)
	if apierrs.IsNotFound(err) {
		return nil
	} else if err != nil {
		return err
	}

	class, hasClass := b.Annotations[eventing.BrokerClassKey]
	if hasClass && (class != eventing.MTChannelBrokerClassValue ||
		(b.Spec.Config != nil && b.Spec.Config.Namespace != "")) {
		return nil // Already defaulted, or another controller's Broker.
	}

	defaulted := b.DeepCopy()
	defaulted.SetDefaults(r.configStore.ToContext(ctx))
	if defaulted.Annotations[eventing.BrokerClassKey] != eventing.MTChannelBrokerClassValue ||
		equality.Semantic.DeepEqual(b, defaulted) {
		return nil
	}

	logging.FromContext(ctx).Info("Applying the defaults the Broker missed at creation")
	// A failed update is retried with backoff, e.g. while the webhook is still down.
	_, err = r.eventingClientSet.EventingV1().Brokers(namespace).Update(ctx, defaulted, metav1.UpdateOptions{})
	return err
}
