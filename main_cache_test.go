//
// Copyright 2022 IBM Corporation
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
//

package main

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	toolscache "k8s.io/client-go/tools/cache"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	res "github.com/IBM/ibm-commonui-operator/controllers/resources"
)

// These tests describe how the multi-namespace filtered cache built by
// getFilteredCache must behave. They run against a real API server (envtest)
// and require KUBEBUILDER_ASSETS to be set; they are skipped otherwise.

const (
	watchedNS1   = "cache-test-1"
	watchedNS2   = "cache-test-2"
	unwatchedNS  = "cache-test-3"
	matchedName  = "match"
	plainName    = "plain"
	otherSecret  = "other-secret"
	configMapKey = "cm"
)

var managedLabels = map[string]string{
	"app.kubernetes.io/instance":   "ibm-commonui-operator",
	"app.kubernetes.io/managed-by": "ibm-commonui-operator",
}

func newDeployment(ns, name string, lbls map[string]string) *appsv1.Deployment {
	podLabels := map[string]string{"app": name}
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: lbls},
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: podLabels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: podLabels},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "busybox"}}},
			},
		},
	}
}

func newService(ns, name string, lbls map[string]string) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: lbls},
		Spec:       corev1.ServiceSpec{Ports: []corev1.ServicePort{{Port: 80}}},
	}
}

func newSecret(ns, name string, lbls map[string]string) *corev1.Secret {
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: lbls}}
}

func newConfigMap(ns, name string) *corev1.ConfigMap {
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}}
}

// cacheTestEnv starts envtest, creates fixtures, and starts a manager that uses
// getFilteredCache for the two watched namespaces. It returns the client the
// operator would use plus an uncached client for direct API access.
func cacheTestEnv(t *testing.T) (ctx context.Context, mgr ctrl.Manager, direct client.Client) {
	t.Helper()

	testEnv := &envtest.Environment{}
	cfg, err := testEnv.Start()
	if err != nil {
		t.Skipf("envtest not available (set KUBEBUILDER_ASSETS): %v", err)
	}
	t.Cleanup(func() { _ = testEnv.Stop() })

	direct, err = client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	for _, ns := range []string{watchedNS1, watchedNS2, unwatchedNS} {
		mustCreate(ctx, t, direct, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})
	}
	for _, ns := range []string{watchedNS1, watchedNS2} {
		mustCreate(ctx, t, direct, newDeployment(ns, matchedName, managedLabels))
		mustCreate(ctx, t, direct, newDeployment(ns, plainName, nil))
		mustCreate(ctx, t, direct, newService(ns, matchedName, managedLabels))
		mustCreate(ctx, t, direct, newService(ns, plainName, nil))
		mustCreate(ctx, t, direct, newSecret(ns, res.UICertSecretName, nil))
		mustCreate(ctx, t, direct, newSecret(ns, otherSecret, nil))
		mustCreate(ctx, t, direct, newConfigMap(ns, configMapKey))
	}
	mustCreate(ctx, t, direct, newDeployment(unwatchedNS, matchedName, managedLabels))
	mustCreate(ctx, t, direct, newConfigMap(unwatchedNS, configMapKey))

	mgr, err = ctrl.NewManager(cfg, ctrl.Options{
		Scheme:  scheme,
		Metrics: metricsserver.Options{BindAddress: "0"},
		Cache:   getFilteredCache([]string{watchedNS1, watchedNS2}),
	})
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = mgr.Start(ctx) }()
	if !mgr.GetCache().WaitForCacheSync(ctx) {
		t.Fatal("cache did not sync")
	}
	return ctx, mgr, direct
}

func mustCreate(ctx context.Context, t *testing.T, c client.Client, obj client.Object) {
	t.Helper()
	if err := c.Create(ctx, obj); err != nil {
		t.Fatalf("create %T %s/%s: %v", obj, obj.GetNamespace(), obj.GetName(), err)
	}
}

// operatorClient is the client the reconciler is given. It is a single place to
// change if the way the operator wraps the manager client changes.
func operatorClient(mgr ctrl.Manager) client.Client {
	return &fallbackClient{Client: mgr.GetClient(), reader: mgr.GetAPIReader()}
}

