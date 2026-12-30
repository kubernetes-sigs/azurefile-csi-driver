//go:build windows
// +build windows

/*
Copyright 2022 The Kubernetes Authors.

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

package mounter

import (
	"context"
	"fmt"
	"os"
	filepath "path/filepath"
	"strings"

	"k8s.io/klog/v2"
	mount "k8s.io/mount-utils"
	"k8s.io/utils/keymutex"

	"sigs.k8s.io/azurefile-csi-driver/pkg/os/filesystem"
	"sigs.k8s.io/azurefile-csi-driver/pkg/os/smb"
)

var _ CSIProxyMounter = &winMounter{}

type winMounter struct {
	smbAPI          smb.SMBAPI
	remotePathLocks keymutex.KeyMutex
}

func NewWinMounter(useWinCIMAPI bool) *winMounter {
	var smbAPI smb.SMBAPI
	if useWinCIMAPI {
		smbAPI = smb.NewCimSMBAPI()
	} else {
		smbAPI = smb.NewPowerShellSMBAPI()
	}
	return &winMounter{
		smbAPI:          smbAPI,
		remotePathLocks: keymutex.NewHashed(0),
	}
}

func getRemotePathLockKey(remotePath string) string {
	return strings.ToLower(strings.TrimRight(remotePath, `\`))
}

func (mounter *winMounter) SMBMount(source, target, fsType string, mountOptions, sensitiveMountOptions []string) error {
	klog.V(2).Infof("SMBMount: remote path: %s local path: %s", source, target)

	if len(mountOptions) == 0 || len(sensitiveMountOptions) == 0 {
		return fmt.Errorf("empty mountOptions(len: %d) or sensitiveMountOptions(len: %d) is not allowed", len(mountOptions), len(sensitiveMountOptions))
	}

	parentDir := filepath.Dir(target)
	parentExists, err := mounter.ExistsPath(parentDir)
	if err != nil {
		return fmt.Errorf("parent dir: %s exist check failed with err: %v", parentDir, err)
	}

	if !parentExists {
		klog.V(2).Infof("Parent directory %s does not exists. Creating the directory", parentDir)
		if err := mounter.MakeDir(parentDir); err != nil {
			return fmt.Errorf("create of parent dir: %s dailed with error: %v", parentDir, err)
		}
	}

	source = strings.Replace(source, "/", "\\", -1)
	normalizedTarget := normalizeWindowsPath(target)

	klog.V(2).Infof("begin to mount %s on %s", source, normalizedTarget)

	remotePath := source
	localPath := normalizedTarget

	if remotePath == "" {
		return fmt.Errorf("remote path is empty")
	}

	// Map the share root rather than the folder: Windows restores the global mappings after a node
	// reboot, and from then on it rejects any new mapping to the same share with system error 1219
	// (ERROR_SESSION_CREDENTIAL_CONFLICT). With one mapping per share, the restored one is reused.
	shareRoot, err := smb.GetShareRoot(remotePath)
	if err != nil {
		return err
	}

	remotePathLockKey := getRemotePathLockKey(shareRoot)
	mounter.remotePathLocks.LockKey(remotePathLockKey)
	defer func() {
		_ = mounter.remotePathLocks.UnlockKey(remotePathLockKey)
	}()

	username := mountOptions[0]
	password := sensitiveMountOptions[0]
	if err := mounter.ensureShareMappedLocked(remotePath, shareRoot, username, password, isPathValid); err != nil {
		return err
	}
	if err := checkSubFolder(remotePath, shareRoot); err != nil {
		return err
	}

	if len(localPath) != 0 {
		if err := filesystem.ValidatePathWindows(localPath); err != nil {
			return err
		}
		if err := os.Symlink(remotePath, localPath); err != nil {
			return fmt.Errorf("os.Symlink(%s, %s) failed with %v", remotePath, localPath, err)
		}
	}
	klog.V(2).Infof("mount %s on %s successfully", source, normalizedTarget)
	return nil
}

func isPathValid(path string) (bool, error) {
	return filesystem.PathValid(context.Background(), path)
}

// checkSubFolder makes sure that a remote path below the share root is an existing directory. Mapping the
// share root succeeds even if the folder does not exist, and so does creating a symlink to it.
func checkSubFolder(remotePath, shareRoot string) error {
	if getRemotePathLockKey(remotePath) == getRemotePathLockKey(shareRoot) {
		return nil
	}
	info, err := os.Stat(remotePath)
	if err != nil {
		return fmt.Errorf("remote path %s is not accessible: %w", remotePath, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("remote path %s is not a directory", remotePath)
	}
	return nil
}

// ensureShareMappedLocked maps the share root. Previous driver versions created one mapping per folder,
// and if Windows restored them after a reboot it rejects the mapping of the share root. In that case the
// mapping of the folder is used, if there is one, until the volumes of that share are unmounted.
// The caller must already hold the per-share lock.
func (mounter *winMounter) ensureShareMappedLocked(remotePath, shareRoot, username, password string, pathValidFn func(string) (bool, error)) error {
	err := mounter.ensureSMBGlobalMappingLocked(shareRoot, username, password, pathValidFn)
	if err == nil || getRemotePathLockKey(remotePath) == getRemotePathLockKey(shareRoot) {
		return err
	}
	status, statusErr := mounter.smbAPI.GetSmbGlobalMappingStatus(remotePath)
	if statusErr != nil || status == smb.SMBGlobalMappingStatusNotFound {
		return err
	}
	klog.Warningf("could not map share root %s: %v, using the existing SMB global mapping of %s", shareRoot, err, remotePath)
	return mounter.ensureSMBGlobalMappingLocked(remotePath, username, password, pathValidFn)
}

// ensureSMBGlobalMappingLocked reconciles the hostprocess SMB global mapping
// state for one remote path. The caller must already hold the per-share
// lock through both mapping reconciliation and local symlink publication.
func (mounter *winMounter) ensureSMBGlobalMappingLocked(remotePath, username, password string, pathValidFn func(string) (bool, error)) error {
	mappingStatus, err := mounter.smbAPI.GetSmbGlobalMappingStatus(remotePath)
	if err != nil {
		klog.Errorf("GetSmbGlobalMappingStatus(%s) failed with %v", remotePath, err)
		mappingStatus = smb.SMBGlobalMappingStatusNotFound
	}

	switch mappingStatus {
	case smb.SMBGlobalMappingStatusDisconnected:
		klog.Warningf("RemotePath %s has a disconnected SMB global mapping, removing stale mapping before remount", remotePath)
		if err := mounter.smbAPI.RemoveSmbGlobalMapping(remotePath); err != nil {
			klog.Errorf("RemoveSmbGlobalMapping(%s) failed with %v", remotePath, err)
			return err
		}
	case smb.SMBGlobalMappingStatusOK:
		valid, err := pathValidFn(remotePath)
		if err != nil {
			klog.Warningf("PathValid(%s) failed with %v, ignore error", remotePath, err)
		}

		if valid {
			return nil
		}
		klog.Warningf("RemotePath %s is not valid, removing now", remotePath)
		if err := mounter.smbAPI.RemoveSmbGlobalMapping(remotePath); err != nil {
			klog.Errorf("RemoveSmbGlobalMapping(%s) failed with %v", remotePath, err)
			return err
		}
	}

	klog.V(2).Infof("Remote %s not mapped. Mapping now!", remotePath)
	if err := mounter.smbAPI.NewSmbGlobalMapping(remotePath, username, password); err != nil {
		klog.Errorf("NewSmbGlobalMapping(%s) failed with %v", remotePath, err)
		return err
	}
	return nil
}

// Mount just creates a soft link at target pointing to source.
func (mounter *winMounter) Mount(source, target, fstype string, options []string) error {
	return os.Symlink(normalizeWindowsPath(source), normalizeWindowsPath(target))
}

// Rmdir - delete the given directory
func (mounter *winMounter) Rmdir(path string) error {
	return filesystem.Rmdir(normalizeWindowsPath(path), true)
}

// Unmount - Removes the directory - equivalent to unmount on Linux.
func (mounter *winMounter) Unmount(target string) error {
	target = normalizeWindowsPath(target)
	remotePath, err := smb.GetRemoteServerFromTarget(target)
	if err != nil {
		klog.Errorf("GetRemoteServerFromTarget(%s) failed with %v", target, err)
		return mounter.Rmdir(target)
	}

	klog.V(2).Infof("Unmount: remote path: %s local path: %s", remotePath, target)
	shareRoot, err := smb.GetShareRoot(remotePath)
	if err != nil {
		klog.Errorf("GetShareRoot(%s) failed with %v", remotePath, err)
		return mounter.Rmdir(target)
	}

	remotePathLockKey := getRemotePathLockKey(shareRoot)
	mounter.remotePathLocks.LockKey(remotePathLockKey)
	defer func() {
		_ = mounter.remotePathLocks.UnlockKey(remotePathLockKey)
	}()

	// If in doubt, keep the mappings: removing one in use breaks the other pods of the node.
	if inUse, err := getOtherRemotePaths(target); err != nil {
		klog.Errorf("getOtherRemotePaths(%s) failed with %v, keep SMB global mappings of %s", target, err, shareRoot)
	} else {
		mounter.removeUnusedSMBGlobalMappingsLocked(remotePath, shareRoot, inUse)
	}
	return mounter.Rmdir(target)
}

// getOtherRemotePaths returns the remote paths mounted on the node, leaving out the one of target.
func getOtherRemotePaths(target string) ([]string, error) {
	kubeletDir, err := getKubeletDir(target)
	if err != nil {
		return nil, err
	}
	links, err := listVolumeLinks(kubeletDir)
	if err != nil {
		return nil, err
	}
	return smb.GetRemotePathsFromLinks(links, target)
}

// getKubeletDir returns the kubelet root directory, which is configurable, from a staging path, or from the
// publish path of an inline volume:
//
//	<kubelet>\plugins\kubernetes.io\csi\<driver>\<volume>\globalmount
//	<kubelet>\pods\<pod>\volumes\kubernetes.io~csi\<volume>\mount
func getKubeletDir(target string) (string, error) {
	const levels = 6
	dir := filepath.Clean(target)
	names := make([]string, levels)
	for i := levels - 1; i >= 0; i-- {
		names[i] = strings.ToLower(filepath.Base(dir))
		dir = filepath.Dir(dir)
	}
	isStaging := names[0] == "plugins" && names[1] == "kubernetes.io" && names[2] == "csi" && names[5] == "globalmount"
	isPublish := names[0] == "pods" && names[2] == "volumes" && names[3] == "kubernetes.io~csi" && names[5] == "mount"
	if !isStaging && !isPublish {
		return "", fmt.Errorf("%s is not a CSI staging or publish path", target)
	}
	return dir, nil
}

// listVolumeLinks returns the paths where a CSI driver may have created a symlink to a remote path: the
// staging path of persistent volumes and the publish path of inline volumes, which are not staged.
// All drivers are included since SMB global mappings are shared by the whole node.
// filepath.Glob is not used because it ignores the directories that cannot be read.
func listVolumeLinks(kubeletDir string) ([]string, error) {
	var links []string
	drivers, err := listSubDirs(filepath.Join(kubeletDir, "plugins", "kubernetes.io", "csi"))
	if err != nil {
		return nil, err
	}
	for _, driver := range drivers {
		volumes, err := listSubDirs(driver)
		if err != nil {
			return nil, err
		}
		for _, volume := range volumes {
			links = append(links, filepath.Join(volume, "globalmount"))
		}
	}

	pods, err := listSubDirs(filepath.Join(kubeletDir, "pods"))
	if err != nil {
		return nil, err
	}
	for _, pod := range pods {
		volumes, err := listSubDirs(filepath.Join(pod, "volumes", "kubernetes.io~csi"))
		if err != nil {
			return nil, err
		}
		for _, volume := range volumes {
			links = append(links, filepath.Join(volume, "mount"))
		}
	}
	return links, nil
}

// listSubDirs returns the paths of the directories in dir, or none if dir does not exist.
func listSubDirs(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var subDirs []string
	for _, entry := range entries {
		if entry.IsDir() {
			subDirs = append(subDirs, filepath.Join(dir, entry.Name()))
		}
	}
	return subDirs, nil
}

// removeUnusedSMBGlobalMappingsLocked removes the SMB global mappings of a remote path being unmounted
// that are not needed by the remote paths still in use. The mapping of the share root is used by all
// the folders of the share. The caller must already hold the per-share lock.
func (mounter *winMounter) removeUnusedSMBGlobalMappingsLocked(remotePath, shareRoot string, inUse []string) {
	remotePathKey, shareRootKey := getRemotePathLockKey(remotePath), getRemotePathLockKey(shareRoot)
	remotePathInUse, shareInUse := false, false
	for _, other := range inUse {
		if getRemotePathLockKey(other) == remotePathKey {
			remotePathInUse = true
		}
		if otherRoot, err := smb.GetShareRoot(other); err == nil && getRemotePathLockKey(otherRoot) == shareRootKey {
			shareInUse = true
		}
	}

	// Previous driver versions created one mapping per folder, clean it up if there is one.
	if remotePathKey != shareRootKey && !remotePathInUse {
		if status, err := mounter.smbAPI.GetSmbGlobalMappingStatus(remotePath); err != nil {
			klog.Warningf("GetSmbGlobalMappingStatus(%s) failed with %v", remotePath, err)
		} else if status != smb.SMBGlobalMappingStatusNotFound {
			if err := mounter.smbAPI.RemoveSmbGlobalMapping(remotePath); err != nil {
				klog.Errorf("RemoveSmbGlobalMapping(%s) failed with %v", remotePath, err)
			}
		}
	}

	if shareInUse {
		klog.V(2).Infof("keep SMB global mapping as there are other SMB mounts on the same share %s", shareRoot)
		return
	}
	if err := mounter.smbAPI.RemoveSmbGlobalMapping(shareRoot); err != nil {
		klog.Errorf("RemoveSmbGlobalMapping(%s) failed with %v", shareRoot, err)
	}
}

func (mounter *winMounter) List() ([]mount.MountPoint, error) {
	return []mount.MountPoint{}, fmt.Errorf("List not implemented for CSIProxyMounter")
}

func (mounter *winMounter) IsMountPoint(file string) (bool, error) {
	isNotMnt, err := mounter.IsLikelyNotMountPoint(file)
	if err != nil {
		return false, err
	}
	return !isNotMnt, nil
}

func (mounter *winMounter) IsMountPointMatch(mp mount.MountPoint, dir string) bool {
	return mp.Path == dir
}

// IsLikelyMountPoint - If the directory does not exists, the function will return os.ErrNotExist error.
// If the path exists, will check if its a link, if its a link then existence of target path is checked.
func (mounter *winMounter) IsLikelyNotMountPoint(path string) (bool, error) {
	isExists, err := mounter.ExistsPath(path)
	if err != nil {
		return false, err
	}
	if !isExists {
		return true, os.ErrNotExist
	}

	response, err := filesystem.IsMountPoint(normalizeWindowsPath(path))
	if err != nil {
		return false, err
	}
	return !response, nil
}

// MakeDir - Creates a directory.
// Currently the make dir is only used from the staging code path, hence we call it
// with Plugin context..
func (mounter *winMounter) MakeDir(path string) error {
	return os.MkdirAll(normalizeWindowsPath(path), 0755)
}

// ExistsPath - Checks if a path exists. Unlike util ExistsPath, this call does not perform follow link.
func (mounter *winMounter) ExistsPath(path string) (bool, error) {
	return filesystem.PathExists(normalizeWindowsPath(path))
}

func (mounter *winMounter) MountSensitive(source string, target string, fstype string, options []string, sensitiveOptions []string) error {
	return fmt.Errorf("MountSensitive not implemented for winMounter")
}

func (mounter *winMounter) MountSensitiveWithoutSystemd(source string, target string, fstype string, options []string, sensitiveOptions []string) error {
	return fmt.Errorf("MountSensitiveWithoutSystemd not implemented for winMounter")
}

func (mounter *winMounter) MountSensitiveWithoutSystemdWithMountFlags(source string, target string, fstype string, options []string, sensitiveOptions []string, mountFlags []string) error {
	return mounter.MountSensitive(source, target, fstype, options, sensitiveOptions /* sensitiveOptions */)
}

func (mounter *winMounter) GetMountRefs(pathname string) ([]string, error) {
	return []string{}, fmt.Errorf("GetMountRefs not implemented for winMounter")
}

func (mounter *winMounter) EvalHostSymlinks(pathname string) (string, error) {
	return "", fmt.Errorf("EvalHostSymlinks not implemented for winMounter")
}

func (mounter *winMounter) GetFSGroup(pathname string) (int64, error) {
	return -1, fmt.Errorf("GetFSGroup not implemented for winMounter")
}

func (mounter *winMounter) GetSELinuxSupport(pathname string) (bool, error) {
	return false, fmt.Errorf("GetSELinuxSupport not implemented for winMounter")
}

func (mounter *winMounter) GetMode(pathname string) (os.FileMode, error) {
	return 0, fmt.Errorf("GetMode not implemented for winMounter")
}

// GetAPIVersions returns the versions of the client APIs this mounter is using.
func (mounter *winMounter) GetAPIVersions() string {
	return ""
}

func (mounter *winMounter) CanSafelySkipMountPointCheck() bool {
	return false
}
