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

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// fallbackClient wraps the manager's client so that a Get of a type whose cache is filtered
// (see getFilteredCache) is retried directly against the API server when the cache reports
// NotFound. The cache only holds objects that match its filter, so NotFound from the cache does not
// mean the object does not exist. Without the retry a reconciler would try to Create an object
// that already exists and requeue indefinitely.
//
// Only Get is affected, and only for the filtered types. The retry does not populate the cache.
type fallbackClient struct {
	client.Client
	reader client.Reader
}

var _ client.Client = &fallbackClient{}

func (f *fallbackClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	err := f.Client.Get(ctx, key, obj, opts...)
	if apierrors.IsNotFound(err) && isFilteredType(obj) {
		return f.reader.Get(ctx, key, obj, opts...)
	}
	return err
}

// isFilteredType reports whether obj is one of the types restricted by getFilteredCache.
func isFilteredType(obj client.Object) bool {
	switch obj.(type) {
	case *appsv1.Deployment, *corev1.Service, *corev1.Secret:
		return true
	}
	return false
}
