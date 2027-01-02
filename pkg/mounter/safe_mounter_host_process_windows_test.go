//go:build windows
// +build windows

/*
Copyright 2025 The Kubernetes Authors.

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
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"k8s.io/utils/keymutex"

	"sigs.k8s.io/azurefile-csi-driver/pkg/os/smb"
)

func TestGetRemotePathLockKey(t *testing.T) {
	tests := []struct {
		name       string
		remotePath string
		want       string
	}{
		{name: "canonical unc path", remotePath: `\\server\share`, want: `\\server\share`},
		{name: "single trailing slash is normalized", remotePath: `\\server\share\`, want: `\\server\share`},
		{name: "multiple trailing slashes are normalized", remotePath: `\\server\share\\`, want: `\\server\share`},
		{name: "path is lowercased", remotePath: `\\Server\Share\`, want: `\\server\share`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := getRemotePathLockKey(tt.remotePath); got != tt.want {
				t.Fatalf("getRemotePathLockKey(%q) = %q, want %q", tt.remotePath, got, tt.want)
			}
		})
	}
}

type fakeSMBAPI struct {
	status          smb.SMBGlobalMappingStatus
	statusErr       error
	removeErr       error
	calls           []string
	newMappingPaths []string
}

func (f *fakeSMBAPI) GetSmbGlobalMappingStatus(remotePath string) (smb.SMBGlobalMappingStatus, error) {
	f.calls = append(f.calls, "status:"+remotePath)
	return f.status, f.statusErr
}

func (f *fakeSMBAPI) NewSmbGlobalMapping(remotePath, username, password string) error {
	f.calls = append(f.calls, "new:"+remotePath)
	f.newMappingPaths = append(f.newMappingPaths, remotePath)
	return nil
}

func (f *fakeSMBAPI) RemoveSmbGlobalMapping(remotePath string) error {
	f.calls = append(f.calls, "remove:"+remotePath)
	return f.removeErr
}

func TestEnsureSMBGlobalMapping_RecreatesDisconnectedMapping(t *testing.T) {
	api := &fakeSMBAPI{status: smb.SMBGlobalMappingStatusDisconnected}
	mounter := &winMounter{smbAPI: api, remotePathLocks: keymutex.NewHashed(0)}
	pathValidCalled := false

	err := mounter.ensureSMBGlobalMappingLocked(`\\server\share`, "user", "pass", func(string) (bool, error) {
		pathValidCalled = true
		return true, nil
	})
	if err != nil {
		t.Fatalf("ensureSMBGlobalMapping returned error: %v", err)
	}
	if pathValidCalled {
		t.Fatal("pathValidFn should not be called for disconnected mappings")
	}
	wantCalls := []string{`status:\\server\share`, `remove:\\server\share`, `new:\\server\share`}
	if !reflect.DeepEqual(api.calls, wantCalls) {
		t.Fatalf("calls = %v, want %v", api.calls, wantCalls)
	}
}

func TestEnsureSMBGlobalMapping_DisconnectedRemoveFailureStopsRecreate(t *testing.T) {
	removeErr := errors.New("remove failed")
	api := &fakeSMBAPI{status: smb.SMBGlobalMappingStatusDisconnected, removeErr: removeErr}
	mounter := &winMounter{smbAPI: api, remotePathLocks: keymutex.NewHashed(0)}

	err := mounter.ensureSMBGlobalMappingLocked(`\\server\share`, "user", "pass", func(string) (bool, error) {
		return true, nil
	})
	if !errors.Is(err, removeErr) {
		t.Fatalf("ensureSMBGlobalMapping error = %v, want %v", err, removeErr)
	}
	wantCalls := []string{`status:\\server\share`, `remove:\\server\share`}
	if !reflect.DeepEqual(api.calls, wantCalls) {
		t.Fatalf("calls = %v, want %v", api.calls, wantCalls)
	}
}

func TestEnsureSMBGlobalMapping_OtherStatusFallsBackToRemap(t *testing.T) {
	api := &fakeSMBAPI{status: smb.SMBGlobalMappingStatusOther}
	mounter := &winMounter{smbAPI: api, remotePathLocks: keymutex.NewHashed(0)}
	pathValidCalled := false

	err := mounter.ensureSMBGlobalMappingLocked(`\\server\share`, "user", "pass", func(string) (bool, error) {
		pathValidCalled = true
		return true, nil
	})
	if err != nil {
		t.Fatalf("ensureSMBGlobalMapping returned error: %v", err)
	}
	if pathValidCalled {
		t.Fatal("pathValidFn should not be called for non-OK SMB mapping states")
	}
	wantCalls := []string{`status:\\server\share`, `new:\\server\share`}
	if !reflect.DeepEqual(api.calls, wantCalls) {
		t.Fatalf("calls = %v, want %v", api.calls, wantCalls)
	}
}

func TestEnsureSMBGlobalMapping_ReusesOKMapping(t *testing.T) {
	api := &fakeSMBAPI{status: smb.SMBGlobalMappingStatusOK}
	mounter := &winMounter{smbAPI: api, remotePathLocks: keymutex.NewHashed(0)}

	err := mounter.ensureSMBGlobalMappingLocked(`\\server\share`, "user", "password", func(string) (bool, error) {
		return true, nil
	})
	if err != nil {
		t.Fatalf("ensureSMBGlobalMappingLocked returned error: %v", err)
	}
	if want := []string{`status:\\server\share`}; !reflect.DeepEqual(api.calls, want) {
		t.Fatalf("calls = %v, want %v", api.calls, want)
	}
}

// TestIsPathValid_ShareRoot checks that the root of a share is reported as valid. Otherwise, a mapping
// that works would be removed and created again on each mount.
func TestIsPathValid_ShareRoot(t *testing.T) {
	shareRoot := `\\localhost\` + strings.TrimSuffix(os.Getenv("SystemDrive"), ":") + `$`
	if _, err := os.ReadDir(shareRoot); err != nil {
		t.Skipf("administrative share is not available: %v", err)
	}
	if valid, err := isPathValid(shareRoot); err != nil || !valid {
		t.Fatalf("isPathValid(%s) = %v, %v, want true and no error", shareRoot, valid, err)
	}
}

// mappingsSMBAPI keeps the status of each mapping, and rejects new ones if newErr is set.
type mappingsSMBAPI struct {
	mappings map[string]smb.SMBGlobalMappingStatus
	newErr   map[string]error
}

func (f *mappingsSMBAPI) GetSmbGlobalMappingStatus(remotePath string) (smb.SMBGlobalMappingStatus, error) {
	if status, found := f.mappings[remotePath]; found {
		return status, nil
	}
	return smb.SMBGlobalMappingStatusNotFound, nil
}

func (f *mappingsSMBAPI) NewSmbGlobalMapping(remotePath, _, _ string) error {
	if err := f.newErr[remotePath]; err != nil {
		return err
	}
	f.mappings[remotePath] = smb.SMBGlobalMappingStatusOK
	return nil
}

func (f *mappingsSMBAPI) RemoveSmbGlobalMapping(remotePath string) error {
	delete(f.mappings, remotePath)
	return nil
}

func TestEnsureShareMapped(t *testing.T) {
	const root, folderA, folderB = `\\server\share`, `\\server\share\a`, `\\server\share\b`
	const ok, disconnected = smb.SMBGlobalMappingStatusOK, smb.SMBGlobalMappingStatusDisconnected
	type mappings = map[string]smb.SMBGlobalMappingStatus
	errRejected := errors.New("system error 1219")

	tests := []struct {
		name         string
		remotePath   string
		mappings     mappings
		rootRejected bool
		want         mappings
		wantErr      bool
	}{
		{name: "nothing mapped", remotePath: folderA, mappings: mappings{}, want: mappings{root: ok}},
		{name: "share root already mapped", remotePath: folderB, mappings: mappings{root: ok}, want: mappings{root: ok}},
		{name: "share root is preferred over the mapping of the folder", remotePath: folderA, mappings: mappings{folderA: ok}, want: mappings{folderA: ok, root: ok}},
		{name: "share root rejected, folder mapped by a previous version", remotePath: folderA, mappings: mappings{folderA: ok}, rootRejected: true, want: mappings{folderA: ok}},
		{name: "share root rejected, folder mapping disconnected", remotePath: folderA, mappings: mappings{folderA: disconnected}, rootRejected: true, want: mappings{folderA: ok}},
		{name: "share root rejected, only another folder mapped", remotePath: folderB, mappings: mappings{folderA: ok}, rootRejected: true, want: mappings{folderA: ok}, wantErr: true},
		{name: "share root rejected, mounting the share root", remotePath: root, mappings: mappings{folderA: ok}, rootRejected: true, want: mappings{folderA: ok}, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			api := &mappingsSMBAPI{mappings: tt.mappings}
			if tt.rootRejected {
				api.newErr = map[string]error{root: errRejected}
			}
			mounter := &winMounter{smbAPI: api, remotePathLocks: keymutex.NewHashed(0)}
			err := mounter.ensureShareMappedLocked(tt.remotePath, root, "user", "password", func(string) (bool, error) {
				return true, nil
			})
			if tt.wantErr != errors.Is(err, errRejected) || (err != nil && !tt.wantErr) {
				t.Fatalf("ensureShareMappedLocked() error = %v, wantErr %v", err, tt.wantErr)
			}
			if !reflect.DeepEqual(api.mappings, tt.want) {
				t.Fatalf("mappings = %v, want %v", api.mappings, tt.want)
			}
		})
	}
}

func TestCheckSubFolder(t *testing.T) {
	root := t.TempDir()
	folder, file := filepath.Join(root, "folder"), filepath.Join(root, "file")
	if err := os.Mkdir(folder, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name       string
		remotePath string
		wantErr    bool
	}{
		{name: "existing folder", remotePath: folder},
		{name: "missing folder", remotePath: filepath.Join(root, "missing"), wantErr: true},
		{name: "existing file", remotePath: file, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := checkSubFolder(tt.remotePath, root); (err != nil) != tt.wantErr {
				t.Fatalf("checkSubFolder(%s) error = %v, wantErr %v", tt.remotePath, err, tt.wantErr)
			}
		})
	}

	// the share root itself is checked when it is mapped
	if err := checkSubFolder(`\\server\share\`, `\\server\share`); err != nil {
		t.Fatalf("checkSubFolder of the share root returned error: %v", err)
	}
}

func TestRemoveUnusedSMBGlobalMappings(t *testing.T) {
	const root, folderA, folderB = `\\server\share`, `\\server\share\a`, `\\server\share\b`
	const none, ok = smb.SMBGlobalMappingStatusNotFound, smb.SMBGlobalMappingStatusOK
	tests := []struct {
		name         string
		remotePath   string
		inUse        []string
		folderStatus smb.SMBGlobalMappingStatus
		wantRemoved  []string
	}{
		{name: "last folder of the share", remotePath: folderA, folderStatus: none, wantRemoved: []string{root}},
		{name: "last mount of the share root", remotePath: root, folderStatus: ok, wantRemoved: []string{root}},
		{name: "another folder in use", remotePath: folderA, inUse: []string{folderB}, folderStatus: none},
		{name: "another folder in use, different case", remotePath: folderA, inUse: []string{`\\SERVER\Share\b`}, folderStatus: none},
		{name: "share root in use", remotePath: folderA, inUse: []string{root}, folderStatus: none},
		{name: "unmount the share root with a folder in use", remotePath: root, inUse: []string{folderA}, folderStatus: ok},
		{name: "other shares in use", remotePath: folderA, inUse: []string{`\\server\share2\a`, `\\server2\share\a`}, folderStatus: none, wantRemoved: []string{root}},
		{name: "local paths are ignored", remotePath: folderA, inUse: []string{`c:\var\lib\kubelet`}, folderStatus: none, wantRemoved: []string{root}},
		{name: "folder mapping of a previous version", remotePath: folderA, folderStatus: ok, wantRemoved: []string{folderA, root}},
		{name: "folder mapping of a previous version, another folder in use", remotePath: folderA, inUse: []string{folderB}, folderStatus: ok, wantRemoved: []string{folderA}},
		{name: "folder mapping of a previous version, still in use", remotePath: folderA, inUse: []string{folderA}, folderStatus: ok},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			api := &fakeSMBAPI{status: tt.folderStatus}
			mounter := &winMounter{smbAPI: api, remotePathLocks: keymutex.NewHashed(0)}
			mounter.removeUnusedSMBGlobalMappingsLocked(tt.remotePath, root, tt.inUse)

			var removed []string
			for _, call := range api.calls {
				if path, found := strings.CutPrefix(call, "remove:"); found {
					removed = append(removed, path)
				}
			}
			if !reflect.DeepEqual(removed, tt.wantRemoved) {
				t.Fatalf("removed mappings = %v, want %v", removed, tt.wantRemoved)
			}
		})
	}
}

func TestGetKubeletDir(t *testing.T) {
	tests := []struct {
		name    string
		target  string
		want    string
		wantErr bool
	}{
		{name: "staging path", target: `C:\var\lib\kubelet\plugins\kubernetes.io\csi\file.csi.azure.com\1\globalmount`, want: `C:\var\lib\kubelet`},
		{name: "publish path", target: `C:\var\lib\kubelet\pods\1\volumes\kubernetes.io~csi\pv\mount`, want: `C:\var\lib\kubelet`},
		{name: "other kubelet directory", target: `D:\k\plugins\kubernetes.io\csi\file.csi.azure.com\1\globalmount`, want: `D:\k`},
		{name: "other driver name", target: `C:\var\lib\kubelet\plugins\kubernetes.io\csi\other.driver\1\globalmount`, want: `C:\var\lib\kubelet`},
		{name: "other path", target: `C:\some\other\directory\not\used\by\kubelet`, wantErr: true},
		{name: "short path", target: `C:\globalmount`, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := getKubeletDir(tt.target)
			if (err != nil) != tt.wantErr || got != tt.want {
				t.Fatalf("getKubeletDir(%s) = %q, %v, want %q, wantErr %v", tt.target, got, err, tt.want, tt.wantErr)
			}
		})
	}
}

func TestListVolumeLinks(t *testing.T) {
	kubeletDir := t.TempDir()
	links, err := listVolumeLinks(kubeletDir)
	if err != nil || len(links) != 0 {
		t.Fatalf("listVolumeLinks() of an empty directory = %v, %v, want no links and no error", links, err)
	}

	want := []string{
		filepath.Join(kubeletDir, "plugins", "kubernetes.io", "csi", "file.csi.azure.com", "1", "globalmount"),
		filepath.Join(kubeletDir, "plugins", "kubernetes.io", "csi", "other.driver", "2", "globalmount"),
		filepath.Join(kubeletDir, "pods", "1", "volumes", "kubernetes.io~csi", "inline", "mount"),
	}
	for _, link := range want {
		if err := os.MkdirAll(filepath.Dir(link), 0755); err != nil {
			t.Fatal(err)
		}
	}
	// a pod without CSI volumes
	if err := os.MkdirAll(filepath.Join(kubeletDir, "pods", "2", "volumes"), 0755); err != nil {
		t.Fatal(err)
	}
	links, err = listVolumeLinks(kubeletDir)
	if err != nil {
		t.Fatalf("listVolumeLinks() returned error: %v", err)
	}
	if !reflect.DeepEqual(links, want) {
		t.Fatalf("listVolumeLinks() = %v, want %v", links, want)
	}

	// a directory that cannot be listed must not be handled as an empty one
	unreadable := filepath.Join(kubeletDir, "pods", "1", "volumes", "kubernetes.io~csi")
	const everyone = "*S-1-1-0"
	if out, err := exec.Command("icacls", unreadable, "/deny", everyone+":(RD)").CombinedOutput(); err != nil {
		t.Fatalf("icacls failed: %v, output: %s", err, out)
	}
	defer func() {
		if out, err := exec.Command("icacls", unreadable, "/remove:d", everyone).CombinedOutput(); err != nil {
			t.Errorf("icacls failed: %v, output: %s", err, out)
		}
	}()
	if links, err := listVolumeLinks(kubeletDir); err == nil {
		t.Fatalf("listVolumeLinks() = %v, want an error", links)
	}
}

func TestGetOtherRemotePaths(t *testing.T) {
	dir := t.TempDir()
	staging := filepath.Join(dir, "plugins", "kubernetes.io", "csi", "file.csi.azure.com")
	target := filepath.Join(staging, "1", "globalmount")
	for _, link := range []struct{ path, remotePath string }{
		{target, `\\server\share\a`},
		{filepath.Join(staging, "2", "globalmount"), `\\server\share\b`},
		{filepath.Join(dir, "pods", "1", "volumes", "kubernetes.io~csi", "inline", "mount"), `\\server\share`},
	} {
		if err := os.MkdirAll(filepath.Dir(link.path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(link.remotePath, link.path); err != nil {
			t.Skipf("cannot create symlinks: %v", err)
		}
	}

	got, err := getOtherRemotePaths(target)
	if err != nil {
		t.Fatalf("getOtherRemotePaths returned error: %v", err)
	}
	if want := []string{`\\server\share\b`, `\\server\share`}; !reflect.DeepEqual(got, want) {
		t.Fatalf("getOtherRemotePaths = %v, want %v", got, want)
	}
}
