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
	"sync"
	"testing"
)

// Unstaging one folder must not break another one, and the last unstage must
// not leave a connection behind.
func TestBeforeUnstage(t *testing.T) {
	stageAndUnstageTwoFoldersInTurns(t)
	mustStageAndRead(t, newTestVolume("unstage", "dira"))
	mustStageAndRead(t, newTestVolume("unstage", "dirb"))
}

func TestAfterUnstage(t *testing.T) {
	requireRebootedNode(t, "unstage")
	stageAndUnstageTwoFoldersInTurns(t)
}

// stageAndUnstageTwoFoldersInTurns unstages each folder while the other one is
// in use, and then the last one.
func stageAndUnstageTwoFoldersInTurns(t *testing.T) {
	t.Helper()
	firstVolume, secondVolume := newTestVolume("unstage", "dira"), newTestVolume("unstage", "dirb")
	mustStageAndRead(t, firstVolume)
	mustStageAndRead(t, secondVolume)

	mustUnstage(t, firstVolume)
	mustReadStagedVolume(t, secondVolume)

	mustStageAndRead(t, firstVolume)
	mustUnstage(t, secondVolume)
	mustReadStagedVolume(t, firstVolume)

	mustUnstage(t, firstVolume)
	if nodeIsConnectedToShare(t, "unstage") {
		t.Fatalf("connection left behind after the last unstage:\n%s", listConnections(t))
	}
}

// Two pods share a volume. Data written by one is visible to the other and
// survives the first pod, the unstage and the reboot.
func TestBeforePublish(t *testing.T) {
	volume := newTestVolume("publish", "dira")
	mustStageAndRead(t, volume)
	mustPublish(t, volume, "pod1")
	mustPublish(t, volume, "pod2")
	mustWritePodData(t, "pod1", "hello")
	mustReadPodData(t, "pod2", "hello")
	mustReportCapacity(t, volume, "pod1")

	mustUnpublish(t, volume, "pod1")
	mustReadPodData(t, "pod2", "hello")
	mustUnpublish(t, volume, "pod2")
	mustUnstage(t, volume)

	mustStageAndRead(t, volume)
	mustPublish(t, volume, "pod3")
	mustReadPodData(t, "pod3", "hello")
}

func TestAfterPublish(t *testing.T) {
	requireRebootedNode(t, "publish")
	volume := newTestVolume("publish", "dira")
	mustStageAndRead(t, volume)
	mustPublish(t, volume, "pod3")
	mustReadPodData(t, "pod3", "hello")
	mustPublish(t, volume, "pod4")
	mustReadPodData(t, "pod4", "hello")

	mustUnpublish(t, volume, "pod3")
	mustUnpublish(t, volume, "pod4")
	mustUnstage(t, volume)
}

// kubelet retries calls, so repeating them must succeed.
func TestBeforeRepeatedCalls(t *testing.T) {
	volume := newTestVolume("repeatedcalls", "dira")
	mustStageAndRead(t, volume)
	mustStageAndRead(t, volume)
	mustPublish(t, volume, "repeatedcalls")
	mustPublish(t, volume, "repeatedcalls")
	mustUnpublish(t, volume, "repeatedcalls")
	mustUnpublish(t, volume, "repeatedcalls")
	mustUnstage(t, volume)
	mustUnstage(t, volume)
}

// Volumes of the same share are staged and unstaged at the same time.
func TestBeforeConcurrentCalls(t *testing.T) {
	volumes := []testVolume{
		newTestVolume("concurrentcalls", "dira"),
		newTestVolume("concurrentcalls", "dirb"),
		newTestVolume("concurrentcalls", "dirc"),
	}
	for round := 0; round < 3; round++ {
		mustCallConcurrently(t, "NodeStageVolume", volumes, stageVolume)
		for _, volume := range volumes {
			mustReadStagedVolume(t, volume)
		}
		mustCallConcurrently(t, "NodeUnstageVolume", volumes, unstageVolume)
	}
}

// mustCallConcurrently calls the plugin for every volume at the same time.
func mustCallConcurrently(t *testing.T, methodName string, volumes []testVolume, callNode func(testVolume) error) {
	t.Helper()
	callErrors := make([]error, len(volumes))
	var pendingCalls sync.WaitGroup
	for volumeIndex, volume := range volumes {
		pendingCalls.Add(1)
		go func() {
			defer pendingCalls.Done()
			callErrors[volumeIndex] = callNode(volume)
		}()
	}
	pendingCalls.Wait()

	for volumeIndex, err := range callErrors {
		if err != nil {
			t.Fatalf("%s(%s): %v", methodName, volumes[volumeIndex].remotePath(), err)
		}
	}
}
