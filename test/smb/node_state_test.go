//go:build smbtest && (linux || windows)

/*
Copyright 2026 The Kubernetes Authors.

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

package smb

import (
	"fmt"
	"os"
	"runtime"
	"strings"
	"testing"
)

// nodeIsConnectedToShare says whether the node has a connection to a share of
// the first SMB server, or to any of its folders.
func nodeIsConnectedToShare(t *testing.T, share string) bool {
	t.Helper()
	sharePath := strings.ToLower(fmt.Sprintf("//%s/%s", os.Getenv("SMB_SERVER_A"), share))
	for _, connection := range strings.Split(strings.ToLower(listConnections(t)), "\n") {
		if strings.HasPrefix(connection, sharePath+"/") || strings.HasPrefix(connection, sharePath+" ") {
			return true
		}
	}
	return false
}

// requireRebootedNode checks that a share is in the state that a reboot leaves.
func requireRebootedNode(t *testing.T, share string) {
	t.Helper()
	if nodeIsConnectedToShare(t, share) != connectionsSurviveReboot {
		t.Fatalf("precondition: share %s connected after the reboot: %v, want %v", share, !connectionsSurviveReboot, connectionsSurviveReboot)
	}
}

// skipKnownIssueOn skips a scenario that fails today on an operating system,
// unless run.ps1 gets -KnownIssues.
func skipKnownIssueOn(t *testing.T, operatingSystem, reason string) {
	t.Helper()
	if runtime.GOOS == operatingSystem && !strings.EqualFold(os.Getenv("KNOWN_ISSUES"), "true") {
		t.Skipf("known issue: %s", reason)
	}
}
