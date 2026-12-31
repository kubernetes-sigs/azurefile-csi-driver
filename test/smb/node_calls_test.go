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
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// newNodeCallContext limits how long a call to the plugin can take.
func newNodeCallContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 60*time.Second)
}

// stageVolume calls NodeStageVolume.
func stageVolume(volume testVolume) error {
	callContext, cancel := newNodeCallContext()
	defer cancel()
	_, err := runningPlugin.nodeClient.NodeStageVolume(callContext, &csi.NodeStageVolumeRequest{
		VolumeId:          volume.id(),
		StagingTargetPath: volume.stagingPath(),
		VolumeCapability:  volume.capability(),
		VolumeContext:     map[string]string{"server": volume.server, "shareName": volume.share, "folderName": volume.folder},
		Secrets: map[string]string{
			"azurestorageaccountname": volume.credentials.accountName,
			"azurestorageaccountkey":  volume.credentials.accountKey,
		},
	})
	return err
}

// unstageVolume calls NodeUnstageVolume.
func unstageVolume(volume testVolume) error {
	callContext, cancel := newNodeCallContext()
	defer cancel()
	_, err := runningPlugin.nodeClient.NodeUnstageVolume(callContext, &csi.NodeUnstageVolumeRequest{
		VolumeId:          volume.id(),
		StagingTargetPath: volume.stagingPath(),
	})
	return err
}

// mustStageAndRead stages a volume and checks that it leads to its folder.
func mustStageAndRead(t *testing.T, volume testVolume) {
	t.Helper()
	if err := stageVolume(volume); err != nil {
		t.Fatalf("NodeStageVolume(%s): %v\nconnections:\n%s", volume.remotePath(), err, listConnections(t))
	}
	mustReadStagedVolume(t, volume)
}

// mustStageAndReadWithRetries retries as kubelet does, for servers that are coming back.
func mustStageAndReadWithRetries(t *testing.T, volume testVolume) {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for err := stageVolume(volume); err != nil; err = stageVolume(volume) {
		if time.Now().After(deadline) {
			t.Fatalf("NodeStageVolume(%s) did not recover: %v\nconnections:\n%s", volume.remotePath(), err, listConnections(t))
		}
		time.Sleep(2 * time.Second)
	}
	mustReadStagedVolume(t, volume)
}

// mustRejectStage checks that the plugin reports a mount failure. Any other
// error, such as a timeout or a crash of the plugin, is not a rejection.
func mustRejectStage(t *testing.T, volume testVolume) {
	t.Helper()
	if err := stageVolume(volume); status.Code(err) != codes.Internal {
		t.Fatalf("NodeStageVolume(%s): got %v, want an error with code %v", volume.remotePath(), err, codes.Internal)
	}
}

// mustReadStagedVolume checks that the staging path leads to the folder of the volume.
func mustReadStagedVolume(t *testing.T, volume testVolume) {
	t.Helper()
	identity, err := os.ReadFile(filepath.Join(volume.stagingPath(), identityFileName))
	if err != nil {
		t.Fatalf("read %s: %v\nconnections:\n%s", volume.remotePath(), err, listConnections(t))
	}
	if string(identity) != volume.identity() {
		t.Fatalf("read %s: got %q, want %q", volume.remotePath(), identity, volume.identity())
	}
}

// mustUnstage unstages a volume and checks that its staging path is gone.
func mustUnstage(t *testing.T, volume testVolume) {
	t.Helper()
	if err := unstageVolume(volume); err != nil {
		t.Fatalf("NodeUnstageVolume(%s): %v", volume.remotePath(), err)
	}
	mustNotExist(t, volume.stagingPath())
}

// podMountPath returns the path that kubelet would use for the volume of a pod.
func podMountPath(podName string) string {
	return filepath.Join(kubeletDirectory, "pods", podName, "volumes", "kubernetes.io~csi", "pv", "mount")
}

// mustPublish makes a staged volume available to a pod.
func mustPublish(t *testing.T, volume testVolume, podName string) {
	t.Helper()
	mustCallPublish(t, volume, &csi.NodePublishVolumeRequest{TargetPath: podMountPath(podName)})
}

// mustCallPublish adds the fields of the volume to the request and calls NodePublishVolume.
func mustCallPublish(t *testing.T, volume testVolume, request *csi.NodePublishVolumeRequest) {
	t.Helper()
	request.VolumeId = volume.id()
	request.StagingTargetPath = volume.stagingPath()
	request.VolumeCapability = volume.capability()

	// kubelet creates the parent directory.
	if err := os.MkdirAll(filepath.Dir(request.TargetPath), 0750); err != nil {
		t.Fatal(err)
	}

	callContext, cancel := newNodeCallContext()
	defer cancel()
	if _, err := runningPlugin.nodeClient.NodePublishVolume(callContext, request); err != nil {
		t.Fatalf("NodePublishVolume(%s): %v", request.TargetPath, err)
	}
}

// mustUnpublish removes a volume from a pod and checks that its path is gone.
func mustUnpublish(t *testing.T, volume testVolume, podName string) {
	t.Helper()
	callContext, cancel := newNodeCallContext()
	defer cancel()
	if _, err := runningPlugin.nodeClient.NodeUnpublishVolume(callContext, &csi.NodeUnpublishVolumeRequest{
		VolumeId:   volume.id(),
		TargetPath: podMountPath(podName),
	}); err != nil {
		t.Fatalf("NodeUnpublishVolume(%s): %v", podMountPath(podName), err)
	}
	mustNotExist(t, podMountPath(podName))
}

// mustReportCapacity checks that NodeGetVolumeStats returns the size of the volume of a pod.
func mustReportCapacity(t *testing.T, volume testVolume, podName string) {
	t.Helper()
	callContext, cancel := newNodeCallContext()
	defer cancel()
	stats, err := runningPlugin.nodeClient.NodeGetVolumeStats(callContext, &csi.NodeGetVolumeStatsRequest{
		VolumeId:   volume.id(),
		VolumePath: podMountPath(podName),
	})
	if err != nil {
		t.Fatalf("NodeGetVolumeStats(%s): %v", podMountPath(podName), err)
	}
	if len(stats.GetUsage()) == 0 || stats.GetUsage()[0].GetTotal() <= 0 {
		t.Fatalf("NodeGetVolumeStats(%s) returned no capacity: %v", podMountPath(podName), stats)
	}
}

// writePodData writes the data file of a pod.
func writePodData(podName, data string) error {
	return os.WriteFile(filepath.Join(podMountPath(podName), "data.txt"), []byte(data), 0600)
}

// mustWritePodData writes the data file of a pod that can write.
func mustWritePodData(t *testing.T, podName, data string) {
	t.Helper()
	if err := writePodData(podName, data); err != nil {
		t.Fatalf("write from pod %s: %v", podName, err)
	}
}

// mustReadPodData checks the data file that a pod sees.
func mustReadPodData(t *testing.T, podName, expectedData string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(podMountPath(podName), "data.txt"))
	if err != nil {
		t.Fatalf("read from pod %s: %v", podName, err)
	}
	if string(data) != expectedData {
		t.Fatalf("read from pod %s: got %q, want %q", podName, data, expectedData)
	}
}

// mustNotExist checks that a path is gone, without following links.
func mustNotExist(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("%s still exists, or cannot be checked: %v", path, err)
	}
}