// observedKeys returns the namespace/name of every object an informer for obj
// delivers an add event for, once it has had time to settle.
func observedKeys(ctx context.Context, t *testing.T, mgr ctrl.Manager, obj client.Object) []string {
	t.Helper()
	informer, err := mgr.GetCache().GetInformer(ctx, obj)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	seen := map[string]struct{}{}
	informer.AddEventHandler(toolscache.ResourceEventHandlerFuncs{
		AddFunc: func(o interface{}) {
			m := o.(metav1ObjectLike)
			mu.Lock()
			seen[m.GetNamespace()+"/"+m.GetName()] = struct{}{}
			mu.Unlock()
		},
	})
	time.Sleep(3 * time.Second)

	mu.Lock()
	defer mu.Unlock()
	keys := make([]string, 0, len(seen))
	for k := range seen {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

type metav1ObjectLike interface {
	GetName() string
	GetNamespace() string
}

func TestInformersOnlySeeFilteredObjects(t *testing.T) {
	ctx, mgr, _ := cacheTestEnv(t)

	cases := []struct {
		name string
		obj  client.Object
		want []string
	}{
		{"Deployment", &appsv1.Deployment{}, []string{watchedNS1 + "/" + matchedName, watchedNS2 + "/" + matchedName}},
		{"Service", &corev1.Service{}, []string{watchedNS1 + "/" + matchedName, watchedNS2 + "/" + matchedName}},
		{"Secret", &corev1.Secret{}, []string{watchedNS1 + "/" + res.UICertSecretName, watchedNS2 + "/" + res.UICertSecretName}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := observedKeys(ctx, t, mgr, tc.obj)
			if fmt.Sprint(got) != fmt.Sprint(tc.want) {
				t.Errorf("informer saw %v, want %v", got, tc.want)
			}
		})
	}
}

func TestUnfilteredTypesAreNotFiltered(t *testing.T) {
	ctx, mgr, _ := cacheTestEnv(t)

	got := observedKeys(ctx, t, mgr, &corev1.ConfigMap{})
	for _, ns := range []string{watchedNS1, watchedNS2} {
		found := false
		for _, k := range got {
			if k == ns+"/"+configMapKey {
				found = true
			}
		}
		if !found {
			t.Errorf("ConfigMap %s/%s missing from informer, saw %v", ns, configMapKey, got)
		}
	}
	for _, k := range got {
		if k == unwatchedNS+"/"+configMapKey {
			t.Errorf("ConfigMap from unwatched namespace %s was cached", unwatchedNS)
		}
	}
}

// A Get must find an object whether or not it passes the cache filter. The
// reconcilers rely on this: a Get that reports NotFound for an existing object
// leads to Create, AlreadyExists and an endless requeue.
func TestGetFindsObjectsRegardlessOfFilter(t *testing.T) {
	ctx, mgr, _ := cacheTestEnv(t)
	c := operatorClient(mgr)

	for _, ns := range []string{watchedNS1, watchedNS2} {
		cases := []struct {
			name string
			key  types.NamespacedName
			obj  client.Object
		}{
			{"labelled Deployment", types.NamespacedName{Namespace: ns, Name: matchedName}, &appsv1.Deployment{}},
			{"unlabelled Deployment", types.NamespacedName{Namespace: ns, Name: plainName}, &appsv1.Deployment{}},
			{"labelled Service", types.NamespacedName{Namespace: ns, Name: matchedName}, &corev1.Service{}},
			{"unlabelled Service", types.NamespacedName{Namespace: ns, Name: plainName}, &corev1.Service{}},
			{"cert Secret", types.NamespacedName{Namespace: ns, Name: res.UICertSecretName}, &corev1.Secret{}},
			{"other Secret", types.NamespacedName{Namespace: ns, Name: otherSecret}, &corev1.Secret{}},
			{"ConfigMap", types.NamespacedName{Namespace: ns, Name: configMapKey}, &corev1.ConfigMap{}},
		}
		for _, tc := range cases {
			t.Run(ns+"/"+tc.name, func(t *testing.T) {
				if err := c.Get(ctx, tc.key, tc.obj); err != nil {
					t.Errorf("Get %v: %v", tc.key, err)
				} else if tc.obj.GetName() != tc.key.Name {
					t.Errorf("Get %v returned object named %q", tc.key, tc.obj.GetName())
				}
			})
		}
	}
}

func TestGetOfMissingObjectIsNotFound(t *testing.T) {
	ctx, mgr, _ := cacheTestEnv(t)
	c := operatorClient(mgr)

	for name, obj := range map[string]client.Object{
		"Deployment": &appsv1.Deployment{},
		"Service":    &corev1.Service{},
		"Secret":     &corev1.Secret{},
	} {
		t.Run(name, func(t *testing.T) {
			err := c.Get(ctx, types.NamespacedName{Namespace: watchedNS1, Name: "does-not-exist"}, obj)
			if !apierrors.IsNotFound(err) {
				t.Errorf("want NotFound, got %v", err)
			}
		})
	}
}

func TestGetInUnwatchedNamespaceFails(t *testing.T) {
	ctx, mgr, _ := cacheTestEnv(t)
	c := operatorClient(mgr)

	err := c.Get(ctx, types.NamespacedName{Namespace: unwatchedNS, Name: matchedName}, &appsv1.Deployment{})
	if err == nil {
		t.Error("expected an error reading from a namespace that is not watched")
	}
}

// Reads of a filtered type must never be served from objects outside the filter
// when listing: List returns what the cache holds for the filter.
func TestListFilteredTypeReturnsFilteredObjects(t *testing.T) {
	ctx, mgr, _ := cacheTestEnv(t)
	c := operatorClient(mgr)

	list := &appsv1.DeploymentList{}
	if err := c.List(ctx, list, client.InNamespace(watchedNS1)); err != nil {
		t.Fatal(err)
	}
	if len(list.Items) != 1 || list.Items[0].Name != matchedName {
		names := []string{}
		for _, d := range list.Items {
			names = append(names, d.Name)
		}
		t.Errorf("List in %s returned %v, want [%s]", watchedNS1, names, matchedName)
	}
}
