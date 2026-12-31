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

// kubelet stages existing volumes again after a reboot.
func TestBeforeRestage(t *testing.T) {
	mustStageAndRead(t, newTestVolume("restage", "dira"))
	mustStageAndRead(t, newTestVolume("restage", "dirb"))
}

func TestAfterRestage(t *testing.T) {
	requireRebootedNode(t, "restage")
	mustStageAndRead(t, newTestVolume("restage", "dira"))
	mustStageAndRead(t, newTestVolume("restage", "dirb"))
}

// Restarting only the plugin must not affect existing or new volumes.
func TestBeforePluginRestart(t *testing.T) {
	existingVolume := newTestVolume("pluginrestart", "dira")
	mustStageAndRead(t, existingVolume)

	runningPlugin.kill()
	restartedPlugin, err := startPluginProcess()
	if err != nil {
		t.Fatalf("restart the node plugin: %v", err)
	}
	runningPlugin = restartedPlugin

	mustReadStagedVolume(t, existingVolume)
	mustStageAndRead(t, existingVolume)
	mustStageAndRead(t, newTestVolume("pluginrestart", "dirb"))
}

// Volumes must recover after the SMB server drops every connection.
func TestBeforeServerOutage(t *testing.T) {
	mustStageAndRead(t, newTestVolume("serveroutage", "dira"))
}

func TestRecoveryServerOutage(t *testing.T) {
	mustStageAndReadWithRetries(t, newTestVolume("serveroutage", "dira"))
	mustStageAndRead(t, newTestVolume("serveroutage", "dirb"))
}

// Pods must be able to terminate while the SMB server is down.
func TestBeforeUnstageDuringOutage(t *testing.T) {
	volume := newTestVolume("unstageduringoutage", "dira")
	mustStageAndRead(t, volume)
	mustPublish(t, volume, "unstageduringoutage")
}

func TestOutageUnstageDuringOutage(t *testing.T) {
	volume := newTestVolume("unstageduringoutage", "dira")
	if _, err := os.ReadFile(filepath.Join(volume.stagingPath(), identityFileName)); err == nil {
		t.Fatal("precondition: the SMB server is still up")
	}
	mustUnpublish(t, volume, "unstageduringoutage")
	mustUnstage(t, volume)
}

func TestRecoveryUnstageDuringOutage(t *testing.T) {
	mustStageAndReadWithRetries(t, newTestVolume("unstageduringoutage", "dira"))
}
