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
	"os"
	"path/filepath"
	"testing"
)

// A folder that is new to the node must mount after a reboot, even if the
// node already knew other folders of the same share.
func TestBeforeNewFolder(t *testing.T) {
	mustStageAndRead(t, newTestVolume("newfolder", "dira"))
}

func TestAfterNewFolder(t *testing.T) {
	skipKnownIssueOn(t, "windows", "https://github.com/kubernetes-sigs/azurefile-csi-driver/issues/3598")
	requireRebootedNode(t, "newfolder")
	knownFolder, newFolder := newTestVolume("newfolder", "dira"), newTestVolume("newfolder", "dirb")
	mustStageAndRead(t, knownFolder)
	mustStageAndRead(t, newFolder)
	mustReadStagedVolume(t, knownFolder)
}

// The same share name on two servers must stay independent.
func TestBeforeTwoServers(t *testing.T) {
	volumeOnServerA, volumeOnServerB := newTestVolume("twoservers", "dira"), newTestVolume("twoservers", "dira")
	volumeOnServerB.server = os.Getenv("SMB_SERVER_B")
	mustStageAndRead(t, volumeOnServerA)
	mustStageAndRead(t, volumeOnServerB)
	mustUnstage(t, volumeOnServerA)
	mustReadStagedVolume(t, volumeOnServerB)
}

// A volume for the share root and one for a folder of it can coexist.
func TestBeforeShareRoot(t *testing.T) {
	mustStageAndRead(t, newTestVolume("shareroot", ""))
	mustStageAndRead(t, newTestVolume("shareroot", "dira"))
}

func TestAfterShareRoot(t *testing.T) {
	requireRebootedNode(t, "shareroot")
	rootVolume, folderVolume := newTestVolume("shareroot", ""), newTestVolume("shareroot", "dira")
	mustStageAndRead(t, rootVolume)
	mustStageAndRead(t, folderVolume)
	mustUnstage(t, rootVolume)
	mustReadStagedVolume(t, folderVolume)
}

// A folder that does not exist must fail and must not affect other volumes.
func TestBeforeMissingFolder(t *testing.T) {
	stagedVolume := newTestVolume("missingfolder", "dira")
	mustStageAndRead(t, stagedVolume)
	mustRejectStage(t, newTestVolume("missingfolder", "doesnotexist"))
	mustReadStagedVolume(t, stagedVolume)
	mustStageAndRead(t, newTestVolume("missingfolder", "dirb"))
}

// unusualFolderNames are valid names that are easy to break: nested folders,
// spaces, non-ASCII characters and characters that shells interpret.
var unusualFolderNames = []string{"dira/nested", "with space", "acentuación/日本語", "it's $HOME & more"}

func TestBeforeFolderNames(t *testing.T) {
	rootVolume := newTestVolume("foldernames", "")
	mustStageAndRead(t, rootVolume)
	for _, folderName := range unusualFolderNames {
		t.Run(folderName, func(t *testing.T) {
			folderVolume := newTestVolume("foldernames", folderName)

			// Create the folder through the volume of the share root.
			folderPath := filepath.Join(rootVolume.stagingPath(), filepath.FromSlash(folderName))
			if err := os.MkdirAll(folderPath, 0750); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(folderPath, identityFileName), []byte(folderVolume.identity()), 0600); err != nil {
				t.Fatal(err)
			}

			mustStageAndRead(t, folderVolume)
			mustUnstage(t, folderVolume)
			mustStageAndRead(t, folderVolume)
		})
	}
}

func TestAfterFolderNames(t *testing.T) {
	requireRebootedNode(t, "foldernames")
	for _, folderName := range unusualFolderNames {
		t.Run(folderName, func(t *testing.T) { mustStageAndRead(t, newTestVolume("foldernames", folderName)) })
	}
}
