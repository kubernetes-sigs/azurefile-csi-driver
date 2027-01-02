//go:build smbtest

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
	"os"
	"strings"
	"testing"
)

const (
	kubeletDirectory = "/var/lib/kubelet"

	// A reboot drops the mounts and keeps the directories.
	connectionsSurviveReboot = false
)

// platformPluginArgs returns the plugin flags that only Linux needs.
func platformPluginArgs() []string { return nil }

// listConnections returns the cifs mounts, one per line, starting with the remote path.
func listConnections(t *testing.T) string {
	t.Helper()
	mounts, err := os.ReadFile("/proc/mounts")
	if err != nil {
		t.Fatal(err)
	}
	var cifsMounts []string
	for _, mount := range strings.Split(string(mounts), "\n") {
		if strings.Contains(mount, " cifs ") {
			cifsMounts = append(cifsMounts, mount)
		}
	}
	return strings.Join(cifsMounts, "\n")
}
