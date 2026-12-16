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
	"net/http"
	"testing"
	"time"
)

func TestShutdownClosesHijackedConnectionsAndDrainsWork(t *testing.T) {
	fake, api := newFakeAPI(t)
	srv, proxy := newTestProxy(t, api.URL, time.Time{})
	token := validSession(t, time.Now())

	conn, reader, resp := dialConsole(t, proxy.URL, testConsolePath+"vnc", token, nil)
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("status = %d, want 101", resp.StatusCode)
	}

	srv.closeHijackedConnections()

	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := reader.ReadByte(); err == nil {
		t.Fatal("client connection stayed open after shutdown")
	}
	fake.waitPatches(t, 2)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := srv.waitWork(ctx); err != nil {
		t.Fatalf("console work did not drain: %v", err)
	}
}
