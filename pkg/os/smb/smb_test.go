//go:build windows
// +build windows

/*
Copyright 2024 The Kubernetes Authors.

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
	"reflect"
	"strings"
	"testing"

	wmi "sigs.k8s.io/azurefile-csi-driver/pkg/os/wmi"
)

func TestParseSMBGlobalMappingStatus(t *testing.T) {
	tests := []struct {
		name string
		out  string
		want SMBGlobalMappingStatus
	}{
		{name: "ok", out: "OK", want: SMBGlobalMappingStatusOK},
		{name: "ok trimmed case-insensitive", out: "  ok\r\n", want: SMBGlobalMappingStatusOK},
		{name: "disconnected", out: "Disconnected", want: SMBGlobalMappingStatusDisconnected},
		{name: "not found", out: "NotFound", want: SMBGlobalMappingStatusNotFound},
		{name: "empty means not found", out: "", want: SMBGlobalMappingStatusNotFound},
		{name: "other status", out: "Reconnecting", want: SMBGlobalMappingStatusOther},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := parseSMBGlobalMappingStatus(tt.out); got != tt.want {
				t.Fatalf("parseSMBGlobalMappingStatus(%q) = %q, want %q", tt.out, got, tt.want)
			}
		})
	}
}

func TestGetSMBGlobalMappingStatusFromWMI(t *testing.T) {
	tests := []struct {
		name   string
		status uint32
		want   SMBGlobalMappingStatus
	}{
		{name: "ok", status: wmi.SmbMappingStatusOK, want: SMBGlobalMappingStatusOK},
		{name: "disconnected", status: wmi.SmbMappingStatusDisconnected, want: SMBGlobalMappingStatusDisconnected},
		{name: "reconnecting treated as other", status: wmi.SmbMappingStatusReconnecting, want: SMBGlobalMappingStatusOther},
		{name: "network error treated as other", status: wmi.SmbMappingStatusNetworkError, want: SMBGlobalMappingStatusOther},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := getSMBGlobalMappingStatusFromWMI(tt.status); got != tt.want {
				t.Fatalf("getSMBGlobalMappingStatusFromWMI(%d) = %q, want %q", tt.status, got, tt.want)
			}
		})
	}
}

func TestGetShareRoot(t *testing.T) {
	tests := []struct {
		name       string
		remotePath string
		want       string
		wantErr    bool
	}{
		{name: "share root", remotePath: `\\server\share`, want: `\\server\share`},
		{name: "trailing slash", remotePath: `\\server\share\`, want: `\\server\share`},
		{name: "folder", remotePath: `\\server\share\folder`, want: `\\server\share`},
		{name: "nested folder", remotePath: `\\server\share\a\b`, want: `\\server\share`},
		{name: "forward slashes", remotePath: `//server/share/folder`, want: `\\server\share`},
		{name: "case is preserved", remotePath: `\\Server\Share\Folder`, want: `\\Server\Share`},
		{name: "server only", remotePath: `\\server`, wantErr: true},
		{name: "local path", remotePath: `c:\var\lib\kubelet`, wantErr: true},
		{name: "device path", remotePath: `\\?\c:\var`, wantErr: true},
		{name: "empty", remotePath: "", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := GetShareRoot(tt.remotePath)
			if (err != nil) != tt.wantErr {
				t.Fatalf("GetShareRoot(%q) error = %v, wantErr %v", tt.remotePath, err, tt.wantErr)
			}
			if got != tt.want {
				t.Fatalf("GetShareRoot(%q) = %q, want %q", tt.remotePath, got, tt.want)
			}
		})
	}
}

func TestGetRemotePathsFromLinks(t *testing.T) {
	dir := t.TempDir()
	notALink, missing := filepath.Join(dir, "dir"), filepath.Join(dir, "missing")
	if err := os.Mkdir(notALink, 0755); err != nil {
		t.Fatal(err)
	}
	got, err := GetRemotePathsFromLinks([]string{notALink, missing}, "")
	if err != nil || len(got) != 0 {
		t.Fatalf("GetRemotePathsFromLinks() = %v, %v, want no paths and no error", got, err)
	}

	excluded, other := filepath.Join(dir, "excluded"), filepath.Join(dir, "other")
	for link, remotePath := range map[string]string{excluded: `\\server\share\a`, other: `\\server\share\b`} {
		if err := os.Symlink(remotePath, link); err != nil {
			t.Skipf("cannot create symlinks: %v", err)
		}
	}
	got, err = GetRemotePathsFromLinks([]string{excluded, other, notALink, missing}, strings.ToUpper(excluded))
	if err != nil {
		t.Fatalf("GetRemotePathsFromLinks() returned error: %v", err)
	}
	if want := []string{`\\server\share\b`}; !reflect.DeepEqual(got, want) {
		t.Fatalf("GetRemotePathsFromLinks() = %v, want %v", got, want)
	}
}
