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
	"testing"
	"time"
)

func TestPatchSessionKeepsNewerTimestamp(t *testing.T) {
	fake, api := newFakeAPI(t)
	srv, _ := newTestProxy(t, api.URL, time.Time{})
	newer := "2026-01-02T03:04:06Z"
	fake.seedAnnotation(sessionAnnotation, newer)

	srv.patchSession(testNamespace, testVMName, "2026-01-02T03:04:05Z")

	if patches := fake.snapshotPatch(); len(patches) != 0 {
		t.Errorf("older session stamp issued %d patches, want 0", len(patches))
	}
	if got := fake.sessionAnnotation(); got != newer {
		t.Errorf("stored annotation = %q, want %q", got, newer)
	}
}

func TestPatchSessionRetriesOnConflict(t *testing.T) {
	fake, api := newFakeAPI(t)
	srv, _ := newTestProxy(t, api.URL, time.Time{})
	fake.mu.Lock()
	fake.conflictOnce = true
	fake.mu.Unlock()
	want := "2026-01-02T03:04:05Z"

	srv.patchSession(testNamespace, testVMName, want)

	if patches := fake.snapshotPatch(); len(patches) != 2 {
		t.Errorf("conflict retry issued %d patches, want 2", len(patches))
	}
	if got := fake.sessionAnnotation(); got != want {
		t.Errorf("stored annotation = %q, want %q", got, want)
	}
}
