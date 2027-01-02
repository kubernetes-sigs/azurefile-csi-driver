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
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/container-storage-interface/spec/lib/go/csi"
)

// identityFileName is a file in every folder that says which folder it is.
const identityFileName = "id.txt"

// storageCredentials are the account name and key of a volume secret.
type storageCredentials struct{ accountName, accountKey string }

// testVolume is a persistent volume that points to a folder of a share.
type testVolume struct {
	server, share, folder string
	credentials           storageCredentials
	mountOptions          []string
}

// newTestVolume returns a volume on the first SMB server with valid
// credentials. An empty folder means the root of the share.
func newTestVolume(share, folder string) testVolume {
	return testVolume{
		server:      os.Getenv("SMB_SERVER_A"),
		share:       share,
		folder:      folder,
		credentials: storageCredentials{os.Getenv("SMB_USER"), os.Getenv("SMB_PASSWORD")},
	}
}

// withCredentials returns the same volume with other credentials.
func (volume testVolume) withCredentials(credentials storageCredentials) testVolume {
	volume.credentials = credentials
	return volume
}

// id returns a volume ID in the format of the driver.
func (volume testVolume) id() string {
	return fmt.Sprintf("rg#%s#%s#%s", volume.server, volume.share, volume.folder)
}

// capability returns the access mode and the mount options of the volume.
func (volume testVolume) capability() *csi.VolumeCapability {
	return &csi.VolumeCapability{
		AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{MountFlags: volume.mountOptions}},
		AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER},
	}
}

// stagingPath returns the path that kubelet would use. It has a hash because
// volume IDs can have characters that are not valid in paths.
func (volume testVolume) stagingPath() string {
	volumeHash := fmt.Sprintf("%x", sha256.Sum256([]byte(volume.id())))
	return filepath.Join(kubeletDirectory, "plugins", "kubernetes.io", "csi", "file.csi.azure.com", volumeHash, "globalmount")
}

// remotePath returns the SMB path of the volume, for messages.
func (volume testVolume) remotePath() string {
	return strings.TrimSuffix(fmt.Sprintf("//%s/%s/%s", volume.server, volume.share, volume.folder), "/")
}

// identity returns the content of the identity file in the folder of the volume.
func (volume testVolume) identity() string {
	return strings.ToLower(volume.server + "/" + volume.share + "/" + volume.folder)
}
