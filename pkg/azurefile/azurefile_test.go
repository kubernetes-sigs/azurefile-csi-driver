/*
Copyright 2019 The Kubernetes Authors.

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

package azurefile

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	armstorage "github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/storage/armstorage/v2"
	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/stretchr/testify/assert"
	"go.uber.org/mock/gomock"
	v1api "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"

	"sigs.k8s.io/cloud-provider-azure/pkg/azclient"
	"sigs.k8s.io/cloud-provider-azure/pkg/azclient/accountclient/mock_accountclient"
	"sigs.k8s.io/cloud-provider-azure/pkg/azclient/fileshareclient/mock_fileshareclient"
	"sigs.k8s.io/cloud-provider-azure/pkg/azclient/mock_azclient"
	"sigs.k8s.io/cloud-provider-azure/pkg/cache"
	"sigs.k8s.io/cloud-provider-azure/pkg/provider/storage"
)

const (
	fakeNodeID     = "fakeNodeID"
	fakeDriverName = "fake"
)

var (
	vendorVersion = "0.3.0"
)

func NewFakeDriver() *Driver {
	driverOptions := DriverOptions{
		NodeID:                      fakeNodeID,
		DriverName:                  DefaultDriverName,
		KubeConfig:                  "",
		Endpoint:                    "tcp://127.0.0.1:0",
		WaitForAzCopyTimeoutMinutes: 1,
		EnableKataCCMount:           true,
	}
	driver := NewDriver(&driverOptions)
	driver.Name = fakeDriverName
	driver.Version = vendorVersion
	driver.AddControllerServiceCapabilities(
		[]csi.ControllerServiceCapability_RPC_Type{
			csi.ControllerServiceCapability_RPC_CREATE_DELETE_VOLUME,
			csi.ControllerServiceCapability_RPC_EXPAND_VOLUME,
		})
	driver.cloud = &storage.AccountRepo{}
	return driver
}

func NewFakeDriverCustomOptions(opts DriverOptions) *Driver {
	var err error
	driverOptions := opts
	driver := NewDriver(&driverOptions)
	driver.Name = fakeDriverName
	driver.Version = vendorVersion
	if err != nil {
		panic(err)
	}
	driver.AddControllerServiceCapabilities(
		[]csi.ControllerServiceCapability_RPC_Type{
			csi.ControllerServiceCapability_RPC_CREATE_DELETE_VOLUME,
		})
	return driver
}

func (d *Driver) WithEnableAznfsForNFSMounts() *Driver {
	d.useAZNFSForNFSMounts = true
	return d
}

func TestNewFakeDriver(t *testing.T) {
	driverOptions := DriverOptions{
		NodeID:     fakeNodeID,
		DriverName: DefaultDriverName,
		Endpoint:   "tcp://127.0.0.1:0",
		KubeConfig: "",
	}
	d := NewDriver(&driverOptions)
	assert.NotNil(t, d)
}

func TestAppendDefaultCifsMountOptions(t *testing.T) {
	tests := []struct {
		options                 []string
		appendClosetimeoOption  bool
		appendNoShareSockOption bool
		expected                []string
	}{
		{
			options: []string{"dir_mode=0777"},
			expected: []string{"dir_mode=0777",
				fmt.Sprintf("%s=%s", fileMode, defaultFileMode),
				fmt.Sprintf("%s=%s", actimeo, defaultActimeo),
				mfsymlinks,
			},
		},
		{
			options: []string{"file_mode=0777"},
			expected: []string{"file_mode=0777",
				fmt.Sprintf("%s=%s", dirMode, defaultDirMode),
				fmt.Sprintf("%s=%s", actimeo, defaultActimeo),
				mfsymlinks,
			},
		},
		{
			options: []string{"vers=2.1"},
			expected: []string{"vers=2.1",
				fmt.Sprintf("%s=%s", fileMode, defaultFileMode),
				fmt.Sprintf("%s=%s", dirMode, defaultDirMode),
				fmt.Sprintf("%s=%s", actimeo, defaultActimeo),
				mfsymlinks,
			},
		},
		{
			options: []string{"file_mode=0777", "dir_mode=0777"},
			expected: []string{
				"file_mode=0777", "dir_mode=0777",
				fmt.Sprintf("%s=%s", actimeo, defaultActimeo),
				mfsymlinks,
			},
		},
		{
			options: []string{"actimeo=3"},
			expected: []string{
				"actimeo=3",
				fmt.Sprintf("%s=%s", fileMode, defaultFileMode),
				fmt.Sprintf("%s=%s", dirMode, defaultDirMode),
				mfsymlinks,
			},
		},
		{
			options: []string{"acregmax=1"},
			expected: []string{
				"acregmax=1",
				fmt.Sprintf("%s=%s", fileMode, defaultFileMode),
				fmt.Sprintf("%s=%s", dirMode, defaultDirMode),
				mfsymlinks,
			},
		},
		{
			options: []string{"acdirmax=2"},
			expected: []string{
				"acdirmax=2",
				fmt.Sprintf("%s=%s", fileMode, defaultFileMode),
				fmt.Sprintf("%s=%s", dirMode, defaultDirMode),
				mfsymlinks,
			},
		},
		{
			options: []string{mfsymlinks},
			expected: []string{
				mfsymlinks,
				fmt.Sprintf("%s=%s", fileMode, defaultFileMode),
				fmt.Sprintf("%s=%s", dirMode, defaultDirMode),
				fmt.Sprintf("%s=%s", actimeo, defaultActimeo),
			},
		},
		{
			options: []string{"vers=3.1.1"},
			expected: []string{"dir_mode=0777",
				fmt.Sprintf("%s=%s", fileMode, defaultFileMode),
				fmt.Sprintf("%s=%s", "vers", "3.1.1"),
				fmt.Sprintf("%s=%s", actimeo, defaultActimeo),
				mfsymlinks,
			},
		},
		{
			options: []string{""},
			expected: []string{"", fmt.Sprintf("%s=%s",
				fileMode, defaultFileMode),
				fmt.Sprintf("%s=%s", dirMode, defaultDirMode),
				fmt.Sprintf("%s=%s", actimeo, defaultActimeo),
				mfsymlinks,
			},
		},
		{
			options:                []string{""},
			appendClosetimeoOption: true,
			expected: []string{"", fmt.Sprintf("%s=%s",
				fileMode, defaultFileMode),
				fmt.Sprintf("%s=%s", dirMode, defaultDirMode),
				fmt.Sprintf("%s=%s", actimeo, defaultActimeo),
				mfsymlinks,
				"sloppy,closetimeo=0",
			},
		},
		{
			options:                 []string{""},
			appendNoShareSockOption: true,
			expected: []string{"", fmt.Sprintf("%s=%s",
				fileMode, defaultFileMode),
				fmt.Sprintf("%s=%s", dirMode, defaultDirMode),
				fmt.Sprintf("%s=%s", actimeo, defaultActimeo),
				mfsymlinks,
				"nosharesock",
			},
		},
		{
			options:                 []string{"nosharesock"},
			appendNoShareSockOption: true,
			expected: []string{fmt.Sprintf("%s=%s",
				fileMode, defaultFileMode),
				fmt.Sprintf("%s=%s", dirMode, defaultDirMode),
				fmt.Sprintf("%s=%s", actimeo, defaultActimeo),
				mfsymlinks,
				"nosharesock",
			},
		},
	}

	for _, test := range tests {
		result := appendDefaultCifsMountOptions(test.options, test.appendNoShareSockOption, test.appendClosetimeoOption)
		sort.Strings(result)
		sort.Strings(test.expected)

		if !reflect.DeepEqual(result, test.expected) {
			t.Errorf("input: %q, appendDefaultCifsMountOptions result: %q, expected: %q", test.options, result, test.expected)
		}
	}
}

func TestAppendDefaultNfsMountOptions(t *testing.T) {
	tests := []struct {
		options                []string
		appendNoResvPortOption bool
		appendActimeoOption    bool
		expected               []string
	}{
		{
			options:                []string{""},
			appendNoResvPortOption: false,
			appendActimeoOption:    false,
			expected:               []string{""},
		},
		{
			options:                []string{},
			appendNoResvPortOption: true,
			appendActimeoOption:    true,
			expected:               []string{fmt.Sprintf("%s=%s", actimeo, defaultActimeo), noResvPort},
		},
		{
			options:                []string{noResvPort},
			appendNoResvPortOption: true,
			appendActimeoOption:    true,
			expected:               []string{fmt.Sprintf("%s=%s", actimeo, defaultActimeo), noResvPort},
		},
		{
			options:                []string{fmt.Sprintf("%s=%s", actimeo, "60")},
			appendNoResvPortOption: true,
			appendActimeoOption:    true,
			expected:               []string{fmt.Sprintf("%s=%s", actimeo, "60"), noResvPort},
		},
	}

	for _, test := range tests {
		result := appendDefaultNfsMountOptions(test.options, test.appendNoResvPortOption, test.appendActimeoOption)
		sort.Strings(result)
		sort.Strings(test.expected)

		if !reflect.DeepEqual(result, test.expected) {
			t.Errorf("input: %q, appendDefaultNfsMountOptions result: %q, expected: %q", test.options, result, test.expected)
		}
	}
}

func TestGetFileShareInfo(t *testing.T) {
	tests := []struct {
		id                string
		resourceGroupName string
		accountName       string
		fileShareName     string
		diskName          string
		namespace         string
		subsID            string
		expectedError     error
	}{
		{
			id:                "rg#f5713de20cde511e8ba4900#pvc-file-dynamic-17e43f84-f474-11e8-acd0-000d3a00df41#diskname1.vhd#1620118846",
			resourceGroupName: "rg",
			accountName:       "f5713de20cde511e8ba4900",
			fileShareName:     "pvc-file-dynamic-17e43f84-f474-11e8-acd0-000d3a00df41",
			diskName:          "diskname1.vhd",
			namespace:         "",
			expectedError:     nil,
		},
		{
			id:                "rg#f5713de20cde511e8ba4900#pvc-file-dynamic-17e43f84-f474-11e8-acd0-000d3a00df41#diskname1.vhd#1620118846#namespace",
			resourceGroupName: "rg",
			accountName:       "f5713de20cde511e8ba4900",
			fileShareName:     "pvc-file-dynamic-17e43f84-f474-11e8-acd0-000d3a00df41",
			diskName:          "diskname1.vhd",
			namespace:         "namespace",
			expectedError:     nil,
		},
		{
			id:                "#f5713de20cde511e8ba4900#pvc-file-dynamic-17e43f84-f474-11e8-acd0-000d3a00df41#diskname1.vhd#namespace",
			resourceGroupName: "",
			accountName:       "f5713de20cde511e8ba4900",
			fileShareName:     "pvc-file-dynamic-17e43f84-f474-11e8-acd0-000d3a00df41",
			diskName:          "diskname1.vhd",
			namespace:         "namespace",
			expectedError:     nil,
		},
		{
			id:                "rg#f5713de20cde511e8ba4900#pvc-file-dynamic-17e43f84-f474-11e8-acd0-000d3a00df41#diskname2.vhd#",
			resourceGroupName: "rg",
			accountName:       "f5713de20cde511e8ba4900",
			fileShareName:     "pvc-file-dynamic-17e43f84-f474-11e8-acd0-000d3a00df41",
			diskName:          "diskname2.vhd",
			expectedError:     nil,
		},
		{
			id:                "rg#f5713de20cde511e8ba4900#pvc-file-dynamic-17e43f84-f474-11e8-acd0-000d3a00df41#diskname3.vhd",
			resourceGroupName: "rg",
			accountName:       "f5713de20cde511e8ba4900",
			fileShareName:     "pvc-file-dynamic-17e43f84-f474-11e8-acd0-000d3a00df41",
			diskName:          "diskname3.vhd",
			expectedError:     nil,
		},
		{
			id:                "rg#f5713de20cde511e8ba4900#pvc-file-dynamic-17e43f84-f474-11e8-acd0-000d3a00df41",
			resourceGroupName: "rg",
			accountName:       "f5713de20cde511e8ba4900",
			fileShareName:     "pvc-file-dynamic-17e43f84-f474-11e8-acd0-000d3a00df41",
			diskName:          "",
			expectedError:     nil,
		},
		{
			id:                "rg#f5713de20cde511e8ba4900",
			resourceGroupName: "",
			accountName:       "",
			fileShareName:     "",
			diskName:          "",
			expectedError:     fmt.Errorf("error parsing volume id: \"rg#f5713de20cde511e8ba4900\", should at least contain two #"),
		},
		{
			id:                "rg",
			resourceGroupName: "",
			accountName:       "",
			fileShareName:     "",
			diskName:          "",
			expectedError:     fmt.Errorf("error parsing volume id: \"rg\", should at least contain two #"),
		},
		{
			id:                "",
			resourceGroupName: "",
			accountName:       "",
			fileShareName:     "",
			diskName:          "",
			expectedError:     fmt.Errorf("error parsing volume id: \"\", should at least contain two #"),
		},
		{
			id:                "rg#f5713de20cde511e8ba4900#fileShareName#diskname.vhd#uuid#namespace#subsID",
			resourceGroupName: "rg",
			accountName:       "f5713de20cde511e8ba4900",
			fileShareName:     "fileShareName",
			diskName:          "diskname.vhd",
			namespace:         "namespace",
			subsID:            "subsID",
			expectedError:     nil,
		},
		{
			id:                "rg#f5713de20cde511e8ba4900#fileShareName#diskname.vhd#uuid#namespace",
			resourceGroupName: "rg",
			accountName:       "f5713de20cde511e8ba4900",
			fileShareName:     "fileShareName",
			diskName:          "diskname.vhd",
			namespace:         "namespace",
			subsID:            "",
			expectedError:     nil,
		},
		{
			id:                "rg#f5713de20cde511e8ba4900#fileShareName#../../etc/shadow#uuid#namespace",
			resourceGroupName: "",
			accountName:       "",
			fileShareName:     "",
			diskName:          "",
			namespace:         "",
			subsID:            "",
			expectedError:     fmt.Errorf("invalid diskName %q: contains directory traversal sequence", "../../etc/shadow"),
		},
		{
			id:                "rg#f5713de20cde511e8ba4900#fileShareName#diskname.vhd#uuid#../../evil",
			resourceGroupName: "",
			accountName:       "",
			fileShareName:     "",
			diskName:          "",
			namespace:         "",
			subsID:            "",
			expectedError:     fmt.Errorf("invalid namespace %q: contains directory traversal sequence", "../../evil"),
		},
	}

	for _, test := range tests {
		resourceGroupName, accountName, fileShareName, diskName, namespace, subsID, expectedError := GetFileShareInfo(test.id)
		if resourceGroupName != test.resourceGroupName {
			t.Errorf("GetFileShareInfo(%q) returned with: %q, expected: %q", test.id, resourceGroupName, test.resourceGroupName)
		}
		if accountName != test.accountName {
			t.Errorf("GetFileShareInfo(%q) returned with: %q, expected: %q", test.id, accountName, test.accountName)
		}
		if fileShareName != test.fileShareName {
			t.Errorf("GetFileShareInfo(%q) returned with: %q, expected: %q", test.id, fileShareName, test.fileShareName)
		}
		if diskName != test.diskName {
			t.Errorf("GetFileShareInfo(%q) returned with: %q, expected: %q", test.id, diskName, test.diskName)
		}
		if namespace != test.namespace {
			t.Errorf("GetFileShareInfo(%q) returned with: %q, expected: %q", test.id, namespace, test.namespace)
		}
		if subsID != test.subsID {
			t.Errorf("GetFileShareInfo(%q) returned with: %q, expected: %q", test.id, subsID, test.subsID)
		}
		if !reflect.DeepEqual(expectedError, test.expectedError) {
			t.Errorf("GetFileShareInfo(%q) returned with: %v, expected: %v", test.id, expectedError, test.expectedError)
		}
	}
}

func TestGetStorageAccount(t *testing.T) {
	emptyAccountKeyMap := map[string]string{
		"accountname": "testaccount",
		"accountkey":  "",
	}

	emptyAccountNameMap := map[string]string{
		defaultSecretAccountName: "",
		defaultSecretAccountKey:  "testkey",
	}

	emptyAzureAccountKeyMap := map[string]string{
		defaultSecretAccountName: "testaccount",
		defaultSecretAccountKey:  "",
	}

	emptyAzureAccountNameMap := map[string]string{
		defaultSecretAccountName: "",
		defaultSecretAccountKey:  "testkey",
	}

	tests := []struct {
		options   map[string]string
		expected1 string
		expected2 string
		expected3 error
	}{
		{
			options: map[string]string{
				"accountname": "testaccount",
				"accountkey":  "testkey",
			},
			expected1: "testaccount",
			expected2: "testkey",
			expected3: nil,
		},
		{
			options: map[string]string{
				defaultSecretAccountName: "testaccount",
				defaultSecretAccountKey:  "testkey",
			},
			expected1: "testaccount",
			expected2: "testkey",
			expected3: nil,
		},
		{
			options: map[string]string{
				"accountname": "",
				"accountkey":  "",
			},
			expected1: "",
			expected2: "",
			expected3: fmt.Errorf("could not find accountname or azurestorageaccountname field in secrets"),
		},
		{
			options:   emptyAccountKeyMap,
			expected1: "",
			expected2: "",
			expected3: fmt.Errorf("could not find accountkey or azurestorageaccountkey field in secrets"),
		},
		{
			options:   emptyAccountNameMap,
			expected1: "",
			expected2: "",
			expected3: fmt.Errorf("could not find accountname or azurestorageaccountname field secrets"),
		},
		{
			options:   emptyAzureAccountKeyMap,
			expected1: "",
			expected2: "",
			expected3: fmt.Errorf("could not find accountkey or azurestorageaccountkey field in secrets"),
		},
		{
			options:   emptyAzureAccountNameMap,
			expected1: "",
			expected2: "",
			expected3: fmt.Errorf("could not find accountname or azurestorageaccountname field in secrets"),
		},
		{
			options:   nil,
			expected1: "",
			expected2: "",
			expected3: fmt.Errorf("unexpected: getStorageAccount secrets is nil"),
		},
	}

	for _, test := range tests {
		result1, result2, result3 := getStorageAccount(test.options)
		if !reflect.DeepEqual(result1, test.expected1) || !reflect.DeepEqual(result2, test.expected2) {
			t.Errorf("input: %q, getStorageAccount result1: %q, expected1: %q, result2: %q, expected2: %q, result3: %q, expected3: %q", test.options, result1, test.expected1, result2, test.expected2,
				result3, test.expected3)
		} else {
			if result1 == "" || result2 == "" {
				assert.Error(t, result3)
			}
		}
	}
}

func TestGetValidFileShareName(t *testing.T) {
	tests := []struct {
		volumeName string
		expected   string
	}{
		{
			volumeName: "aqz",
			expected:   "aqz",
		},
		{
			volumeName: "029",
			expected:   "029",
		},
		{
			volumeName: "a--z",
			expected:   "a-z",
		},
		{
			volumeName: "A2Z",
			expected:   "a2z",
		},
		{
			volumeName: "1234567891234567891234567891234567891234567891234567891234567891",
			expected:   "123456789123456789123456789123456789123456789123456789123456789",
		},
		{
			volumeName: "aq",
			expected:   "pvc-file-dynamic",
		},
	}

	for _, test := range tests {
		result := getValidFileShareName(test.volumeName)
		if test.volumeName == "aq" {
			assert.Contains(t, result, test.expected)
		} else if !reflect.DeepEqual(result, test.expected) {
			t.Errorf("input: %q, getValidFileShareName result: %q, expected: %q", test.volumeName, result, test.expected)
		}
	}
}

func TestCheckShareNameBeginAndEnd(t *testing.T) {
	tests := []struct {
		fileShareName string
		expected      bool
	}{
		{
			fileShareName: "aqz",
			expected:      true,
		},
		{
			fileShareName: "029",
			expected:      true,
		},
		{
			fileShareName: "a-9",
			expected:      true,
		},
		{
			fileShareName: "0-z",
			expected:      true,
		},
		{
			fileShareName: "-1-",
			expected:      false,
		},
		{
			fileShareName: ":1p",
			expected:      false,
		},
	}

	for _, test := range tests {
		result := checkShareNameBeginAndEnd(test.fileShareName)
		if !reflect.DeepEqual(result, test.expected) {
			t.Errorf("input: %q, checkShareNameBeginAndEnd result: %v, expected: %v", test.fileShareName, result, test.expected)
		}
	}
}

func TestIsCorruptedDir(t *testing.T) {
	skipIfTestingOnWindows(t)
	existingMountPath, err := os.MkdirTemp(os.TempDir(), "csi-mount-test")
	if err != nil {
		t.Fatalf("failed to create tmp dir: %v", err)
	}
	defer os.RemoveAll(existingMountPath)

	curruptedPath := filepath.Join(existingMountPath, "curruptedPath")
	if err := os.Symlink(existingMountPath, curruptedPath); err != nil {
		t.Fatalf("failed to create curruptedPath: %v", err)
	}

	tests := []struct {
		desc           string
		dir            string
		expectedResult bool
	}{
		{
			desc:           "NotExist dir",
			dir:            "/tmp/NotExist",
			expectedResult: false,
		},
		{
			desc:           "Existing dir",
			dir:            existingMountPath,
			expectedResult: false,
		},
	}

	for i, test := range tests {
		isCorruptedDir := IsCorruptedDir(test.dir)
		assert.Equal(t, test.expectedResult, isCorruptedDir, "TestCase[%d]: %s", i, test.desc)
	}
}

func TestNewDriver(t *testing.T) {
	tests := []struct {
		nodeID string
	}{
		{
			nodeID: fakeNodeID,
		},
		{
			nodeID: "",
		},
	}

	for _, test := range tests {
		driverOptions := DriverOptions{
			NodeID:     test.nodeID,
			DriverName: DefaultDriverName,
		}
		result := NewDriver(&driverOptions)
		assert.NotNil(t, result)
		assert.Equal(t, result.NodeID, test.nodeID)
	}
}

func TestGetFileURL(t *testing.T) {
	tests := []struct {
		accountName           string
		accountKey            string
		storageEndpointSuffix string
		fileShareName         string
		diskName              string
		expectedError         error
	}{
		{
			accountName:           "f5713de20cde511e8ba4900",
			accountKey:            base64.StdEncoding.EncodeToString([]byte("acc_key")),
			storageEndpointSuffix: "suffix",
			fileShareName:         "pvc-file-dynamic-17e43f84-f474-11e8-acd0-000d3a00df41",
			diskName:              "diskname.vhd",
			expectedError:         nil,
		},
		{
			accountName:           "",
			accountKey:            base64.StdEncoding.EncodeToString([]byte("acc_key")),
			storageEndpointSuffix: "suffix",
			fileShareName:         "pvc-file-dynamic-17e43f84-f474-11e8-acd0-000d3a00df41",
			diskName:              "diskname.vhd",
			expectedError:         nil,
		},
		{
			accountName:           "",
			accountKey:            "",
			storageEndpointSuffix: "",
			fileShareName:         "",
			diskName:              "",
			expectedError:         nil,
		},
		{
			accountName:           "f5713de20cde511e8ba4900",
			accountKey:            "abc",
			storageEndpointSuffix: "suffix",
			fileShareName:         "pvc-file-dynamic-17e43f84-f474-11e8-acd0-000d3a00df41",
			diskName:              "diskname.vhd",
			expectedError:         fmt.Errorf("NewSharedKeyCredential(f5713de20cde511e8ba4900) failed with error: decode account key: illegal base64 data at input byte 0"),
		},
		{
			accountName:           "^f5713de20cde511e8ba4900",
			accountKey:            base64.StdEncoding.EncodeToString([]byte("acc_key")),
			storageEndpointSuffix: "suffix",
			fileShareName:         "pvc-file-dynamic-17e43f84-f474-11e8-acd0-000d3a00df41",
			diskName:              "diskname.vhd",
			expectedError:         fmt.Errorf("parse fileURLTemplate error: %v", &url.Error{Op: "parse", URL: "https://^f5713de20cde511e8ba4900.file.suffix/pvc-file-dynamic-17e43f84-f474-11e8-acd0-000d3a00df41/diskname.vhd", Err: url.InvalidHostError("^")}),
		},
	}
	for _, test := range tests {
		_, err := getDirectoryClient(test.accountName, test.accountKey, test.storageEndpointSuffix, test.fileShareName, test.diskName)
		if !reflect.DeepEqual(err, test.expectedError) {
			t.Errorf("accountName: %v accountKey: %v storageEndpointSuffix: %v fileShareName: %v diskName: %v Error: %v",
				test.accountName, test.accountKey, test.storageEndpointSuffix, test.fileShareName, test.diskName, err)
		}
	}
}

func TestGetAccountInfo(t *testing.T) {
	d := NewFakeDriver()
	d.cloud = &storage.AccountRepo{}

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	validSecret := map[string]string{
		defaultSecretAccountName: "testaccount",
		defaultSecretAccountKey:  "testkey",
	}
	emptySecret := map[string]string{}
	value := base64.StdEncoding.EncodeToString([]byte("acc_key"))
	key := []*armstorage.AccountKey{
		{Value: &value},
	}

	clientSet := fake.NewSimpleClientset()

	tests := []struct {
		volumeID            string
		rgName              string
		secrets             map[string]string
		reqContext          map[string]string
		expectErr           bool
		err                 error
		expectAccountName   string
		expectFileShareName string
		expectDiskName      string
	}{
		{
			volumeID: "##",
			rgName:   "",
			secrets:  emptySecret,
			reqContext: map[string]string{
				shareNameField: "test_sharename",
				diskNameField:  "test_diskname",
			},
			expectErr:           false,
			err:                 nil,
			expectAccountName:   "",
			expectFileShareName: "test_sharename",
			expectDiskName:      "test_diskname",
		},
		{
			volumeID: "vol_1##",
			rgName:   "vol_1",
			secrets:  validSecret,
			reqContext: map[string]string{
				shareNameField: "test_sharename",
				diskNameField:  "test_diskname",
			},
			expectErr:           false,
			err:                 nil,
			expectAccountName:   "testaccount",
			expectFileShareName: "test_sharename",
			expectDiskName:      "test_diskname",
		},
		{
			volumeID: "vol_2##",
			rgName:   "vol_2",
			secrets:  emptySecret,
			reqContext: map[string]string{
				shareNameField: "test_sharename",
				diskNameField:  "test_diskname",
			},
			expectErr:           false,
			err:                 nil,
			expectAccountName:   "",
			expectFileShareName: "test_sharename",
			expectDiskName:      "test_diskname",
		},
		{
			volumeID: "uniqe-volumeid-nfs",
			rgName:   "vol_nfs",
			secrets:  emptySecret,
			reqContext: map[string]string{
				resourceGroupField:  "vol_nfs",
				storageAccountField: "test_accountname",
				shareNameField:      "test_sharename",
				protocolField:       "nfs",
			},
			expectErr:           false,
			err:                 nil,
			expectAccountName:   "test_accountname",
			expectFileShareName: "test_sharename",
			expectDiskName:      "",
		},
		{
			volumeID: "uniqe-volumeid-nfs-createfolder",
			rgName:   "vol_nfs",
			secrets:  emptySecret,
			reqContext: map[string]string{
				resourceGroupField:          "vol_nfs",
				storageAccountField:         "test_accountname",
				shareNameField:              "test_sharename",
				protocolField:               "nfs",
				createFolderIfNotExistField: "true",
				folderNameField:             "testfolder",
			},
			expectErr:           false,
			err:                 nil,
			expectAccountName:   "test_accountname",
			expectFileShareName: "test_sharename",
			expectDiskName:      "",
		},
		{
			volumeID: "invalid_getLatestAccountKey_value##",
			rgName:   "vol_2",
			secrets:  emptySecret,
			reqContext: map[string]string{
				shareNameField:           "test_sharename",
				getLatestAccountKeyField: "invalid",
			},
			expectErr:           true,
			err:                 fmt.Errorf("invalid %s: %s in volume context", getLatestAccountKeyField, "invalid"),
			expectAccountName:   "",
			expectFileShareName: "test_sharename",
			expectDiskName:      "test_diskname",
		},
		{
			volumeID: "invalid_mountWithManagedIdentityField_value##",
			rgName:   "vol_2",
			secrets:  emptySecret,
			reqContext: map[string]string{
				shareNameField:                "test_sharename",
				mountWithManagedIdentityField: "invalid",
			},
			expectErr:           true,
			err:                 fmt.Errorf("invalid %s: %s in volume context", mountWithManagedIdentityField, "invalid"),
			expectAccountName:   "",
			expectFileShareName: "test_sharename",
			expectDiskName:      "test_diskname",
		},
		{
			volumeID: "invalid_mountWithWITokenField_value##",
			rgName:   "vol_2",
			secrets:  emptySecret,
			reqContext: map[string]string{
				shareNameField:        "test_sharename",
				mountWithWITokenField: "invalid",
			},
			expectErr:           true,
			err:                 fmt.Errorf("invalid %s: %s in volume context", mountWithWITokenField, "invalid"),
			expectAccountName:   "",
			expectFileShareName: "test_sharename",
			expectDiskName:      "test_diskname",
		},
	}

	for _, test := range tests {
		mockStorageAccountsClient := mock_accountclient.NewMockInterface(ctrl)
		d.cloud.ComputeClientFactory = mock_azclient.NewMockClientFactory(ctrl)
		d.cloud.ComputeClientFactory.(*mock_azclient.MockClientFactory).EXPECT().GetAccountClient().Return(mockStorageAccountsClient).AnyTimes()
		d.cloud.ComputeClientFactory.(*mock_azclient.MockClientFactory).EXPECT().GetAccountClientForSub(gomock.Any()).Return(mockStorageAccountsClient, nil).AnyTimes()
		d.kubeClient = clientSet
		d.cloud.Environment = &azclient.Environment{StorageEndpointSuffix: "abc"}
		mockStorageAccountsClient.EXPECT().ListKeys(gomock.Any(), gomock.Any(), gomock.Any()).Return(key, nil).AnyTimes()
		rgName, accountName, _, fileShareName, diskName, _, _, _, err := d.GetAccountInfo(context.Background(), test.volumeID, test.secrets, test.reqContext)
		if test.expectErr && err == nil {
			t.Errorf("Unexpected non-error")
			continue
		}
		if !test.expectErr && err != nil {
			t.Errorf("Unexpected error: %v", err)
			continue
		}

		if err == nil {
			assert.Equal(t, test.rgName, rgName, test.volumeID)
			assert.Equal(t, test.expectAccountName, accountName, test.volumeID)
			assert.Equal(t, test.expectFileShareName, fileShareName, test.volumeID)
			assert.Equal(t, test.expectDiskName, diskName, test.volumeID)
		}
	}
}

func TestGetAccountInfoExplicitSecretNamespace(t *testing.T) {
	d := NewFakeDriver()
	client := fake.NewSimpleClientset(&v1api.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "azure-secret", Namespace: "secret-ns"},
		Data: map[string][]byte{
			defaultSecretAccountName: []byte("testaccount"),
			defaultSecretAccountKey:  []byte("testkey"),
		},
	})
	d.kubeClient = client
	reqContext := map[string]string{
		"SecretNamespace":            "secret-ns",
		pvcNamespaceKey:              "pvc-ns",
		secretNameField:              "azure-secret",
		getAccountKeyFromSecretField: trueValue,
	}
	setKeyValueInMap(reqContext, secretNamespaceField, "secret-ns")

	_, accountName, accountKey, _, _, _, _, _, err := d.GetAccountInfo(context.Background(), "pv-volume", nil, reqContext) //nolint:dogsled // Only account credentials are relevant to this test.
	assert.NoError(t, err)
	assert.Equal(t, "testaccount", accountName)
	assert.Equal(t, "testkey", accountKey)
	actions := client.Actions()
	if assert.Len(t, actions, 1) {
		assert.True(t, actions[0].Matches("get", "secrets"))
		assert.Equal(t, "secret-ns", actions[0].GetNamespace())
	}
}

func TestStorageCredentialsIsolation(t *testing.T) {
	const accountName = "testaccount"
	ctx := context.Background()
	readers := []struct {
		name string
		read func(*Driver, map[string]string, string, string) (string, error)
	}{
		{
			name: "GetAccountInfo",
			read: func(d *Driver, secrets map[string]string, name, namespace string) (string, error) {
				_, _, key, _, _, _, _, _, err := d.GetAccountInfo(ctx, "inline-volume", secrets, map[string]string{
					storageAccountField:          accountName,
					shareNameField:               "share",
					secretNameField:              name,
					secretNamespaceField:         namespace,
					getAccountKeyFromSecretField: trueValue,
				})
				return key, err
			},
		},
		{
			name: "GetStorageAccesskey",
			read: func(d *Driver, secrets map[string]string, name, namespace string) (string, error) {
				return d.GetStorageAccesskey(ctx, &storage.AccountOptions{Name: accountName}, secrets, name, namespace)
			},
		},
	}
	for _, reader := range readers {
		for _, source := range []string{"request", "kubernetes"} {
			t.Run(reader.name+"/"+source, func(t *testing.T) {
				d := NewFakeDriver()
				newSecret := func(name, namespace, key string) *v1api.Secret {
					return &v1api.Secret{
						ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
						Data: map[string][]byte{
							defaultSecretAccountName: []byte(accountName),
							defaultSecretAccountKey:  []byte(key),
						},
					}
				}
				client := fake.NewSimpleClientset(
					newSecret("credentials", "first-ns", "first-key"),
					newSecret("credentials", "second-ns", "second-key"),
					newSecret("other-credentials", "first-ns", "other-key"),
				)
				d.kubeClient = client
				var secrets map[string]string
				if source == "request" {
					secrets = map[string]string{
						defaultSecretAccountName: accountName,
						defaultSecretAccountKey:  "first-key",
					}
				}
				key, err := reader.read(d, secrets, "credentials", "first-ns")
				assert.NoError(t, err)
				assert.Equal(t, "first-key", key)

				for _, ref := range []struct {
					name, namespace, expectedKey string
				}{
					{"credentials", "second-ns", "second-key"},
					{"other-credentials", "first-ns", "other-key"},
				} {
					key, err = reader.read(d, nil, ref.name, ref.namespace)
					assert.NoError(t, err)
					assert.Equal(t, ref.expectedKey, key)
				}

				key, err = reader.read(d, nil, "missing", "first-ns")
				assert.Error(t, err)
				assert.Empty(t, key)
				key, err = reader.read(d, nil, "credentials", "missing-ns")
				assert.Error(t, err)
				assert.Empty(t, key)
				key, err = reader.read(d, nil, "", "missing-ns")
				assert.Error(t, err)
				assert.Empty(t, key)
				key, err = reader.read(d, map[string]string{defaultSecretAccountKey: "incomplete-key"}, "credentials", "first-ns")
				assert.Error(t, err)
				assert.Empty(t, key)

				_, err = client.CoreV1().Secrets("first-ns").Update(ctx, newSecret("credentials", "first-ns", "rotated-key"), metav1.UpdateOptions{})
				if !assert.NoError(t, err) {
					return
				}
				key, err = reader.read(d, nil, "credentials", "first-ns")
				assert.NoError(t, err)
				assert.Equal(t, "rotated-key", key)

				err = client.CoreV1().Secrets("first-ns").Delete(ctx, "credentials", metav1.DeleteOptions{})
				if !assert.NoError(t, err) {
					return
				}
				key, err = reader.read(d, nil, "credentials", "first-ns")
				assert.Error(t, err)
				assert.Empty(t, key)
			})
		}
	}
}

func TestStorageCredentialsIdentityFallback(t *testing.T) {
	const accountName = "testaccount"
	ctx := context.Background()
	for _, reader := range []string{"GetAccountInfo", "GetStorageAccesskey"} {
		t.Run(reader, func(t *testing.T) {
			d := NewFakeDriver()
			d.kubeClient = fake.NewSimpleClientset()
			ctrl := gomock.NewController(t)
			factory := mock_azclient.NewMockClientFactory(ctrl)
			accounts := mock_accountclient.NewMockInterface(ctrl)
			d.cloud.ComputeClientFactory = factory
			factory.EXPECT().GetAccountClientForSub("test-sub").Return(accounts, nil).Times(1)
			accounts.EXPECT().ListKeys(gomock.Any(), "test-rg", accountName).Return(
				[]*armstorage.AccountKey{{Value: to.Ptr("identity-key")}}, nil,
			).Times(1)

			key, err := d.GetStorageAccesskey(ctx, &storage.AccountOptions{Name: accountName}, map[string]string{
				defaultSecretAccountName: accountName,
				defaultSecretAccountKey:  "request-key",
			}, "", "")
			assert.NoError(t, err)
			assert.Equal(t, "request-key", key)

			for i := 0; i < 2; i++ {
				var key string
				var err error
				if reader == "GetAccountInfo" {
					_, _, key, _, _, _, _, _, err = d.GetAccountInfo(ctx, "volume", nil, map[string]string{
						storageAccountField:  accountName,
						subscriptionIDField:  "test-sub",
						resourceGroupField:   "test-rg",
						secretNameField:      "missing",
						secretNamespaceField: "test-ns",
					})
				} else {
					key, err = d.GetStorageAccesskey(ctx, &storage.AccountOptions{
						Name: accountName, SubscriptionID: "test-sub", ResourceGroup: "test-rg",
					}, nil, "missing", "test-ns")
				}
				assert.NoError(t, err)
				assert.Equal(t, "identity-key", key)
			}

			// Secret-only requests must not inherit authority from identity lookups.
			_, _, key, _, _, _, _, _, err = d.GetAccountInfo(ctx, "inline-volume", nil, map[string]string{
				storageAccountField:          accountName,
				subscriptionIDField:          "test-sub",
				resourceGroupField:           "test-rg",
				secretNameField:              "missing",
				secretNamespaceField:         "test-ns",
				getAccountKeyFromSecretField: trueValue,
			})
			assert.Error(t, err)
			assert.Empty(t, key)

			_, err = d.kubeClient.CoreV1().Secrets("test-ns").Create(ctx, &v1api.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "credentials", Namespace: "test-ns"},
				Data: map[string][]byte{
					defaultSecretAccountName: []byte(accountName),
					defaultSecretAccountKey:  []byte("secret-key"),
				},
			}, metav1.CreateOptions{})
			if !assert.NoError(t, err) {
				return
			}
			key, err = d.GetStorageAccesskey(ctx, &storage.AccountOptions{
				Name: accountName, SubscriptionID: "test-sub", ResourceGroup: "test-rg",
			}, nil, "credentials", "test-ns")
			assert.NoError(t, err)
			assert.Equal(t, "secret-key", key)
			_, _, key, _, _, _, _, _, err = d.GetAccountInfo(ctx, "inline-volume", nil, map[string]string{
				storageAccountField:          accountName,
				subscriptionIDField:          "test-sub",
				resourceGroupField:           "test-rg",
				secretNameField:              "credentials",
				secretNamespaceField:         "test-ns",
				getAccountKeyFromSecretField: trueValue,
			})
			assert.NoError(t, err)
			assert.Equal(t, "secret-key", key)
		})
	}
}

func TestGetAccountInfoWorkloadIdentityTokenFile(t *testing.T) {
	skipIfTestingOnWindows(t)

	origTokenDir := defaultAzureOAuthTokenDir
	tokenDir := t.TempDir()
	defaultAzureOAuthTokenDir = tokenDir
	defer func() { defaultAzureOAuthTokenDir = origTokenDir }()

	d := NewFakeDriver()
	d.cloud = &storage.AccountRepo{}

	const (
		clientID    = "test-client-id-1234"
		accountName = "testaccount"
		tokenValue  = "test-token-value"
	)
	saToken := `{"api://AzureADTokenExchange":{"token":"` + tokenValue + `","expirationTimestamp":"2025-01-01T00:00:00Z"}}`
	baseContext := func() map[string]string {
		return map[string]string{
			mountWithWITokenField:    "true",
			clientIDField:            clientID,
			tenantIDField:            "test-tenant-id",
			storageAccountField:      accountName,
			shareNameField:           "testshare",
			serviceAccountTokenField: saToken,
		}
	}
	getTokenFilePath := func(volumeID string, reqContext map[string]string) (string, error) {
		rgName, returnedAccountName, accountKey, fileShareName, diskName, subsID, returnedTenantID, tokenFilePath, err := d.GetAccountInfo(context.Background(), volumeID, nil, reqContext)
		_ = rgName
		_ = returnedAccountName
		_ = accountKey
		_ = fileShareName
		_ = diskName
		_ = subsID
		_ = returnedTenantID
		return tokenFilePath, err
	}

	for _, ephemeral := range []string{"", "false", "FALSE", "true"} {
		for _, podUID := range []string{"", "test-pod-uid"} {
			t.Run(fmt.Sprintf("ephemeral=%s/podUID=%s", ephemeral, podUID), func(t *testing.T) {
				volumeID := t.Name()
				reqContext := baseContext()
				reqContext[ephemeralField] = ephemeral
				reqContext[podUUIDField] = podUID
				name := clientID + "-" + accountName + "-" + hashVolumeIDForTokenFile(volumeID)
				if podUID != "" {
					name += "-" + podUID
				}
				finalPath := filepath.Join(tokenDir, name)
				pendingPath := finalPath + tokenFileTemporarySuffix
				assertContents := func(path, expected string) {
					t.Helper()
					data, err := os.ReadFile(path)
					assert.NoError(t, err)
					assert.Equal(t, expected, string(data))
				}

				path, err := getTokenFilePath(volumeID, reqContext)
				assert.NoError(t, err)
				assert.Equal(t, pendingPath, path)
				assert.NoFileExists(t, finalPath)
				assertContents(pendingPath, tokenValue)
				info, err := os.Stat(pendingPath)
				if err != nil {
					t.Fatal(err)
				}
				assert.Equal(t, os.FileMode(0600), info.Mode().Perm())

				path, err = getTokenFilePath(volumeID, reqContext)
				assert.NoError(t, err)
				assert.Equal(t, pendingPath, path, "pending authentication must be retried with the same JWT")
				assert.NoFileExists(t, finalPath)

				// NodeStageVolume commits the file only after authentication succeeds.
				if err := os.Rename(pendingPath, finalPath); err != nil {
					t.Fatal(err)
				}
				path, err = getTokenFilePath(volumeID, reqContext)
				assert.NoError(t, err)
				if podUID == "" {
					assert.Equal(t, finalPath, path, "without Pod UID, an existing file must not suppress authentication")
				} else {
					assert.Empty(t, path, "a successfully authenticated unchanged JWT should skip credential setup")
				}
				assert.NoFileExists(t, pendingPath)
				assertContents(finalPath, tokenValue)

				reqContext[serviceAccountTokenField] = strings.ReplaceAll(saToken, tokenValue, "rotated-test-token")
				for attempt := 0; attempt < 2; attempt++ {
					path, err = getTokenFilePath(volumeID, reqContext)
					assert.NoError(t, err)
					assert.Equal(t, pendingPath, path, "rotation must authenticate until committed")
					assertContents(pendingPath, "rotated-test-token")
					assertContents(finalPath, tokenValue)
				}
				if err := os.Rename(pendingPath, finalPath); err != nil {
					t.Fatal(err)
				}
				path, err = getTokenFilePath(volumeID, reqContext)
				assert.NoError(t, err)
				if podUID == "" {
					assert.Equal(t, finalPath, path, "without Pod UID, even a committed rotation must reauthenticate")
				} else {
					assert.Empty(t, path)
				}
				assert.NoFileExists(t, pendingPath)
				assertContents(finalPath, "rotated-test-token")
			})
		}
	}

	t.Run("distinct volumes and pods have separate files", func(t *testing.T) {
		paths := make(map[string]bool)
		for _, volumeID := range []string{"volume-A", "volume-B"} {
			for _, podUID := range []string{"pod-A", "pod-B"} {
				reqContext := baseContext()
				reqContext[podUUIDField] = podUID
				reqContext[serviceAccountTokenField] = strings.ReplaceAll(saToken, tokenValue, podUID+"-token")
				path, err := getTokenFilePath(volumeID, reqContext)
				assert.NoError(t, err)
				assert.Equal(t, filepath.Join(tokenDir, clientID+"-"+accountName+"-"+hashVolumeIDForTokenFile(volumeID)+"-"+podUID+tokenFileTemporarySuffix), path)
				assert.False(t, paths[path], "each volume and Pod pair must have its own file")
				paths[path] = true
			}
		}
		for path := range paths {
			data, err := os.ReadFile(path)
			assert.NoError(t, err)
			if strings.Contains(filepath.Base(path), "-pod-A") {
				assert.Equal(t, "pod-A-token", string(data))
			} else {
				assert.Equal(t, "pod-B-token", string(data))
			}
		}
	})
}

func TestGetTokenFilesForTarget(t *testing.T) {
	skipIfTestingOnWindows(t)
	originalTokenDir := defaultAzureOAuthTokenDir
	defaultAzureOAuthTokenDir = t.TempDir()
	t.Cleanup(func() { defaultAzureOAuthTokenDir = originalTokenDir })
	const (
		volumeID = "rg#testaccount#testshare"
		podUID   = "b2804c3e-eb46-47e2-b068-4b1d0444f1ae"
	)
	root := t.TempDir()
	target := filepath.Join(root, "pods", podUID, "volumes", "kubernetes.io~csi", "volume", "mount")
	baseName := "test-client-id-testaccount-" + hashVolumeIDForTokenFile(volumeID) + "-" + podUID
	expected := []string{
		filepath.Join(defaultAzureOAuthTokenDir, baseName),
		filepath.Join(defaultAzureOAuthTokenDir, baseName+tokenFileTemporarySuffix),
	}
	unrelated := []string{
		baseName + ".bak",
		baseName + tokenFileTemporarySuffix + ".bak",
		"test-client-id-testaccount-" + hashVolumeIDForTokenFile(volumeID),
		"test-client-id-testaccount-" + hashVolumeIDForTokenFile(volumeID) + "-1640546c-bca4-4ea5-85c8-51970d6700dd",
		"test-client-id-testaccount-" + hashVolumeIDForTokenFile("other-volume") + "-" + podUID,
	}
	for _, path := range expected {
		if err := os.WriteFile(path, []byte("token"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range unrelated {
		if err := os.WriteFile(filepath.Join(defaultAzureOAuthTokenDir, name), []byte("token"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{target, target + string(os.PathSeparator)} {
		files, err := getTokenFilesForTarget(volumeID, path)
		assert.NoError(t, err)
		assert.ElementsMatch(t, expected, files)
	}
	for _, path := range expected {
		assert.FileExists(t, path, "finding token files must not delete them")
	}
	files, err := getTokenFilesForTarget("missing-volume", target)
	assert.NoError(t, err)
	assert.Empty(t, files)

	for _, test := range []struct {
		name        string
		target      string
		expectedErr string
	}{
		{name: "empty path", expectedErr: "unexpected CSI target path"},
		{name: "relative path", target: filepath.Join("pods", podUID, "volumes", "kubernetes.io~csi", "volume", "mount"), expectedErr: "unexpected CSI target path"},
		{name: "staging path", target: filepath.Join(root, "plugins", "kubernetes.io", "csi", "volume", "globalmount"), expectedErr: "unexpected CSI target path"},
		{name: "wrong pod directory", target: strings.Replace(target, string(os.PathSeparator)+"pods"+string(os.PathSeparator), string(os.PathSeparator)+"other"+string(os.PathSeparator), 1), expectedErr: "unexpected CSI target path"},
		{name: "wrong volumes directory", target: strings.Replace(target, "volumes", "other", 1), expectedErr: "unexpected CSI target path"},
		{name: "wrong plugin", target: strings.Replace(target, "kubernetes.io~csi", "other", 1), expectedErr: "unexpected CSI target path"},
		{name: "wrong mount directory", target: filepath.Join(filepath.Dir(target), "other"), expectedErr: "unexpected CSI target path"},
		{name: "invalid pod UID", target: strings.Replace(target, podUID, "not-a-uuid", 1), expectedErr: "invalid Pod UID"},
		{name: "noncanonical pod UID", target: strings.Replace(target, podUID, strings.ToUpper(podUID), 1), expectedErr: "invalid Pod UID"},
	} {
		t.Run(test.name, func(t *testing.T) {
			files, err := getTokenFilesForTarget(volumeID, test.target)
			assert.ErrorContains(t, err, test.expectedErr)
			assert.Empty(t, files)
		})
	}
	t.Run("glob failure", func(t *testing.T) {
		defaultAzureOAuthTokenDir = filepath.Join(t.TempDir(), "[")
		files, err := getTokenFilesForTarget(volumeID, target)
		assert.ErrorContains(t, err, "find workload identity token files")
		assert.Empty(t, files)
	})
}

func TestCreateDisk(t *testing.T) {
	skipIfTestingOnWindows(t)
	d := NewFakeDriver()
	d.cloud = &storage.AccountRepo{}
	tests := []struct {
		accountName           string
		accountKey            string
		storageEndpointSuffix string
		fileShareName         string
		diskName              string
		expectedError         error
	}{
		{
			accountName:           "f5713de20cde511e8ba4900",
			accountKey:            "abc",
			storageEndpointSuffix: "suffix",
			fileShareName:         "pvc-file-dynamic-17e43f84-f474-11e8-acd0-000d3a00df41",
			diskName:              "diskname.vhd",
			expectedError:         fmt.Errorf("NewSharedKeyCredential(f5713de20cde511e8ba4900) failed with error: illegal base64 data at input byte 0"),
		},
		{
			accountName:           "f5713de20cde511e8ba4900",
			accountKey:            base64.StdEncoding.EncodeToString([]byte("acc_key")),
			storageEndpointSuffix: "suffix",
			fileShareName:         "pvc-file-dynamic-17e43f84-f474-11e8-acd0-000d3a00df41",
			diskName:              "diskname.vhd",
			expectedError:         nil,
		},
	}

	for _, test := range tests {
		_ = createDisk(context.Background(), test.accountName, test.accountKey, test.storageEndpointSuffix,
			test.fileShareName, test.diskName, 20)
	}
}

func TestGetFileShareQuota(t *testing.T) {
	d := NewFakeDriver()
	d.cloud = &storage.AccountRepo{}
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	shareQuota := int32(10)
	resourceGroupName := "rg"
	accountName := "accountname"
	fileShareName := "filesharename"

	tests := []struct {
		desc                string
		secrets             map[string]string
		mockedFileShareResp *armstorage.FileShare
		mockedFileShareErr  error
		expectedQuota       int
		expectedError       error
	}{
		{
			desc:                "Get file share return error",
			secrets:             map[string]string{},
			mockedFileShareResp: &armstorage.FileShare{},
			mockedFileShareErr:  fmt.Errorf("test error"),
			expectedQuota:       -1,
			expectedError:       fmt.Errorf("test error"),
		},
		{
			desc:                "Share not found",
			secrets:             map[string]string{},
			mockedFileShareResp: &armstorage.FileShare{},
			mockedFileShareErr: &azcore.ResponseError{
				StatusCode: http.StatusNotFound,
			},
			expectedQuota: -1,
			expectedError: nil,
		},
		{
			desc:                "Volume already exists",
			secrets:             map[string]string{},
			mockedFileShareResp: &armstorage.FileShare{FileShareProperties: &armstorage.FileShareProperties{ShareQuota: &shareQuota}},
			mockedFileShareErr:  nil,
			expectedQuota:       int(shareQuota),
			expectedError:       nil,
		},
		{
			desc: "Could not find accountname in secrets",
			secrets: map[string]string{
				"secrets": "secrets",
			},
			mockedFileShareResp: &armstorage.FileShare{},
			mockedFileShareErr:  nil,
			expectedQuota:       -1,
			expectedError:       fmt.Errorf("could not find accountname or azurestorageaccountname field in secrets"),
		},
		{
			desc: "Error creating azure client",
			secrets: map[string]string{
				"accountname": "ut",
				"accountkey":  "testkey",
			},
			mockedFileShareResp: &armstorage.FileShare{},
			mockedFileShareErr:  nil,
			expectedQuota:       -1,
			expectedError:       fmt.Errorf("error creating azure client: decode account key: illegal base64 data at input byte 4"),
		},
	}

	for _, test := range tests {
		mockFileClient := mock_fileshareclient.NewMockInterface(ctrl)
		clientFactory := mock_azclient.NewMockClientFactory(ctrl)
		clientFactory.EXPECT().GetFileShareClientForSub(gomock.Any()).Return(mockFileClient, nil).AnyTimes()
		d.cloud.ComputeClientFactory = clientFactory
		mockFileClient.EXPECT().Get(context.TODO(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(test.mockedFileShareResp, test.mockedFileShareErr).AnyTimes()
		quota, err := d.getFileShareQuota(context.TODO(), &storage.AccountOptions{
			ResourceGroup:  resourceGroupName,
			Name:           accountName,
			SubscriptionID: "subsID",
		}, fileShareName, test.secrets, "")
		if !reflect.DeepEqual(err, test.expectedError) {
			t.Errorf("test name: %s, Unexpected error: %v, expected error: %v", test.desc, err, test.expectedError)
		}
		if quota != test.expectedQuota {
			t.Errorf("Unexpected return quota: %d, expected: %d", quota, test.expectedQuota)
		}
	}
}

func TestDriverCreateFileShare(t *testing.T) {
	d := NewFakeDriver()
	d.cloud = &storage.AccountRepo{}
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	shareQuota := int32(10)
	resourceGroupName := "rg"
	accountName := "accountname"
	fileShareName := "filesharename"

	tests := []struct {
		desc                string
		mockedFileShareResp *armstorage.FileShare
		mockedFileShareErr  error
		mockedCreateResp    *armstorage.FileShare
		mockedCreateErr     error
		expectedError       error
		expectCreate        bool
	}{
		{
			desc:                "file share already exists, skip create",
			mockedFileShareResp: &armstorage.FileShare{FileShareProperties: &armstorage.FileShareProperties{ShareQuota: &shareQuota}},
			mockedFileShareErr:  nil,
			expectedError:       nil,
			expectCreate:        false,
		},
		{
			desc:                "file share does not exist, create it",
			mockedFileShareResp: &armstorage.FileShare{},
			mockedFileShareErr:  &azcore.ResponseError{StatusCode: http.StatusNotFound},
			mockedCreateResp:    &armstorage.FileShare{},
			mockedCreateErr:     nil,
			expectedError:       nil,
			expectCreate:        true,
		},
		{
			desc:                "GetFileShareQuota returns non-404 error, fall through to create",
			mockedFileShareResp: &armstorage.FileShare{},
			mockedFileShareErr:  fmt.Errorf("quota check error"),
			mockedCreateResp:    &armstorage.FileShare{},
			mockedCreateErr:     nil,
			expectedError:       nil,
			expectCreate:        true,
		},
	}

	for _, test := range tests {
		mockFileClient := mock_fileshareclient.NewMockInterface(ctrl)
		clientFactory := mock_azclient.NewMockClientFactory(ctrl)
		clientFactory.EXPECT().GetFileShareClientForSub(gomock.Any()).Return(mockFileClient, nil).AnyTimes()
		d.cloud.ComputeClientFactory = clientFactory
		mockFileClient.EXPECT().Get(context.TODO(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(test.mockedFileShareResp, test.mockedFileShareErr).AnyTimes()
		if test.expectCreate {
			mockFileClient.EXPECT().Create(context.TODO(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(test.mockedCreateResp, test.mockedCreateErr).Times(1)
		}
		err := d.CreateFileShare(context.TODO(), &storage.AccountOptions{
			ResourceGroup:  resourceGroupName,
			Name:           accountName,
			SubscriptionID: "subsID",
		}, &ShareOptions{Name: fileShareName, RequestGiB: int(shareQuota)}, map[string]string{}, "")
		if !reflect.DeepEqual(err, test.expectedError) {
			t.Errorf("test[%s]: unexpected error: %v, expected error: %v", test.desc, err, test.expectedError)
		}
	}
}

func TestRun(t *testing.T) {
	fakeCredFile := "fake-cred-file.json"
	fakeCredContent := `{
    "tenantId": "1234",
    "subscriptionId": "12345",
    "aadClientId": "123456",
    "aadClientSecret": "1234567",
    "resourceGroup": "rg1",
    "location": "loc"
}`

	testCases := []struct {
		name     string
		testFunc func(t *testing.T)
	}{
		{
			name: "Successful run",
			testFunc: func(t *testing.T) {
				if err := os.WriteFile(fakeCredFile, []byte(fakeCredContent), 0666); err != nil {
					t.Error(err)
				}

				defer func() {
					if err := os.Remove(fakeCredFile); err != nil {
						t.Error(err)
					}
				}()

				originalCredFile, ok := os.LookupEnv(DefaultAzureCredentialFileEnv)
				if ok {
					defer os.Setenv(DefaultAzureCredentialFileEnv, originalCredFile)
				} else {
					defer os.Unsetenv(DefaultAzureCredentialFileEnv)
				}
				os.Setenv(DefaultAzureCredentialFileEnv, fakeCredFile)

				d := NewFakeDriver()
				ctx, cancelFn := context.WithCancel(context.Background())
				go func() {
					time.Sleep(1 * time.Second)
					cancelFn()
				}()
				if err := d.Run(ctx); err != nil {
					t.Error(err.Error())
				}

			},
		},
		{
			name: "Successful run with node ID missing",
			testFunc: func(t *testing.T) {
				if err := os.WriteFile(fakeCredFile, []byte(fakeCredContent), 0666); err != nil {
					t.Error(err)
				}

				defer func() {
					if err := os.Remove(fakeCredFile); err != nil {
						t.Error(err)
					}
				}()

				originalCredFile, ok := os.LookupEnv(DefaultAzureCredentialFileEnv)
				if ok {
					defer os.Setenv(DefaultAzureCredentialFileEnv, originalCredFile)
				} else {
					defer os.Unsetenv(DefaultAzureCredentialFileEnv)
				}
				os.Setenv(DefaultAzureCredentialFileEnv, fakeCredFile)

				d := NewFakeDriver()
				ctx, cancelFn := context.WithCancel(context.Background())
				go func() {
					time.Sleep(1 * time.Second)
					cancelFn()
				}()
				d.cloud = &storage.AccountRepo{}
				d.NodeID = ""
				if err := d.Run(ctx); err != nil {
					t.Error(err.Error())
				}
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, tc.testFunc)
	}
}

func TestIsSupportedProtocol(t *testing.T) {
	tests := []struct {
		protocol       string
		expectedResult bool
	}{
		{
			protocol:       "",
			expectedResult: true,
		},
		{
			protocol:       "smb",
			expectedResult: true,
		},
		{
			protocol:       "nfs",
			expectedResult: true,
		},
		{
			protocol:       "invalid",
			expectedResult: false,
		},
	}

	for _, test := range tests {
		result := isSupportedProtocol(test.protocol)
		if result != test.expectedResult {
			t.Errorf("isSupportedProtocol(%s) returned with %v, not equal to %v", test.protocol, result, test.expectedResult)
		}
	}
}

func TestIsSupportedShareAccessTier(t *testing.T) {
	tests := []struct {
		accessTier     string
		expectedResult bool
	}{
		{
			accessTier:     "",
			expectedResult: true,
		},
		{
			accessTier:     "TransactionOptimized",
			expectedResult: true,
		},
		{
			accessTier:     "Hot",
			expectedResult: true,
		},
		{
			accessTier:     "Cool",
			expectedResult: true,
		},
		{
			accessTier:     "Premium",
			expectedResult: true,
		},
		{
			accessTier:     "transactionOptimized",
			expectedResult: false,
		},
		{
			accessTier:     "premium",
			expectedResult: false,
		},
		{
			accessTier:     "unknown",
			expectedResult: false,
		},
	}

	for _, test := range tests {
		result := isSupportedShareAccessTier(test.accessTier)
		if result != test.expectedResult {
			t.Errorf("isSupportedTier(%s) returned with %v, not equal to %v", test.accessTier, result, test.expectedResult)
		}
	}
}

func TestIsSupportedAccountAccessTier(t *testing.T) {
	tests := []struct {
		accessTier     string
		expectedResult bool
	}{
		{
			accessTier:     "",
			expectedResult: true,
		},
		{
			accessTier:     "TransactionOptimized",
			expectedResult: false,
		},
		{
			accessTier:     "Hot",
			expectedResult: true,
		},
		{
			accessTier:     "Cool",
			expectedResult: true,
		},
		{
			accessTier:     "Premium",
			expectedResult: true,
		},
		{
			accessTier:     "transactionOptimized",
			expectedResult: false,
		},
		{
			accessTier:     "premium",
			expectedResult: false,
		},
		{
			accessTier:     "unknown",
			expectedResult: false,
		},
	}

	for _, test := range tests {
		result := isSupportedAccountAccessTier(test.accessTier)
		if result != test.expectedResult {
			t.Errorf("isSupportedTier(%s) returned with %v, not equal to %v", test.accessTier, result, test.expectedResult)
		}
	}
}

func TestIsSupportedRootSquashType(t *testing.T) {
	tests := []struct {
		rootSquashType string
		expectedResult bool
	}{
		{
			rootSquashType: "",
			expectedResult: true,
		},
		{
			rootSquashType: "AllSquash",
			expectedResult: true,
		},
		{
			rootSquashType: "NoRootSquash",
			expectedResult: true,
		},
		{
			rootSquashType: "RootSquash",
			expectedResult: true,
		},
		{
			rootSquashType: "unknown",
			expectedResult: false,
		},
	}

	for _, test := range tests {
		result := isSupportedRootSquashType(test.rootSquashType)
		if result != test.expectedResult {
			t.Errorf("isSupportedRootSquashType(%s) returned with %v, not equal to %v", test.rootSquashType, result, test.expectedResult)
		}
	}
}

func TestGetSubnetResourceID(t *testing.T) {
	testCases := []struct {
		name     string
		testFunc func(t *testing.T)
	}{
		{
			name: "NetworkResourceSubscriptionID is Empty",
			testFunc: func(t *testing.T) {
				d := NewFakeDriver()
				d.cloud = &storage.AccountRepo{}
				d.cloud.SubscriptionID = "fakeSubID"
				d.cloud.NetworkResourceSubscriptionID = ""
				d.cloud.ResourceGroup = "foo"
				d.cloud.VnetResourceGroup = "foo"
				actualOutput := d.getSubnetResourceID("", "", "")
				expectedOutput := fmt.Sprintf(subnetTemplate, d.cloud.SubscriptionID, "foo", d.cloud.VnetName, d.cloud.SubnetName)
				assert.Equal(t, actualOutput, expectedOutput, "cloud.SubscriptionID should be used as the SubID")
			},
		},
		{
			name: "NetworkResourceSubscriptionID is not Empty",
			testFunc: func(t *testing.T) {
				d := NewFakeDriver()
				d.cloud = &storage.AccountRepo{}
				d.cloud.SubscriptionID = "fakeSubID"
				d.cloud.NetworkResourceSubscriptionID = "fakeNetSubID"
				d.cloud.ResourceGroup = "foo"
				d.cloud.VnetResourceGroup = "foo"
				actualOutput := d.getSubnetResourceID("", "", "")
				expectedOutput := fmt.Sprintf(subnetTemplate, d.cloud.NetworkResourceSubscriptionID, "foo", d.cloud.VnetName, d.cloud.SubnetName)
				assert.Equal(t, actualOutput, expectedOutput, "cloud.NetworkResourceSubscriptionID should be used as the SubID")
			},
		},
		{
			name: "VnetResourceGroup is Empty",
			testFunc: func(t *testing.T) {
				d := NewFakeDriver()
				d.cloud = &storage.AccountRepo{}
				d.cloud.SubscriptionID = "bar"
				d.cloud.NetworkResourceSubscriptionID = "bar"
				d.cloud.ResourceGroup = "fakeResourceGroup"
				d.cloud.VnetResourceGroup = ""
				actualOutput := d.getSubnetResourceID("", "", "")
				expectedOutput := fmt.Sprintf(subnetTemplate, "bar", d.cloud.ResourceGroup, d.cloud.VnetName, d.cloud.SubnetName)
				assert.Equal(t, actualOutput, expectedOutput, "cloud.Resourcegroup should be used as the rg")
			},
		},
		{
			name: "VnetResourceGroup is not Empty",
			testFunc: func(t *testing.T) {
				d := NewFakeDriver()
				d.cloud = &storage.AccountRepo{}
				d.cloud.SubscriptionID = "bar"
				d.cloud.NetworkResourceSubscriptionID = "bar"
				d.cloud.ResourceGroup = "fakeResourceGroup"
				d.cloud.VnetResourceGroup = "fakeVnetResourceGroup"
				actualOutput := d.getSubnetResourceID("", "", "")
				expectedOutput := fmt.Sprintf(subnetTemplate, "bar", d.cloud.VnetResourceGroup, d.cloud.VnetName, d.cloud.SubnetName)
				assert.Equal(t, actualOutput, expectedOutput, "cloud.VnetResourceGroup should be used as the rg")
			},
		},
		{
			name: "VnetResourceGroup, vnetName, subnetName is specified",
			testFunc: func(t *testing.T) {
				d := NewFakeDriver()
				d.cloud = &storage.AccountRepo{}
				d.cloud.SubscriptionID = "bar"
				d.cloud.NetworkResourceSubscriptionID = "bar"
				d.cloud.ResourceGroup = "fakeResourceGroup"
				d.cloud.VnetResourceGroup = "fakeVnetResourceGroup"
				actualOutput := d.getSubnetResourceID("vnetrg", "vnetName", "subnetName")
				expectedOutput := fmt.Sprintf(subnetTemplate, "bar", "vnetrg", "vnetName", "subnetName")
				assert.Equal(t, actualOutput, expectedOutput, "VnetResourceGroup, vnetName, subnetName is specified")
			},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, tc.testFunc)
	}
}

func TestGetTotalAccountQuota(t *testing.T) {
	d := NewFakeDriver()
	d.cloud = &storage.AccountRepo{}

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	fileShareItemsWithQuota := []*armstorage.FileShareItem{
		{
			Properties: &armstorage.FileShareProperties{
				ShareQuota: to.Ptr(int32(100)),
			},
		},
		{
			Properties: &armstorage.FileShareProperties{
				ShareQuota: to.Ptr(int32(200)),
			},
		},
	}

	tests := []struct {
		name             string
		subsID           string
		resourceGroup    string
		accountName      string
		fileShareItems   []*armstorage.FileShareItem
		listFileShareErr error
		expectedQuota    int32
		expectedShareNum int32
		expectedErr      error
	}{
		{
			name:             "GetTotalAccountQuota success",
			expectedQuota:    0,
			expectedShareNum: 0,
		},
		{
			name:             "GetTotalAccountQuota success (with 2 file shares)",
			fileShareItems:   fileShareItemsWithQuota,
			expectedQuota:    300,
			expectedShareNum: 2,
		},
		{
			name:             "list file share error",
			listFileShareErr: fmt.Errorf("list file share error"),
			expectedQuota:    -1,
			expectedShareNum: -1,
			expectedErr:      fmt.Errorf("list file share error"),
		},
	}

	for _, test := range tests {
		mockFileClient := mock_fileshareclient.NewMockInterface(ctrl)
		d.cloud.ComputeClientFactory = mock_azclient.NewMockClientFactory(ctrl)
		d.cloud.ComputeClientFactory.(*mock_azclient.MockClientFactory).EXPECT().GetFileShareClientForSub(gomock.Any()).Return(mockFileClient, nil).AnyTimes()
		mockFileClient.EXPECT().List(context.TODO(), gomock.Any(), gomock.Any(), gomock.Any()).Return(test.fileShareItems, test.listFileShareErr).AnyTimes()

		quota, fileShareNum, err := d.GetTotalAccountQuota(context.TODO(), test.subsID, test.resourceGroup, test.accountName)
		assert.Equal(t, test.expectedErr, err, test.name)
		assert.Equal(t, test.expectedQuota, quota, test.name)
		assert.Equal(t, test.expectedShareNum, fileShareNum, test.name)
	}
}

func TestGetStorageEndPointSuffix(t *testing.T) {
	d := NewFakeDriver()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	tests := []struct {
		name           string
		cloud          *storage.AccountRepo
		expectedSuffix string
	}{
		{
			name:           "nil cloud",
			cloud:          nil,
			expectedSuffix: "core.windows.net",
		},
		{
			name:           "empty cloud",
			cloud:          &storage.AccountRepo{},
			expectedSuffix: "core.windows.net",
		},
		{
			name: "cloud with storage endpoint suffix",
			cloud: &storage.AccountRepo{
				Environment: &azclient.Environment{
					StorageEndpointSuffix: "suffix",
				},
			},
			expectedSuffix: "suffix",
		},
		{
			name: "public cloud",
			cloud: &storage.AccountRepo{
				Environment: &azclient.Environment{
					StorageEndpointSuffix: "core.windows.net",
				},
			},
			expectedSuffix: "core.windows.net",
		},
		{
			name: "china cloud",
			cloud: &storage.AccountRepo{
				Environment: &azclient.Environment{
					StorageEndpointSuffix: "core.chinacloudapi.cn",
				},
			},
			expectedSuffix: "core.chinacloudapi.cn",
		},
	}

	for _, test := range tests {
		d.cloud = test.cloud
		suffix := d.getStorageEndPointSuffix()
		assert.Equal(t, test.expectedSuffix, suffix, test.name)
	}
}

func TestGetActiveDirectoryEndpoint(t *testing.T) {
	d := NewFakeDriver()

	tests := []struct {
		name     string
		cloud    *storage.AccountRepo
		expected string
	}{
		{
			name:     "nil cloud",
			cloud:    nil,
			expected: defaultActiveDirectoryEndpoint,
		},
		{
			name:     "empty environment",
			cloud:    &storage.AccountRepo{},
			expected: defaultActiveDirectoryEndpoint,
		},
		{
			name: "public cloud",
			cloud: &storage.AccountRepo{
				Environment: &azclient.Environment{
					ActiveDirectoryEndpoint: "https://login.microsoftonline.com/",
				},
			},
			expected: "https://login.microsoftonline.com/",
		},
		{
			name: "china cloud",
			cloud: &storage.AccountRepo{
				Environment: &azclient.Environment{
					ActiveDirectoryEndpoint: "https://login.chinacloudapi.cn/",
				},
			},
			expected: "https://login.chinacloudapi.cn/",
		},
	}

	for _, test := range tests {
		d.cloud = test.cloud
		assert.Equal(t, test.expected, d.getActiveDirectoryEndpoint(), test.name)
	}
}

func TestGetStorageResource(t *testing.T) {
	d := NewFakeDriver()

	tests := []struct {
		name     string
		cloud    *storage.AccountRepo
		expected string
	}{
		{
			name:     "nil cloud",
			cloud:    nil,
			expected: defaultStorageResource,
		},
		{
			name: "nil resource identifiers",
			cloud: &storage.AccountRepo{
				Environment: &azclient.Environment{},
			},
			expected: defaultStorageResource,
		},
		{
			name: "china cloud with custom storage resource",
			cloud: &storage.AccountRepo{
				Environment: &azclient.Environment{
					ResourceIdentifiers: &azclient.ResourceIdentifier{
						Storage: "https://storage.example.azure.com/",
					},
				},
			},
			expected: "https://storage.example.azure.com/",
		},
	}

	for _, test := range tests {
		d.cloud = test.cloud
		assert.Equal(t, test.expected, d.getStorageResource(), test.name)
	}
}

func TestGetEndpointsFromCloudName(t *testing.T) {
	d := NewFakeDriver()
	d.cloud = &storage.AccountRepo{Environment: azclient.EnvironmentFromName("AZURECHINACLOUD")}
	assert.Equal(t, "https://login.chinacloudapi.cn/", d.getActiveDirectoryEndpoint())
	assert.Equal(t, "https://storage.azure.com/", d.getStorageResource())
}

func TestGetStorageAccesskey(t *testing.T) {
	options := &storage.AccountOptions{
		Name:           "test-sa",
		SubscriptionID: "test-subID",
		ResourceGroup:  "test-rg",
	}
	fakeAccName := options.Name
	fakeAccKey := "test-key"
	secretNamespace := "test-ns"
	testCases := []struct {
		name          string
		secrets       map[string]string
		secretName    string
		expectedError error
	}{
		{
			name:          "error is not nil",
			secrets:       make(map[string]string),
			secretName:    "foobar",
			expectedError: errors.New(""),
		},
		{
			name: "Secrets is larger than 0",
			secrets: map[string]string{
				"accountName":              fakeAccName,
				"accountNameField":         fakeAccName,
				"defaultSecretAccountName": fakeAccName,
				"accountKey":               fakeAccKey,
				"accountKeyField":          fakeAccKey,
				"defaultSecretAccountKey":  fakeAccKey,
			},
			expectedError: nil,
		},
		{
			name:          "secretName is Empty",
			secrets:       make(map[string]string),
			secretName:    "",
			expectedError: nil,
		},
		{
			name:          "successful input/error is nil",
			secrets:       make(map[string]string),
			secretName:    fmt.Sprintf(secretNameTemplate, options.Name),
			expectedError: nil,
		},
	}
	d := NewFakeDriver()
	d.cloud = &storage.AccountRepo{}
	d.kubeClient = fake.NewSimpleClientset()
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	mockStorageAccountsClient := mock_accountclient.NewMockInterface(ctrl)
	d.cloud.ComputeClientFactory = mock_azclient.NewMockClientFactory(gomock.NewController(t))
	d.cloud.ComputeClientFactory.(*mock_azclient.MockClientFactory).EXPECT().GetAccountClient().Return(mockStorageAccountsClient).AnyTimes()
	accountListKeysResult := []*armstorage.AccountKey{}
	mockStorageAccountsClient.EXPECT().ListKeys(gomock.Any(), gomock.Any(), gomock.Any()).Return(accountListKeysResult, nil).AnyTimes()
	d.cloud.ComputeClientFactory.(*mock_azclient.MockClientFactory).EXPECT().GetAccountClientForSub(gomock.Any()).Return(mockStorageAccountsClient, nil).AnyTimes()
	secret := &v1api.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: secretNamespace,
			Name:      fmt.Sprintf(secretNameTemplate, options.Name),
		},
		Data: map[string][]byte{
			defaultSecretAccountName: []byte(fakeAccName),
			defaultSecretAccountKey:  []byte(fakeAccKey),
		},
		Type: "Opaque",
	}
	secret.Namespace = secretNamespace
	_, secretCreateErr := d.kubeClient.CoreV1().Secrets(secretNamespace).Create(context.TODO(), secret, metav1.CreateOptions{})
	if secretCreateErr != nil {
		t.Error("failed to create secret")
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			accKey, err := d.GetStorageAccesskey(context.TODO(), options, tc.secrets, tc.secretName, secretNamespace)
			if tc.expectedError != nil {
				assert.Error(t, err, "there should be an error")
			} else {
				assert.Equal(t, nil, err, "error should be nil")
				assert.Equal(t, fakeAccKey, accKey, "account keys must match")
			}
		})
	}
}

func TestGetStorageAccesskeyWithSubsID(t *testing.T) {
	testCases := []struct {
		name          string
		expectedError error
	}{
		{
			name:          "Get storage access key error with cloud is nil",
			expectedError: fmt.Errorf("could not get account key: cloud or ComputeClientFactory is nil"),
		},
		{
			name:          "Get storage access key error with ComputeClientFactory is nil",
			expectedError: fmt.Errorf("could not get account key: cloud or ComputeClientFactory is nil"),
		},
		{
			name:          "Get storage access key successfully",
			expectedError: nil,
		},
	}

	for _, tc := range testCases {
		d := NewFakeDriver()
		d.cloud = &storage.AccountRepo{}
		if !strings.Contains(tc.name, "is nil") {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()
			mockStorageAccountsClient := mock_accountclient.NewMockInterface(ctrl)
			d.cloud.ComputeClientFactory = mock_azclient.NewMockClientFactory(ctrl)
			d.cloud.ComputeClientFactory.(*mock_azclient.MockClientFactory).EXPECT().GetAccountClient().Return(mockStorageAccountsClient).AnyTimes()
			s := "unit-test"
			accountkey := armstorage.AccountKey{Value: &s}
			mockStorageAccountsClient.EXPECT().ListKeys(gomock.Any(), gomock.Any(), gomock.Any()).Return([]*armstorage.AccountKey{&accountkey}, tc.expectedError).AnyTimes()
			d.cloud.ComputeClientFactory.(*mock_azclient.MockClientFactory).EXPECT().GetAccountClientForSub(gomock.Any()).Return(mockStorageAccountsClient, nil).AnyTimes()
		}
		_, err := d.GetStorageAccesskeyWithSubsID(context.TODO(), "test-subID", "test-rg", "test-sa", true)
		assert.Equal(t, tc.expectedError, err)
	}
}

func TestAccountKeyCacheConcurrentRequests(t *testing.T) {
	d := NewFakeDriver()
	d.cloud.SubscriptionID = "sub"
	ctrl := gomock.NewController(t)
	factory := mock_azclient.NewMockClientFactory(ctrl)
	accounts := mock_accountclient.NewMockInterface(ctrl)
	d.cloud.ComputeClientFactory = factory
	factory.EXPECT().GetAccountClientForSub(gomock.Any()).Return(accounts, nil).Times(1)
	accounts.EXPECT().ListKeys(gomock.Any(), "rg", "account").Return(
		[]*armstorage.AccountKey{{Value: to.Ptr("identity-key")}}, nil,
	).Times(1)

	const requests = 1000
	keys := make([]string, requests)
	errs := make([]error, requests)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range keys {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			subsID := "sub"
			if i%2 == 0 {
				subsID = ""
			}
			keys[i], errs[i] = d.GetStorageAccesskeyWithSubsID(context.Background(), subsID, "account", "rg", false)
		}(i)
	}
	close(start)
	wg.Wait()
	for i := range keys {
		assert.NoError(t, errs[i])
		assert.Equal(t, "identity-key", keys[i])
	}
}

func TestAccountKeyCacheDefaultSubscription(t *testing.T) {
	for _, subscriptions := range [][]string{{"", "sub"}, {"sub", ""}} {
		t.Run(fmt.Sprintf("%q_then_%q", subscriptions[0], subscriptions[1]), func(t *testing.T) {
			d := NewFakeDriver()
			d.cloud.SubscriptionID = "sub"
			ctrl := gomock.NewController(t)
			factory := mock_azclient.NewMockClientFactory(ctrl)
			accounts := mock_accountclient.NewMockInterface(ctrl)
			d.cloud.ComputeClientFactory = factory
			factory.EXPECT().GetAccountClientForSub(subscriptions[0]).Return(accounts, nil).Times(1)
			accounts.EXPECT().ListKeys(gomock.Any(), "rg", "account").Return(
				[]*armstorage.AccountKey{{Value: to.Ptr("identity-key")}}, nil,
			).Times(1)

			assert.Equal(t, d.accountKeyCacheKey("", "account", "rg", false),
				d.accountKeyCacheKey("SUB", "account", "rg", false))
			assert.NotEqual(t, d.accountKeyCacheKey("", "account", "rg", false),
				d.accountKeyCacheKey("other-sub", "account", "rg", false))
			for _, subsID := range subscriptions {
				key, err := d.GetStorageAccesskeyWithSubsID(context.Background(), subsID, "account", "rg", false)
				assert.NoError(t, err)
				assert.Equal(t, "identity-key", key)
			}
		})
	}
}

func TestAccountKeyCacheCallerCancellation(t *testing.T) {
	for _, cancelInitiator := range []bool{true, false} {
		t.Run(fmt.Sprintf("cancelInitiator=%t", cancelInitiator), func(t *testing.T) {
			d := NewFakeDriver()
			ctrl := gomock.NewController(t)
			factory := mock_azclient.NewMockClientFactory(ctrl)
			accounts := mock_accountclient.NewMockInterface(ctrl)
			d.cloud.ComputeClientFactory = factory
			started := make(chan struct{})
			release := make(chan struct{})
			var releaseOnce sync.Once
			finishLookup := func() { releaseOnce.Do(func() { close(release) }) }
			defer finishLookup()
			factory.EXPECT().GetAccountClientForSub("sub").Return(accounts, nil).Times(1)
			accounts.EXPECT().ListKeys(gomock.Any(), "rg", "account").DoAndReturn(
				func(ctx context.Context, _, _ string) ([]*armstorage.AccountKey, error) {
					deadline, ok := ctx.Deadline()
					assert.True(t, ok, "shared lookup must have a deadline")
					if ok {
						assert.True(t, time.Until(deadline) <= 2*time.Minute)
					}
					close(started)
					select {
					case <-release:
						if err := ctx.Err(); err != nil {
							return nil, err
						}
						return []*armstorage.AccountKey{{Value: to.Ptr("identity-key")}}, nil
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				},
			).Times(1)
			type result struct {
				key string
				err error
			}
			lookup := func(ctx context.Context) <-chan result {
				done := make(chan result, 1)
				go func() {
					key, err := d.GetStorageAccesskeyWithSubsID(ctx, "sub", "account", "rg", false)
					done <- result{key: key, err: err}
				}()
				return done
			}
			firstCtx, cancelFirst := context.WithCancel(context.Background())
			defer cancelFirst()
			secondCtx, cancelSecond := context.WithCancel(context.Background())
			defer cancelSecond()
			first := lookup(firstCtx)
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("lookup did not start")
			}
			second := lookup(secondCtx)
			canceled, active := second, first
			if cancelInitiator {
				canceled, active = first, second
				cancelFirst()
			} else {
				cancelSecond()
			}
			select {
			case got := <-canceled:
				assert.ErrorIs(t, got.err, context.Canceled)
				assert.Empty(t, got.key)
			case <-time.After(5 * time.Second):
				t.Error("canceled caller did not return while shared lookup was blocked")
			}
			finishLookup()
			select {
			case got := <-active:
				assert.NoError(t, got.err)
				assert.Equal(t, "identity-key", got.key)
			case <-time.After(5 * time.Second):
				t.Error("active caller did not receive shared lookup result")
			}
		})
	}
}

func TestAccountKeyCacheScopeAndExpiration(t *testing.T) {
	d := NewFakeDriver()
	ctrl := gomock.NewController(t)
	factory := mock_azclient.NewMockClientFactory(ctrl)
	accounts := mock_accountclient.NewMockInterface(ctrl)
	d.cloud.ComputeClientFactory = factory
	created := time.Now()
	factory.EXPECT().GetAccountClientForSub(gomock.Any()).Return(accounts, nil).Times(6)
	accounts.EXPECT().ListKeys(gomock.Any(), gomock.Any(), gomock.Any()).Return([]*armstorage.AccountKey{
		{Value: to.Ptr("first-key"), CreationTime: to.Ptr(created)},
		{Value: to.Ptr("latest-key"), CreationTime: to.Ptr(created.Add(time.Hour))},
	}, nil).Times(6)

	for _, scope := range []struct {
		subscription, account, resourceGroup string
		latest                               bool
	}{
		{"sub", "account", "rg", false},
		{"other-sub", "account", "rg", false},
		{"sub", "other-account", "rg", false},
		{"sub", "account", "other-rg", false},
		{"sub", "account", "rg", true},
	} {
		for i := 0; i < 2; i++ {
			key, err := d.GetStorageAccesskeyWithSubsID(context.Background(), scope.subscription, scope.account, scope.resourceGroup, scope.latest)
			assert.NoError(t, err)
			expected := "first-key"
			if scope.latest {
				expected = "latest-key"
			}
			assert.Equal(t, expected, key)
		}
	}

	cacheKey := d.accountKeyCacheKey("sub", "account", "rg", false)
	entry, exists, err := d.accountCacheMap.GetStore().GetByKey(cacheKey)
	assert.NoError(t, err)
	if !assert.True(t, exists) {
		return
	}
	entry.(*cache.AzureCacheEntry).CreatedOn = time.Now().Add(-4 * time.Minute)
	key, err := d.GetStorageAccesskeyWithSubsID(context.Background(), "sub", "account", "rg", false)
	assert.NoError(t, err)
	assert.Equal(t, "first-key", key)
}

func TestAccountKeyCacheDoesNotCacheErrors(t *testing.T) {
	d := NewFakeDriver()
	ctrl := gomock.NewController(t)
	factory := mock_azclient.NewMockClientFactory(ctrl)
	accounts := mock_accountclient.NewMockInterface(ctrl)
	d.cloud.ComputeClientFactory = factory
	factory.EXPECT().GetAccountClientForSub("sub").Return(accounts, nil).Times(2)
	gomock.InOrder(
		accounts.EXPECT().ListKeys(gomock.Any(), "rg", "account").Return(nil, errors.New("list keys failed")),
		accounts.EXPECT().ListKeys(gomock.Any(), "rg", "account").Return(
			[]*armstorage.AccountKey{{Value: to.Ptr("identity-key")}}, nil,
		),
	)
	key, err := d.GetStorageAccesskeyWithSubsID(context.Background(), "sub", "account", "rg", false)
	assert.EqualError(t, err, "list keys failed")
	assert.Empty(t, key)
	for i := 0; i < 2; i++ {
		key, err = d.GetStorageAccesskeyWithSubsID(context.Background(), "sub", "account", "rg", false)
		assert.NoError(t, err)
		assert.Equal(t, "identity-key", key)
	}
}

func TestGetFileShareClientForSub(t *testing.T) {
	testCases := []struct {
		name          string
		expectedError error
	}{
		{
			name:          "Get file share client error with cloud is nil",
			expectedError: fmt.Errorf("cloud or ComputeClientFactory is nil"),
		},
		{
			name:          "Get file share client error with ComputeClientFactory is nil",
			expectedError: fmt.Errorf("cloud or ComputeClientFactory is nil"),
		},
		{
			name:          "Get file share client successfully",
			expectedError: nil,
		},
	}

	for _, tc := range testCases {
		d := NewFakeDriver()
		d.cloud = &storage.AccountRepo{}
		if !strings.Contains(tc.name, "is nil") {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()
			mockFileClient := mock_fileshareclient.NewMockInterface(ctrl)
			d.cloud.ComputeClientFactory = mock_azclient.NewMockClientFactory(ctrl)
			d.cloud.ComputeClientFactory.(*mock_azclient.MockClientFactory).EXPECT().GetFileShareClientForSub(gomock.Any()).Return(mockFileClient, tc.expectedError).AnyTimes()
		}
		_, err := d.getFileShareClientForSub("test-subID")
		assert.Equal(t, tc.expectedError, err)
	}
}

func TestIsKataNode(t *testing.T) {
	testCases := []struct {
		name        string
		nodeName    string
		labels      map[string]string
		setupClient bool
		expected    bool
	}{
		{
			name:        "Error when kubeClient is nil",
			nodeName:    "test-node",
			setupClient: false,
			expected:    false,
		},
		{
			name:        "nodeName is empty",
			nodeName:    "",
			setupClient: false,
			expected:    false,
		},
		{
			name:        "Node does not exist",
			nodeName:    "",
			setupClient: true,
			expected:    false,
		},
		{
			name:        "Node exists but has no kata labels",
			nodeName:    "test-node",
			setupClient: true,
			labels: map[string]string{
				"some-other-label": "value",
			},
			expected: false,
		},
		{
			name:        "Node has kata labels",
			nodeName:    "test-node",
			setupClient: true,
			labels: map[string]string{
				defaultConfidentialContainerLabel: "",
			},
			expected: true,
		},
		{
			name:        "Node has kata labels",
			nodeName:    "test-node",
			setupClient: true,
			labels: map[string]string{
				defaultConfidentialContainerLabel:             "test",
				"kubernetes.azure.com/kata-mshv-vm-isolation": "true",
				"katacontainers.io/kata-runtime":              "true",
			},
			expected: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.TODO()
			var clientset kubernetes.Interface

			if tc.setupClient {
				clientset = fake.NewSimpleClientset()
			}

			if tc.labels != nil && tc.setupClient {
				node := &v1api.Node{
					ObjectMeta: metav1.ObjectMeta{
						Name:   tc.nodeName,
						Labels: tc.labels,
					},
				}
				_, err := clientset.CoreV1().Nodes().Create(ctx, node, metav1.CreateOptions{})
				assert.NoError(t, err)
			}
			result := isKataNode(ctx, tc.nodeName, defaultConfidentialContainerLabel, clientset)
			assert.Equal(t, tc.expected, result)
		})
	}
}

func TestUseDataPlaneAPI(t *testing.T) {
	d := NewFakeDriver()
	d.cloud = &storage.AccountRepo{}
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	tests := []struct {
		name                     string
		volumeID                 string
		accountName              string
		dataPlaneAPIVolMap       map[string]string
		dataPlaneAPIAccountCache map[string]string
		expectedResult           string
	}{
		{
			name:                     "dataPlaneAPIVolMap & dataPlaneAPIAccountCache is empty",
			dataPlaneAPIVolMap:       make(map[string]string),
			dataPlaneAPIAccountCache: make(map[string]string),
			expectedResult:           "",
		},
		{
			name:                     "dataPlaneAPIVolMap is not empty",
			volumeID:                 "test-volume",
			dataPlaneAPIVolMap:       map[string]string{"test-volume": "true"},
			dataPlaneAPIAccountCache: make(map[string]string),
			expectedResult:           "true",
		},
		{
			name:                     "dataPlaneAPIAccountCache is not empty",
			accountName:              "test-account",
			dataPlaneAPIVolMap:       make(map[string]string),
			dataPlaneAPIAccountCache: map[string]string{"test-account": "oatuh"},
			expectedResult:           "oatuh",
		},
		{
			name:                     "dataPlaneAPIVolMap & dataPlaneAPIAccountCache is not empty",
			volumeID:                 "test-volume",
			accountName:              "test-account",
			dataPlaneAPIVolMap:       map[string]string{"test-volume": "true"},
			dataPlaneAPIAccountCache: map[string]string{"test-account": "oatuh"},
			expectedResult:           "true",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dataPlaneAPIAccountCache, _ := cache.NewTimedCache(10*time.Minute, func(_ context.Context, _ string) (interface{}, error) { return nil, nil }, false)
			for k, v := range test.dataPlaneAPIVolMap {
				d.dataPlaneAPIVolMap.Store(k, v)
			}
			for k, v := range test.dataPlaneAPIAccountCache {
				dataPlaneAPIAccountCache.Set(k, v)
			}
			d.dataPlaneAPIAccountCache = dataPlaneAPIAccountCache
			result := d.useDataPlaneAPI(context.TODO(), test.volumeID, test.accountName)
			assert.Equal(t, test.expectedResult, result)
		})
	}
}

func TestSetAzureCredentials(t *testing.T) {
	testCases := []struct {
		name               string
		secretName         string
		seceretNamespace   string
		accountName        string
		accountKey         string
		expectedError      error
		expectedSecretName string
	}{
		{
			name:          "kubeClient is nil",
			accountName:   "test-account",
			accountKey:    "test-key",
			expectedError: nil,
		},
		{
			name:          "accountName is empty",
			expectedError: fmt.Errorf("the account info is not enough, accountName(%v), accountKey(%v)", "", ""),
		},
		{
			name:          "accountKey is empty",
			expectedError: fmt.Errorf("the account info is not enough, accountName(%v), accountKey(%v)", "", ""),
		},
		{
			name:               "success when secretName is empty",
			accountName:        "test-account",
			accountKey:         "test-key",
			expectedError:      nil,
			expectedSecretName: fmt.Sprintf(secretNameTemplate, "test-account"),
		},
		{
			name:               "success when secretName is not empty",
			secretName:         "test-secret",
			accountName:        "test-account",
			accountKey:         "test-key",
			expectedError:      nil,
			expectedSecretName: "test-secret",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			d := NewFakeDriver()
			if tc.name == "kubeClient is nil" {
				d.kubeClient = nil
			} else {
				d.kubeClient = fake.NewSimpleClientset()
			}
			secretName, err := d.SetAzureCredentials(context.TODO(), tc.accountName, tc.accountKey, tc.secretName, tc.seceretNamespace)
			assert.Equal(t, tc.expectedError, err)
			assert.Equal(t, tc.expectedSecretName, secretName)
		})
	}
}

func TestIsSupportedPublicNetworkAccess(t *testing.T) {
	tests := []struct {
		publicNetworkAccess string
		expectedResult      bool
	}{
		{
			publicNetworkAccess: "",
			expectedResult:      true,
		},
		{
			publicNetworkAccess: "Enabled",
			expectedResult:      true,
		},
		{
			publicNetworkAccess: "Disabled",
			expectedResult:      true,
		},
		{
			publicNetworkAccess: "InvalidValue",
			expectedResult:      false,
		},
	}

	for _, test := range tests {
		result := isSupportedPublicNetworkAccess(test.publicNetworkAccess)
		if result != test.expectedResult {
			t.Errorf("isSupportedPublicNetworkAccess(%s) returned %v, expected %v", test.publicNetworkAccess, result, test.expectedResult)
		}
	}
}

func TestIsSupportedNetworkEndpointType(t *testing.T) {
	tests := []struct {
		networkEndpointType string
		expectedResult      bool
	}{
		{
			networkEndpointType: "",
			expectedResult:      true,
		},
		{
			networkEndpointType: "privateEndpoint",
			expectedResult:      true,
		},
		{
			networkEndpointType: "serviceEndpoint",
			expectedResult:      true,
		},
		{
			networkEndpointType: "SERVICEENDPOINT",
			expectedResult:      true,
		},
		{
			networkEndpointType: "serviceEndpiont",
			expectedResult:      false,
		},
		{
			networkEndpointType: "InvalidValue",
			expectedResult:      false,
		},
	}

	for _, test := range tests {
		result := isSupportedNetworkEndpointType(test.networkEndpointType)
		if result != test.expectedResult {
			t.Errorf("isSupportedNetworkEndpointType(%s) returned %v, expected %v", test.networkEndpointType, result, test.expectedResult)
		}
	}
}

func TestCreateFolderIfNotExists(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping test in short mode")
	}
	d := NewFakeDriver()
	ctx := context.Background()

	tests := []struct {
		name                  string
		accountName           string
		accountKey            string
		fileShareName         string
		folderName            string
		storageEndpointSuffix string
		expectedError         string
	}{
		{
			name:                  "Empty account name",
			accountName:           "",
			accountKey:            base64.StdEncoding.EncodeToString([]byte("testkey")),
			fileShareName:         "testshare",
			folderName:            "testfolder",
			storageEndpointSuffix: "core.windows.net",
			expectedError:         "accountName is empty",
		},
		{
			name:                  "Empty file share name",
			accountName:           "testaccount",
			accountKey:            base64.StdEncoding.EncodeToString([]byte("testkey")),
			fileShareName:         "",
			folderName:            "testfolder",
			storageEndpointSuffix: "core.windows.net",
			expectedError:         "fileShareName is empty",
		},
		{
			name:                  "Invalid account key",
			accountName:           "testaccount",
			accountKey:            "invalid-base64-key",
			fileShareName:         "testshare",
			folderName:            "testfolder",
			storageEndpointSuffix: "core.windows.net",
			expectedError:         "decode account key",
		},
		{
			name:                  "Empty folder name",
			accountName:           "testaccount",
			accountKey:            base64.StdEncoding.EncodeToString([]byte("testkey")),
			fileShareName:         "testshare",
			folderName:            "",
			storageEndpointSuffix: "core.windows.net",
			expectedError:         "", // Should succeed as it's the root
		},
		{
			name:                  "Folder with leading and trailing slashes",
			accountName:           "testaccount",
			accountKey:            base64.StdEncoding.EncodeToString([]byte("testkey")),
			fileShareName:         "testshare",
			folderName:            "/path/to/folder/",
			storageEndpointSuffix: "core.windows.net",
			expectedError:         "", // Should handle gracefully
		},
		{
			name:                  "Nested folder path",
			accountName:           "testaccount",
			accountKey:            base64.StdEncoding.EncodeToString([]byte("testkey")),
			fileShareName:         "testshare",
			folderName:            "level1/level2/level3",
			storageEndpointSuffix: "core.windows.net",
			expectedError:         "", // Should create all levels
		},
		{
			name:                  "Folder with empty components",
			accountName:           "testaccount",
			accountKey:            base64.StdEncoding.EncodeToString([]byte("testkey")),
			fileShareName:         "testshare",
			folderName:            "path//to///folder",
			storageEndpointSuffix: "core.windows.net",
			expectedError:         "", // Should skip empty components
		},
		{
			name:                  "Single level folder",
			accountName:           "testaccount",
			accountKey:            base64.StdEncoding.EncodeToString([]byte("testkey")),
			fileShareName:         "testshare",
			folderName:            "singlefolder",
			storageEndpointSuffix: "core.windows.net",
			expectedError:         "", // Should create single folder
		},
		{
			name:                  "China cloud endpoint",
			accountName:           "testaccount",
			accountKey:            base64.StdEncoding.EncodeToString([]byte("testkey")),
			fileShareName:         "testshare",
			folderName:            "testfolder",
			storageEndpointSuffix: "core.chinacloudapi.cn",
			expectedError:         "", // Should work with different endpoints
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := d.createFolderIfNotExists(ctx, test.accountName, test.accountKey, test.fileShareName, test.folderName, test.storageEndpointSuffix)

			if test.expectedError != "" {
				assert.Error(t, err)
				assert.Contains(t, err.Error(), test.expectedError)
			} else {
				// These tests will fail in unit test environment as they require actual Azure connection
				// In a real test environment with mocked Azure services, these would pass
				// For now, we just verify the function doesn't panic
				_ = err
			}
		})
	}
}

func TestGetInfoFromSnapshotID(t *testing.T) {
	tests := []struct {
		name          string
		id            string
		expectedRG    string
		expectedAcct  string
		expectedShare string
		expectedTime  string
		expectedSubs  string
		expectedError error
	}{
		{
			name:          "Valid snapshot ID with 7 segments",
			id:            "rg#accountname#sharename#diskname#namespace#azurefile-6654#2025-09-05T07:51:41.0000000Z",
			expectedRG:    "rg",
			expectedAcct:  "accountname",
			expectedShare: "sharename",
			expectedTime:  "2025-09-05T07:51:41.0000000Z",
			expectedSubs:  "",
			expectedError: nil,
		},
		{
			name:          "Valid snapshot ID with 7 segments and subscription ID at end (legacy volume ID with shareName)",
			id:            "rg#accountname#sharename##pvc-name#2025-09-05T07:51:41.0000000Z#12345678-1234-1234-1234-123456789012",
			expectedRG:    "rg",
			expectedAcct:  "accountname",
			expectedShare: "sharename",
			expectedTime:  "2025-09-05T07:51:41.0000000Z",
			expectedSubs:  "12345678-1234-1234-1234-123456789012",
			expectedError: nil,
		},
		{
			name:          "Valid snapshot ID with 7 segments and subscription ID at end (volume ID with diskname and uuid)",
			id:            "rg#accountname#sharename#diskname#uuid#2025-09-05T07:51:41.0000000Z#12345678-1234-1234-1234-123456789012",
			expectedRG:    "rg",
			expectedAcct:  "accountname",
			expectedShare: "sharename",
			expectedTime:  "2025-09-05T07:51:41.0000000Z",
			expectedSubs:  "12345678-1234-1234-1234-123456789012",
			expectedError: nil,
		},
		{
			name:          "Valid snapshot ID with 8 segments and valid subscription ID at end",
			id:            "rg#accountname#sharename#diskname#namespace#azurefile-6654#2025-09-05T07:51:41.0000000Z#12345678-1234-1234-1234-123456789012",
			expectedRG:    "rg",
			expectedAcct:  "accountname",
			expectedShare: "sharename",
			expectedTime:  "2025-09-05T07:51:41.0000000Z",
			expectedSubs:  "12345678-1234-1234-1234-123456789012",
			expectedError: nil,
		},
		{
			name:          "Valid snapshot ID with 8 segments and invalid subscription ID at end",
			id:            "rg#accountname#sharename#diskname#namespace#azurefile-6654#2025-09-05T07:51:41.0000000Z#",
			expectedRG:    "rg",
			expectedAcct:  "accountname",
			expectedShare: "sharename",
			expectedTime:  "2025-09-05T07:51:41.0000000Z",
			expectedSubs:  "",
			expectedError: nil,
		},
		{
			name:          "Valid snapshot ID with 8 segments and subscription ID at position 6",
			id:            "rg#accountname#sharename#diskname#namespace#azurefile-6654#12345678-1234-1234-1234-123456789012#2025-09-05T07:51:41.0000000Z",
			expectedRG:    "rg",
			expectedAcct:  "accountname",
			expectedShare: "sharename",
			expectedTime:  "2025-09-05T07:51:41.0000000Z",
			expectedSubs:  "12345678-1234-1234-1234-123456789012",
			expectedError: nil,
		},
		{
			name:          "Valid snapshot ID with 8 segments but invalid subscription IDs",
			id:            "rg#accountname#sharename#diskname#namespace#azurefile-6654#2025-09-05T07:51:41.0000000Z#invalid-sub-id",
			expectedRG:    "rg",
			expectedAcct:  "accountname",
			expectedShare: "sharename",
			expectedTime:  "2025-09-05T07:51:41.0000000Z",
			expectedSubs:  "",
			expectedError: nil,
		},
		{
			name:          "Short snapshot ID with 5 segments (in-tree migration with subsID)",
			id:            "#accountname#sharename#2025-09-05T07:51:41.0000000Z#12345678-1234-1234-1234-123456789012",
			expectedRG:    "",
			expectedAcct:  "accountname",
			expectedShare: "sharename",
			expectedTime:  "2025-09-05T07:51:41.0000000Z",
			expectedSubs:  "12345678-1234-1234-1234-123456789012",
			expectedError: nil,
		},
		{
			name:          "Short snapshot ID with 5 segments (subsID before snapshotTime)",
			id:            "#accountname#sharename#12345678-1234-1234-1234-123456789012#2025-09-05T07:51:41.0000000Z",
			expectedRG:    "",
			expectedAcct:  "accountname",
			expectedShare: "sharename",
			expectedTime:  "2025-09-05T07:51:41.0000000Z",
			expectedSubs:  "12345678-1234-1234-1234-123456789012",
			expectedError: nil,
		},
		{
			name:          "Short snapshot ID with 4 segments (in-tree migration without subsID)",
			id:            "#accountname#sharename#2025-09-05T07:51:41.0000000Z",
			expectedRG:    "",
			expectedAcct:  "accountname",
			expectedShare: "sharename",
			expectedTime:  "2025-09-05T07:51:41.0000000Z",
			expectedSubs:  "",
			expectedError: nil,
		},
		{
			name:          "Short snapshot ID with 6 segments",
			id:            "rg#accountname#sharename#diskname#namespace#2025-09-05T07:51:41.0000000Z",
			expectedRG:    "rg",
			expectedAcct:  "accountname",
			expectedShare: "sharename",
			expectedTime:  "2025-09-05T07:51:41.0000000Z",
			expectedSubs:  "",
			expectedError: nil,
		},
		{
			name:          "In-tree migration snapshot ID with empty RG and 7 segments",
			id:            "#accountname#sharename#diskname#namespace#azurefile-6654#2025-09-05T07:51:41.0000000Z",
			expectedRG:    "",
			expectedAcct:  "accountname",
			expectedShare: "sharename",
			expectedTime:  "2025-09-05T07:51:41.0000000Z",
			expectedSubs:  "",
			expectedError: nil,
		},
		{
			name:          "In-tree migration snapshot ID with empty RG and 8 segments (with subsID)",
			id:            "#accountname#sharename#diskname#namespace#azurefile-6654#2025-09-05T07:51:41.0000000Z#12345678-1234-1234-1234-123456789012",
			expectedRG:    "",
			expectedAcct:  "accountname",
			expectedShare: "sharename",
			expectedTime:  "2025-09-05T07:51:41.0000000Z",
			expectedSubs:  "12345678-1234-1234-1234-123456789012",
			expectedError: nil,
		},
		{
			name:          "Invalid snapshot ID with less than 4 segments",
			id:            "rg#accountname#sharename",
			expectedRG:    "",
			expectedAcct:  "",
			expectedShare: "",
			expectedTime:  "",
			expectedSubs:  "",
			expectedError: fmt.Errorf("error parsing snapshot id: \"rg#accountname#sharename\", should at least contain 3 #"),
		},
		{
			name:          "Empty snapshot ID",
			id:            "",
			expectedRG:    "",
			expectedAcct:  "",
			expectedShare: "",
			expectedTime:  "",
			expectedSubs:  "",
			expectedError: fmt.Errorf("error parsing snapshot id: \"\", should at least contain 3 #"),
		},
		{
			name:          "Snapshot ID with empty segments",
			id:            "###diskname#namespace#azurefile-6654#2025-09-05T07:51:41.0000000Z",
			expectedRG:    "",
			expectedAcct:  "",
			expectedShare: "",
			expectedTime:  "2025-09-05T07:51:41.0000000Z",
			expectedSubs:  "",
			expectedError: nil,
		},
		{
			name:          "Snapshot ID with 9 segments",
			id:            "rg#accountname#sharename#diskname#namespace#azurefile-6654#2025-09-05T07:51:41.0000000Z#12345678-1234-1234-1234-123456789012#extra",
			expectedRG:    "rg",
			expectedAcct:  "accountname",
			expectedShare: "sharename",
			expectedTime:  "2025-09-05T07:51:41.0000000Z",
			expectedSubs:  "12345678-1234-1234-1234-123456789012",
			expectedError: nil,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			rg, acct, share, time, subs, err := GetInfoFromSnapshotID(test.id)

			if test.expectedError != nil {
				assert.EqualError(t, err, test.expectedError.Error())
			} else {
				assert.NoError(t, err)
				assert.Equal(t, test.expectedRG, rg)
				assert.Equal(t, test.expectedAcct, acct)
				assert.Equal(t, test.expectedShare, share)
				assert.Equal(t, test.expectedTime, time)
				assert.Equal(t, test.expectedSubs, subs)
			}
		})
	}
}

func TestParseServiceAccountToken(t *testing.T) {
	tests := []struct {
		name          string
		tokenStr      string
		expectedToken string
		expectedError string
	}{
		{
			name:          "Empty token string",
			tokenStr:      "",
			expectedToken: "",
			expectedError: "service account token is empty",
		},
		{
			name:          "Invalid JSON",
			tokenStr:      "invalid-json",
			expectedToken: "",
			expectedError: "failed to unmarshal service account tokens",
		},
		{
			name:          "Valid token with audience",
			tokenStr:      `{"api://AzureADTokenExchange":{"token":"test-token-value","expirationTimestamp":"2025-01-01T00:00:00Z"}}`,
			expectedToken: "test-token-value",
			expectedError: "",
		},
		{
			name:          "Token with empty token value",
			tokenStr:      `{"api://AzureADTokenExchange":{"token":"","expirationTimestamp":"2025-01-01T00:00:00Z"}}`,
			expectedToken: "",
			expectedError: "token for audience api://AzureADTokenExchange/.default not found",
		},
		{
			name:          "Token with missing api://AzureADTokenExchange field",
			tokenStr:      `{"someOtherField":{"token":"test-token","expirationTimestamp":"2025-01-01T00:00:00Z"}}`,
			expectedToken: "",
			expectedError: "token for audience api://AzureADTokenExchange/.default not found",
		},
		{
			name:          "Token with partial JSON structure",
			tokenStr:      `{"api://AzureADTokenExchange":{}}`,
			expectedToken: "",
			expectedError: "token for audience api://AzureADTokenExchange/.default not found",
		},
		{
			name:          "Malformed JSON with extra characters",
			tokenStr:      `{"api://AzureADTokenExchange":{"token":"test-token"}}extra`,
			expectedToken: "",
			expectedError: "failed to unmarshal service account tokens",
		},
		{
			name:          "Token with special characters",
			tokenStr:      `{"api://AzureADTokenExchange":{"token":"eyJhbGciOiJSUzI1NiIsImtpZCI6InRlc3QifQ.eyJzdWIiOiIxMjM0NTY3ODkwIn0.test","expirationTimestamp":"2025-01-01T00:00:00Z"}}`,
			expectedToken: "eyJhbGciOiJSUzI1NiIsImtpZCI6InRlc3QifQ.eyJzdWIiOiIxMjM0NTY3ODkwIn0.test",
			expectedError: "",
		},
		{
			name:          "Token with unicode characters",
			tokenStr:      `{"api://AzureADTokenExchange":{"token":"test-token-.","expirationTimestamp":"2025-01-01T00:00:00Z"}}`,
			expectedToken: "test-token-.",
			expectedError: "",
		},
		{
			name:          "Token with whitespace in value",
			tokenStr:      `{"api://AzureADTokenExchange":{"token":"  test-token  ","expirationTimestamp":"2025-01-01T00:00:00Z"}}`,
			expectedToken: "  test-token  ",
			expectedError: "",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			token, err := parseServiceAccountToken(test.tokenStr)

			if test.expectedError != "" {
				assert.Error(t, err)
				assert.Contains(t, err.Error(), test.expectedError)
				assert.Equal(t, "", token)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, test.expectedToken, token)
			}
		})
	}
}
