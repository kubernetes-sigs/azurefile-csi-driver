//go:build windows
// +build windows

/*
Copyright 2023 The Kubernetes Authors.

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
	"strings"

	"k8s.io/klog/v2"
	"sigs.k8s.io/azurefile-csi-driver/pkg/util"
)

var _ SMBAPI = &powerShellSMBAPI{}

type powerShellSMBAPI struct{}

func NewPowerShellSMBAPI() *powerShellSMBAPI {
	return &powerShellSMBAPI{}
}

type SMBAPI interface {
	GetSmbGlobalMappingStatus(remotePath string) (SMBGlobalMappingStatus, error)
	NewSmbGlobalMapping(remotePath, username, password string) error
	RemoveSmbGlobalMapping(remotePath string) error
}

type SMBGlobalMappingStatus string

const (
	SMBGlobalMappingStatusNotFound     SMBGlobalMappingStatus = "NotFound"
	SMBGlobalMappingStatusOK           SMBGlobalMappingStatus = "OK"
	SMBGlobalMappingStatusDisconnected SMBGlobalMappingStatus = "Disconnected"
	SMBGlobalMappingStatusOther        SMBGlobalMappingStatus = "Other"
)

func parseSMBGlobalMappingStatus(out string) SMBGlobalMappingStatus {
	switch strings.ToLower(strings.TrimSpace(out)) {
	case "":
		return SMBGlobalMappingStatusNotFound
	case strings.ToLower(string(SMBGlobalMappingStatusOK)):
		return SMBGlobalMappingStatusOK
	case strings.ToLower(string(SMBGlobalMappingStatusDisconnected)):
		return SMBGlobalMappingStatusDisconnected
	case strings.ToLower(string(SMBGlobalMappingStatusNotFound)):
		return SMBGlobalMappingStatusNotFound
	default:
		return SMBGlobalMappingStatusOther
	}
}

func (*powerShellSMBAPI) GetSmbGlobalMappingStatus(remotePath string) (SMBGlobalMappingStatus, error) {
	cmdLine := `$mapping = Get-SmbGlobalMapping -ErrorAction Stop | Where-Object { $_.RemotePath -eq $Env:smbremotepath } | Select-Object -First 1; if ($null -eq $mapping) { 'NotFound' } else { $mapping.Status }`
	cmdEnv := fmt.Sprintf("smbremotepath=%s", remotePath)
	out, err := util.RunPowershellCmd(cmdLine, cmdEnv)
	if err != nil {
		return SMBGlobalMappingStatusNotFound, fmt.Errorf("error checking smb mapping. cmd %s, output: %s, err: %v", remotePath, string(out), err)
	}
	return parseSMBGlobalMappingStatus(string(out)), nil
}

func (*powerShellSMBAPI) NewSmbGlobalMapping(remotePath, username, password string) error {
	// use PowerShell Environment Variables to store user input string to prevent command line injection
	// https://docs.microsoft.com/en-us/powershell/module/microsoft.powershell.core/about/about_environment_variables?view=powershell-5.1
	cmdLine := fmt.Sprintf(`$PWord = ConvertTo-SecureString -String $Env:smbpassword -AsPlainText -Force` +
		`;$Credential = New-Object -TypeName System.Management.Automation.PSCredential -ArgumentList $Env:smbuser, $PWord` +
		`;New-SmbGlobalMapping -RemotePath $Env:smbremotepath -Credential $Credential -RequirePrivacy $true`)

	klog.V(2).Infof("begin to run NewSmbGlobalMapping with %s, %s", remotePath, username)
	if output, err := util.RunPowershellCmd(cmdLine, fmt.Sprintf("smbuser=%s", username),
		fmt.Sprintf("smbpassword=%s", password),
		fmt.Sprintf("smbremotepath=%s", remotePath)); err != nil {
		return fmt.Errorf("NewSmbGlobalMapping failed. output: %q, err: %v", string(output), err)
	}
	return nil
}

func (*powerShellSMBAPI) RemoveSmbGlobalMapping(remotePath string) error {
	remotePath = strings.TrimSuffix(remotePath, `\`)
	cmd := `Remove-SmbGlobalMapping -RemotePath $Env:smbremotepath -Force`
	klog.V(2).Infof("begin to run RemoveSmbGlobalMapping with %s", remotePath)
	if output, err := util.RunPowershellCmd(cmd, fmt.Sprintf("smbremotepath=%s", remotePath)); err != nil {
		return fmt.Errorf("UnmountSmbShare failed. output: %q, err: %v", string(output), err)
	}
	return nil
}

// GetRemoteServerFromTarget- gets the remote server path given a mount point, the function is recursive until it find the remote server or errors out
func GetRemoteServerFromTarget(mount string) (string, error) {
	target, err := os.Readlink(mount)
	klog.V(2).Infof("read link for mount %s, target: %s", mount, target)
	if err != nil || len(target) == 0 {
		return "", fmt.Errorf("error reading link for mount %s. target %s err: %v", mount, target, err)
	}
	return strings.TrimSpace(target), nil
}

// GetShareRoot returns the share root (\\server\share) of an SMB remote path, e.g.
//
//	\\server\share\folder  =>  \\server\share
//	\\server\share         =>  \\server\share
//
// It returns an error if the path is not a UNC path with both a server and a share.
func GetShareRoot(remotePath string) (string, error) {
	path := strings.ReplaceAll(remotePath, "/", `\`)
	if !strings.HasPrefix(path, `\\`) {
		return "", fmt.Errorf("remote path (%s) is not a UNC path", remotePath)
	}
	parts := strings.FieldsFunc(path, func(r rune) bool { return r == '\\' })
	// "?" and "." are the prefixes of local device paths, not server names
	if len(parts) < 2 || parts[0] == "?" || parts[0] == "." {
		return "", fmt.Errorf("remote path (%s) is invalid", remotePath)
	}
	return `\\` + parts[0] + `\` + parts[1], nil
}

// GetRemotePathsFromLinks returns the targets of the given symlinks, leaving out the one of the excluded
// link. Paths that do not exist or are not symlinks are ignored.
func GetRemotePathsFromLinks(links []string, excludedLink string) ([]string, error) {
	var remotePaths []string
	for _, link := range links {
		if strings.EqualFold(filepath.Clean(link), filepath.Clean(excludedLink)) {
			continue
		}
		fileInfo, err := os.Lstat(link)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return nil, err
		}
		if fileInfo.Mode()&os.ModeSymlink == 0 {
			continue
		}
		remotePath, err := os.Readlink(link)
		if err != nil {
			// it may have been unmounted in the meantime
			if os.IsNotExist(err) {
				continue
			}
			return nil, err
		}
		remotePaths = append(remotePaths, remotePath)
	}
	return remotePaths, nil
}
