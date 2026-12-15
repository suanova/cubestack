/*
Copyright 2026.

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

package consoleproxy

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

const (
	// sessionAnnotation is stamped on the VMEnvironment at websocket connect
	// and disconnect; the controller mirrors it to status.lastActivityTime.
	sessionAnnotation = "ai.cubestack.io/console-session-at"
	// activityPatchTimeout bounds the annotation write so a slow API server
	// cannot stall a console handshake or teardown.
	activityPatchTimeout = 5 * time.Second
)

var vmEnvironmentGVR = schema.GroupVersionResource{
	Group:    vmEnvironmentGroup,
	Version:  "v1alpha1",
	Resource: vmEnvironmentResource,
}

// markSession records console activity on the VMEnvironment. The timestamp is
// captured at the event, and the API write is dispatched asynchronously so a
// slow API server cannot stall a console handshake or teardown. Failures are
// logged and never affect the console session: the annotation is bookkeeping,
// and the RBAC grant lets the proxy only merge-patch this one key.
func (s *server) markSession(namespace, name string) {
	stamp := s.now().UTC().Format(time.RFC3339)
	go s.patchSession(namespace, name, stamp)
}

func (s *server) patchSession(namespace, name, stamp string) {
	ctx, cancel := context.WithTimeout(context.Background(), activityPatchTimeout)
	defer cancel()
	patch := fmt.Sprintf(`{"metadata":{"annotations":{%q:%q}}}`, sessionAnnotation, stamp)
	_, err := s.dyn.Resource(vmEnvironmentGVR).Namespace(namespace).Patch(
		ctx, name, types.MergePatchType, []byte(patch), metav1.PatchOptions{})
	if err != nil {
		slog.Warn("Could not record console session activity", "namespace", namespace, "name", name, "err", err)
	}
}
