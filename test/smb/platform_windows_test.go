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
	"os/exec"
	"strings"
	"testing"
)

const (
	kubeletDirectory = `C:\var\lib\kubelet`

	// Windows restores the SMB global mappings when it boots.
	connectionsSurviveReboot = true
)

// platformPluginArgs returns the plugin flags that only Windows needs.
func platformPluginArgs() []string {
	return []string{"--enable-windows-host-process=true", "--use-win-cim-api=" + strings.ToLower(os.Getenv("USE_CIM"))}
}

// listConnections returns the SMB global mappings, one per line, starting with
// the remote path. It uses slashes, as on Linux.
func listConnections(t *testing.T) string {
	t.Helper()
	mappings := mustRunPowerShell(t, `Get-SmbGlobalMapping | ForEach-Object { "$($_.RemotePath) $($_.Status)" }`)
	return strings.ReplaceAll(mappings, `\`, "/")
}

// mustRunPowerShell runs a script and returns its output.
func mustRunPowerShell(t *testing.T, script string) string {
	t.Helper()
	output, err := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-Command", script).CombinedOutput()
	if err != nil {
		t.Fatalf("powershell %q: %v\n%s", script, err, output)
	}
	return string(output)
}
