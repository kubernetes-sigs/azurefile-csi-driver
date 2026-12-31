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
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
)

// The mount options of a volume must reach the mount.
func TestBeforeMountOptions(t *testing.T) {
	volume := newTestVolume("mountoptions", "dira")
	volume.mountOptions = []string{"uid=1000", "gid=2000", "file_mode=0640", "dir_mode=0750"}
	mustStageAndRead(t, volume)
	mustHaveOwnerAndMode(t, volume.stagingPath(), 1000, 2000, 0750)
	mustHaveOwnerAndMode(t, filepath.Join(volume.stagingPath(), identityFileName), 1000, 2000, 0640)
}

// mustHaveOwnerAndMode checks the user, the group and the permissions of a path.
func mustHaveOwnerAndMode(t *testing.T, path string, expectedUser, expectedGroup uint32, expectedMode os.FileMode) {
	t.Helper()
	fileInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	owner := fileInfo.Sys().(*syscall.Stat_t)
	if owner.Uid != expectedUser || owner.Gid != expectedGroup || fileInfo.Mode().Perm() != expectedMode {
		t.Fatalf("%s: got owner %d:%d and mode %o, want owner %d:%d and mode %o",
			path, owner.Uid, owner.Gid, fileInfo.Mode().Perm(), expectedUser, expectedGroup, expectedMode)
	}
}

// A read-only pod must not be able to write, and must not affect other pods.
func TestBeforeReadOnlyPod(t *testing.T) {
	volume := newTestVolume("readonlypod", "dira")
	mustStageAndRead(t, volume)
	mustPublishReadOnly(t, volume, "reader")
	mustPublish(t, volume, "writer")

	if err := writePodData("reader", "rejected"); !errors.Is(err, syscall.EROFS) {
		t.Fatalf("write from a read-only pod: got %v, want %v", err, syscall.EROFS)
	}
	mustWritePodData(t, "writer", "hello")
	mustReadPodData(t, "reader", "hello")
}

// mustPublishReadOnly makes a staged volume available to a pod that cannot write to it.
func mustPublishReadOnly(t *testing.T, volume testVolume, podName string) {
	t.Helper()
	mustCallPublish(t, volume, &csi.NodePublishVolumeRequest{TargetPath: podMountPath(podName), Readonly: true})
}
