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
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// SMB paths are case-insensitive, so two volumes can use different case for
// the same folder. Unstaging one must keep the mapping that the other needs.
func TestBeforeDifferentCase(t *testing.T) {
	skipKnownIssueOn(t, "windows", "NodeUnstageVolume compares remote paths case-sensitively")
	lowerCaseVolume, upperCaseVolume := newTestVolume("differentcase", "dira"), newTestVolume("DIFFERENTCASE", "DIRA")
	mustStageAndRead(t, lowerCaseVolume)
	mustStageAndRead(t, upperCaseVolume)

	mustUnstage(t, lowerCaseVolume)
	if !nodeIsConnectedToShare(t, "differentcase") {
		t.Fatalf("the mapping was removed while %s still needs it", upperCaseVolume.remotePath())
	}
	mustReadStagedVolume(t, upperCaseVolume)

	mustUnstage(t, upperCaseVolume)
	if nodeIsConnectedToShare(t, "differentcase") {
		t.Fatalf("connection left behind after the last unstage:\n%s", listConnections(t))
	}
}

// An existing volume whose mapping is gone should recover when it is staged again.
func TestBeforeMissingMapping(t *testing.T) {
	mustStageAndRead(t, newTestVolume("missingmapping", "dira"))
}

func TestAfterMissingMapping(t *testing.T) {
	skipKnownIssueOn(t, "windows", "NodeStageVolume fails with access denied before it maps the share")
	requireRebootedNode(t, "missingmapping")
	volume := newTestVolume("missingmapping", "dira")

	// Remove the mapping without telling the plugin.
	mustRunPowerShell(t, fmt.Sprintf(`Get-SmbGlobalMapping | Where-Object RemotePath -like '\\%s\%s*' | Remove-SmbGlobalMapping -Force`, volume.server, volume.share))
	if _, err := os.ReadFile(filepath.Join(volume.stagingPath(), identityFileName)); err == nil {
		t.Fatal("precondition: the volume is still readable without its mapping")
	}

	mustStageAndRead(t, volume)
}
