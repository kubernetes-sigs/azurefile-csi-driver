/*
Copyright 2020 The Kubernetes Authors.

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
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	volume "github.com/kata-containers/kata-containers/src/runtime/pkg/direct-volume"
	"github.com/stretchr/testify/assert"
	"go.uber.org/mock/gomock"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	clientset "k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	testingclient "k8s.io/client-go/testing"
	"k8s.io/klog/v2"
	mount "k8s.io/mount-utils"
	"k8s.io/utils/exec"
	testingexec "k8s.io/utils/exec/testing"
	mount_azurefile "sigs.k8s.io/azurefile-csi-driver/pkg/azurefile-proxy/pb"
	"sigs.k8s.io/azurefile-csi-driver/test/utils/testutil"
	"sigs.k8s.io/cloud-provider-azure/pkg/azclient"
	"sigs.k8s.io/cloud-provider-azure/pkg/azclient/accountclient/mock_accountclient"
	"sigs.k8s.io/cloud-provider-azure/pkg/azclient/mock_azclient"
	"sigs.k8s.io/cloud-provider-azure/pkg/provider/storage"
)

const (
	sourceTest = "./source_test"
	targetTest = "./target_test"
)

type ExecArgs struct {
	command string
	args    []string
	output  string
	err     error
}

type fakeProxyMountServer struct {
	mount_azurefile.UnimplementedMountServiceServer
	lastMountOptions     []string
	validateMountOptions func(mountOptions []string) bool
}

func (s *fakeProxyMountServer) MountAzureFile(_ context.Context, req *mount_azurefile.MountAzureFileRequest) (*mount_azurefile.MountAzureFileResponse, error) {
	if s.validateMountOptions != nil && !s.validateMountOptions(req.GetMountOptions()) {
		return nil, errors.New("mount options validation failed")
	}
	s.lastMountOptions = append([]string{}, req.GetMountOptions()...)
	return &mount_azurefile.MountAzureFileResponse{}, nil
}

func matchFlakyWindowsError(mainError error, substr string) bool {
	var errorMessage string
	if mainError == nil {
		errorMessage = ""
	} else {
		errorMessage = mainError.Error()
	}

	return strings.Contains(errorMessage, substr)
}

func TestNodeGetInfo(t *testing.T) {
	d := NewFakeDriver()

	// Test valid request
	req := csi.NodeGetInfoRequest{}
	resp, err := d.NodeGetInfo(context.Background(), &req)
	assert.NoError(t, err)
	assert.Equal(t, resp.GetNodeId(), fakeNodeID)
}

func TestNodeGetCapabilities(t *testing.T) {
	d := NewFakeDriver()
	capType := &csi.NodeServiceCapability_Rpc{
		Rpc: &csi.NodeServiceCapability_RPC{
			Type: csi.NodeServiceCapability_RPC_STAGE_UNSTAGE_VOLUME,
		},
	}
	capVolumeStats := &csi.NodeServiceCapability_Rpc{
		Rpc: &csi.NodeServiceCapability_RPC{
			Type: csi.NodeServiceCapability_RPC_GET_VOLUME_STATS,
		},
	}

	capVolumeMountGroup := &csi.NodeServiceCapability_Rpc{
		Rpc: &csi.NodeServiceCapability_RPC{
			Type: csi.NodeServiceCapability_RPC_VOLUME_MOUNT_GROUP,
		},
	}
	capList := []*csi.NodeServiceCapability{
		{Type: capType},
		{Type: capVolumeStats},
		{Type: capVolumeMountGroup},
	}
	d.NSCap = capList
	// Test valid request
	req := csi.NodeGetCapabilitiesRequest{}
	resp, err := d.NodeGetCapabilities(context.Background(), &req)
	assert.NotNil(t, resp)
	assert.Equal(t, resp.Capabilities[0].GetType(), capType)
	assert.Equal(t, resp.Capabilities[1].GetType(), capVolumeStats)
	assert.Equal(t, resp.Capabilities[2].GetType(), capVolumeMountGroup)
	assert.NoError(t, err)
}

func mockGetRuntimeClassForPod(_ context.Context, _ clientset.Interface, _, _ string) (string, error) {
	return "mockRuntimeClass", nil
}

func mockIsConfidentialRuntimeClass(_ context.Context, _ clientset.Interface, _ string, _ string) (bool, error) {
	return true, nil
}

func TestNodePublishVolume(t *testing.T) {
	d := NewFakeDriver()
	d.cloud = &storage.AccountRepo{}
	volumeCap := csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER}
	var (
		errorMountSource     = testutil.GetWorkDirPath("error_mount_source", t)
		alreadyMountedTarget = testutil.GetWorkDirPath("false_is_likely_exist_target", t)
		azureFile            = testutil.GetWorkDirPath("azure.go", t)

		sourceTest = testutil.GetWorkDirPath("source_test", t)
		targetTest = testutil.GetWorkDirPath("target_test", t)
	)

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	mockDirectVolume := NewMockDirectVolume(ctrl)
	getRuntimeClassForPodFunc = mockGetRuntimeClassForPod
	isConfidentialRuntimeClassFunc = mockIsConfidentialRuntimeClass
	d.isKataNode = false

	tests := []struct {
		desc        string
		setup       func()
		req         *csi.NodePublishVolumeRequest
		expectedErr testutil.TestError
		cleanup     func()
	}{
		{
			desc: "[Error] Volume capabilities missing",
			req:  &csi.NodePublishVolumeRequest{},
			expectedErr: testutil.TestError{
				DefaultError: status.Error(codes.InvalidArgument, "Volume capability missing in request"),
			},
		},
		{
			desc: "[Error] Volume ID missing",
			req:  &csi.NodePublishVolumeRequest{VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap}},
			expectedErr: testutil.TestError{
				DefaultError: status.Error(codes.InvalidArgument, "Volume ID missing in request"),
			},
		},
		{
			desc: "[Error] Target path missing",
			req: &csi.NodePublishVolumeRequest{VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId: "vol_1"},
			expectedErr: testutil.TestError{
				DefaultError: status.Error(codes.InvalidArgument, "Target path not provided"),
			},
		},
		{
			desc: "[Error] Stage target path missing",
			req: &csi.NodePublishVolumeRequest{VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:   "vol_1",
				TargetPath: targetTest},
			expectedErr: testutil.TestError{
				DefaultError: status.Error(codes.InvalidArgument, "Staging target not provided"),
			},
		},
		{
			desc: "[Error] Not a directory",
			req: &csi.NodePublishVolumeRequest{VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:          "vol_1",
				TargetPath:        azureFile,
				StagingTargetPath: sourceTest,
				Readonly:          true},
			expectedErr: testutil.TestError{
				DefaultError: status.Errorf(codes.Internal, "Could not mount target %s: mkdir %s: not a directory", azureFile, azureFile),
				WindowsError: status.Errorf(codes.Internal, "Could not mount target %v: mkdir %s: The system cannot find the path specified.", azureFile, azureFile),
			},
		},
		{
			desc: "[Error] Mount error mocked by Mount",
			req: &csi.NodePublishVolumeRequest{VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:          "vol_1",
				TargetPath:        targetTest,
				StagingTargetPath: errorMountSource,
				Readonly:          true},
			expectedErr: testutil.TestError{
				DefaultError: status.Errorf(codes.Internal, "Could not mount %s at %s: fake Mount: source error", errorMountSource, targetTest),
			},
		},
		{
			desc: "[Error] Failed to get account for Ephemeral Volumes",
			req: &csi.NodePublishVolumeRequest{VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:          "testrg#testAccount#testFileShare#testuuid",
				TargetPath:        targetTest,
				StagingTargetPath: sourceTest,
				Readonly:          true,
				VolumeContext:     map[string]string{ephemeralField: "true"},
			},
			expectedErr: testutil.TestError{
				DefaultError: status.Error(codes.InvalidArgument, fmt.Sprintf("failed to get account name from %s", "testrg#testAccount#testFileShare#testuuid")),
			},
		},
		{
			desc: "[Error] Ephemeral volume with mountWithManagedIdentity should return error",
			req: &csi.NodePublishVolumeRequest{VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:   "csi-94637b24200724b604b0e2c92e0fcdfabb0e109f656857c5a3c9585777c8ed83",
				TargetPath: targetTest,
				Readonly:   true,
				VolumeContext: map[string]string{
					ephemeralField:                "true",
					storageAccountField:           "teststorageaccount",
					shareNameField:                "testshare",
					mountWithManagedIdentityField: "true",
					clientIDField:                 "test-client-id-1234",
				},
			},
			expectedErr: testutil.TestError{
				DefaultError: status.Error(codes.InvalidArgument, fmt.Sprintf("mountWithManagedIdentity cannot be used for ephemeral volumes, please use either %s or secret based authentication", mountWithWITokenField)),
				WindowsError: status.Error(codes.InvalidArgument, fmt.Sprintf("mountWithManagedIdentity cannot be used for ephemeral volumes, please use either %s or secret based authentication", mountWithWITokenField)),
			},
		},
		{
			desc: "[Error] Ephemeral volume with mountWithOAuthToken should return error",
			req: &csi.NodePublishVolumeRequest{VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:   "csi-94637b24200724b604b0e2c92e0fcdfabb0e109f656857c5a3c9585777c8ed85",
				TargetPath: targetTest,
				Readonly:   true,
				VolumeContext: map[string]string{
					ephemeralField:           "true",
					storageAccountField:      "teststorageaccount",
					shareNameField:           "testshare",
					mountWithOAuthTokenField: "true",
				},
			},
			expectedErr: testutil.TestError{
				DefaultError: status.Error(codes.InvalidArgument, "mountWithOAuthToken cannot be used for ephemeral volumes, please use secret based authentication"),
				WindowsError: status.Error(codes.InvalidArgument, "mountWithOAuthToken cannot be used for ephemeral volumes, please use secret based authentication"),
			},
		},
		{
			desc: "[Error] Ephemeral volume with mountWithOAuthToken and clientID should fail",
			req: &csi.NodePublishVolumeRequest{VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:   "csi-94637b24200724b604b0e2c92e0fcdfabb0e109f656857c5a3c9585777c8e449",
				TargetPath: targetTest,
				Readonly:   true,
				VolumeContext: map[string]string{
					ephemeralField:           "true",
					storageAccountField:      "teststorageaccount",
					shareNameField:           "testshare",
					mountWithOAuthTokenField: "true",
					clientIDField:            "branch-trigger",
					serviceAccountTokenField: "fake-token",
				},
			},
			expectedErr: testutil.TestError{
				DefaultError: status.Error(codes.InvalidArgument, "mountWithOAuthToken cannot be used for ephemeral volumes, please use secret based authentication"),
				WindowsError: status.Error(codes.InvalidArgument, "mountWithOAuthToken cannot be used for ephemeral volumes, please use secret based authentication"),
			},
		},
		{
			desc: "[Error] Ephemeral volume with case-colliding secretNamespace keys should fail",
			req: &csi.NodePublishVolumeRequest{VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:   "csi-94637b24200724b604b0e2c92e0fcdfabb0e109f656857c5a3c9585777c8e446",
				TargetPath: targetTest,
				Readonly:   true,
				VolumeContext: map[string]string{
					ephemeralField:    "true",
					shareNameField:    "testshare",
					"secretNamespace": "namespace",
					"SecretNamespace": "namespace-other",
					podNamespaceField: "namespace",
				},
			},
			expectedErr: testutil.TestError{
				DefaultError: status.Error(codes.InvalidArgument, "ephemeral volume request contains case-colliding volume attribute keys that normalize to \"secretnamespace, secretnamespace\""),
				WindowsError: status.Error(codes.InvalidArgument, "ephemeral volume request contains case-colliding volume attribute keys that normalize to \"secretnamespace, secretnamespace\""),
			},
		},
		{
			desc: "[Error] Ephemeral volume with case-colliding mountWithManagedIdentity keys should fail",
			req: &csi.NodePublishVolumeRequest{VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:   "csi-94637b24200724b604b0e2c92e0fcdfabb0e109f656857c5a3c9585777c8e372",
				TargetPath: targetTest,
				Readonly:   true,
				VolumeContext: map[string]string{
					ephemeralField:             "true",
					shareNameField:             "testshare",
					"mountwithmanagedidentity": "false",
					"MOUNTWITHMANAGEDIDENTITY": "true",
				},
			},
			expectedErr: testutil.TestError{
				DefaultError: status.Error(codes.InvalidArgument, "ephemeral volume request contains case-colliding volume attribute keys that normalize to \"mountwithmanagedidentity, mountwithmanagedidentity\""),
				WindowsError: status.Error(codes.InvalidArgument, "ephemeral volume request contains case-colliding volume attribute keys that normalize to \"mountwithmanagedidentity, mountwithmanagedidentity\""),
			},
		},
		{
			desc: "[Error] Ephemeral volume with diskName should fail",
			req: &csi.NodePublishVolumeRequest{VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:   "csi-94637b24200724b604b0e2c92e0fcdfabb0e109f656857c5a3c9585777c8e441",
				TargetPath: targetTest,
				Readonly:   true,
				VolumeContext: map[string]string{
					ephemeralField:  "true",
					shareNameField:  "testshare",
					serverNameField: "test_servername",
					diskNameField:   "disk.vhd",
				},
			},
			expectedErr: testutil.TestError{
				DefaultError: status.Error(codes.InvalidArgument, "VHD disk feature (diskName or disk fsType) is not supported for ephemeral volumes"),
				WindowsError: status.Error(codes.InvalidArgument, "VHD disk feature (diskName or disk fsType) is not supported for ephemeral volumes"),
			},
		},
		{
			desc: "[Error] Ephemeral volume with disk fsType should fail",
			req: &csi.NodePublishVolumeRequest{VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:   "csi-94637b24200724b604b0e2c92e0fcdfabb0e109f656857c5a3c9585777c8e442",
				TargetPath: targetTest,
				Readonly:   true,
				VolumeContext: map[string]string{
					ephemeralField:  "true",
					shareNameField:  "testshare",
					serverNameField: "test_servername",
					fsTypeField:     "ext4",
				},
			},
			expectedErr: testutil.TestError{
				DefaultError: status.Error(codes.InvalidArgument, "VHD disk feature (diskName or disk fsType) is not supported for ephemeral volumes"),
				WindowsError: status.Error(codes.InvalidArgument, "VHD disk feature (diskName or disk fsType) is not supported for ephemeral volumes"),
			},
		},
		{
			desc: "[Error] Ephemeral volume with bind mount option should fail",
			req: &csi.NodePublishVolumeRequest{VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:   "csi-94637b24200724b604b0e2c92e0fcdfabb0e109f656857c5a3c9585777c8e445",
				TargetPath: targetTest,
				Readonly:   true,
				VolumeContext: map[string]string{
					ephemeralField:    "true",
					shareNameField:    "testshare",
					serverNameField:   "test_servername",
					mountOptionsField: "dir_mode=0777,bind",
				},
			},
			expectedErr: testutil.TestError{
				DefaultError: status.Error(codes.InvalidArgument, "mount option \"bind\" is not supported for ephemeral volumes"),
				WindowsError: status.Error(codes.InvalidArgument, "mount option \"bind\" is not supported for ephemeral volumes"),
			},
		},
		{
			desc: "[Error] Ephemeral volume should reject destination override in mountOptions",
			req: &csi.NodePublishVolumeRequest{
				VolumeCapability:  &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:          "csi-inline-destination-override",
				TargetPath:        targetTest,
				StagingTargetPath: sourceTest,
				VolumeContext: map[string]string{
					ephemeralField:    "true",
					shareNameField:    "testshare",
					serverNameField:   "testaccount.file.core.windows.net",
					mountOptionsField: "nosharesock,addr=203.0.113.10",
				},
			},
			expectedErr: testutil.TestError{
				DefaultError: status.Error(codes.InvalidArgument, `mount option "addr" is not supported for ephemeral volumes`),
				WindowsError: status.Error(codes.InvalidArgument, `mount option "addr" is not supported for ephemeral volumes`),
			},
		},
		{
			desc: "[Error] Ephemeral volume should reject packed authentication override in mount flags",
			req: &csi.NodePublishVolumeRequest{
				VolumeCapability: &csi.VolumeCapability{
					AccessMode: &volumeCap,
					AccessType: &csi.VolumeCapability_Mount{
						Mount: &csi.VolumeCapability_MountVolume{
							MountFlags: []string{"nosharesock,sec=krb5"},
						},
					},
				},
				VolumeId:          "csi-inline-authentication-override",
				TargetPath:        targetTest,
				StagingTargetPath: sourceTest,
				VolumeContext: map[string]string{
					ephemeralField:  "true",
					shareNameField:  "testshare",
					serverNameField: "testaccount.file.core.windows.net",
				},
			},
			expectedErr: testutil.TestError{
				DefaultError: status.Error(codes.InvalidArgument, `mount option "sec" is not supported for ephemeral volumes`),
				WindowsError: status.Error(codes.InvalidArgument, `mount option "sec" is not supported for ephemeral volumes`),
			},
		},
		{
			// Regression guard: an ephemeral request that also carries serviceAccountToken+clientID
			// must still go through inline-mount-option validation. Ensures denied mount options
			// cannot be smuggled in via an ephemeral request that would otherwise be routed
			// through the token+clientID code path.
			desc: "[Error] Ephemeral volume with serviceAccountToken+clientID must still validate denied mount options",
			req: &csi.NodePublishVolumeRequest{VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:   "csi-inline-denied-token-clientid",
				TargetPath: targetTest,
				Readonly:   true,
				VolumeContext: map[string]string{
					ephemeralField:           "true",
					shareNameField:           "testshare",
					serverNameField:          "testaccount.file.core.windows.net",
					serviceAccountTokenField: "fake-token",
					clientIDField:            "test-client-id",
					mountOptionsField:        "nosharesock,bind",
				},
			},
			expectedErr: testutil.TestError{
				DefaultError: status.Error(codes.InvalidArgument, `mount option "bind" is not supported for ephemeral volumes`),
				WindowsError: status.Error(codes.InvalidArgument, `mount option "bind" is not supported for ephemeral volumes`),
			},
		},
		{
			desc: "[Error] Ephemeral volume with mountWithWIToken should preserve storageAccount",
			req: &csi.NodePublishVolumeRequest{VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:   "csi-94637b24200724b604b0e2c92e0fcdfabb0e109f656857c5a3c9585777c8ed84",
				TargetPath: targetTest,
				Readonly:   true,
				VolumeContext: map[string]string{
					ephemeralField:           "true",
					storageAccountField:      "teststorageaccount",
					shareNameField:           "testshare",
					mountWithWITokenField:    "true",
					serviceAccountTokenField: "fake-token",
				},
			},
			expectedErr: testutil.TestError{
				DefaultError: status.Errorf(codes.InvalidArgument, "GetAccountInfo(csi-94637b24200724b604b0e2c92e0fcdfabb0e109f656857c5a3c9585777c8ed84) failed with error: clientID is empty for workload identity auth"),
				WindowsError: status.Errorf(codes.InvalidArgument, "GetAccountInfo(csi-94637b24200724b604b0e2c92e0fcdfabb0e109f656857c5a3c9585777c8ed84) failed with error: clientID is empty for workload identity auth"),
			},
		},
		{
			// Regression guard for the inline clientID workload-identity mount: an ephemeral
			// volume authenticating with workload identity via clientID (without
			// mountWithWorkloadIdentityToken=true) must be classified as workload identity so
			// its storageAccount is NOT blanked.
			desc: "[Error] Ephemeral volume with clientID workload identity skips secret authz and preserves storageAccount",
			req: &csi.NodePublishVolumeRequest{VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:          "csi-inline-clientid-wi",
				TargetPath:        targetTest,
				StagingTargetPath: sourceTest,
				Readonly:          true,
				VolumeContext: map[string]string{
					ephemeralField:           "true",
					storageAccountField:      "teststorageaccount",
					shareNameField:           "testshare",
					clientIDField:            "test-client-id-1234",
					serviceAccountTokenField: "fake-token",
					secretNameField:          "test-secret",
				},
			},
			setup:   func() { d.inlineVolumeSecretAuthz = inlineVolumeSecretAuthzEnforce },
			cleanup: func() { d.inlineVolumeSecretAuthz = inlineVolumeSecretAuthzOff },
			expectedErr: testutil.TestError{
				DefaultError: status.Errorf(codes.InvalidArgument, "GetAccountInfo(csi-inline-clientid-wi) failed with error: failed to create client assertion credential, error: invalid tenantID. You can locate your tenantID by following the instructions listed here: https://learn.microsoft.com/partner-center/find-ids-and-domain-names"),
				WindowsError: status.Errorf(codes.InvalidArgument, "GetAccountInfo(csi-inline-clientid-wi) failed with error: failed to create client assertion credential, error: invalid tenantID. You can locate your tenantID by following the instructions listed here: https://learn.microsoft.com/partner-center/find-ids-and-domain-names"),
			},
		},
		{
			// Complements the clientID case above: an ephemeral volume WITHOUT clientID is still
			// key-based, so its storageAccount is blanked and the inline-Secret SAR must still be
			// enforced. This guards against over-broadening the workload-identity classification.
			desc: "[Error] Ephemeral secret-based volume (no clientID) still enforces inline secret authz",
			req: &csi.NodePublishVolumeRequest{VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:          "csi-inline-secret-based",
				TargetPath:        targetTest,
				StagingTargetPath: sourceTest,
				Readonly:          true,
				VolumeContext: map[string]string{
					ephemeralField:      "true",
					storageAccountField: "teststorageaccount",
					shareNameField:      "testshare",
					secretNameField:     "test-secret",
				},
			},
			setup:   func() { d.inlineVolumeSecretAuthz = inlineVolumeSecretAuthzEnforce },
			cleanup: func() { d.inlineVolumeSecretAuthz = inlineVolumeSecretAuthzOff },
			expectedErr: testutil.TestError{
				DefaultError: status.Error(codes.PermissionDenied, "inline volume Secret default/test-secret: kube client or pod identity (podInfoOnMount) unavailable"),
				WindowsError: status.Error(codes.PermissionDenied, "inline volume Secret default/test-secret: kube client or pod identity (podInfoOnMount) unavailable"),
			},
		},
		{
			desc: "[Success] Republish for clientID-only mount already mounted skips NodeStageVolume",
			req: &csi.NodePublishVolumeRequest{VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:          "csi-clientid-republish-already-mounted",
				TargetPath:        alreadyMountedTarget,
				StagingTargetPath: sourceTest,
				Readonly:          true,
				VolumeContext: map[string]string{
					storageAccountField:      "teststorageaccount",
					shareNameField:           "testshare",
					clientIDField:            "test-client-id-1234",
					serviceAccountTokenField: "fake-token",
				},
			},
			expectedErr: testutil.TestError{},
		},
		{
			desc: "[Success] Republish for ephemeral clientID-based mount already mounted skips NodeStageVolume",
			req: &csi.NodePublishVolumeRequest{VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:          "csi-ephemeral-clientid-republish-already-mounted",
				TargetPath:        alreadyMountedTarget,
				StagingTargetPath: sourceTest,
				Readonly:          true,
				VolumeContext: map[string]string{
					ephemeralField:      "true",
					storageAccountField: "teststorageaccount",
					shareNameField:      "testshare",
					clientIDField:       "test-client-id-1234",
				},
			},
			expectedErr: testutil.TestError{},
		},
		{
			desc: "[Error] Republish for mountWithWIToken already mounted should still refresh credentials (do not skip NodeStageVolume)",
			req: &csi.NodePublishVolumeRequest{VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:          "csi-witoken-republish-already-mounted",
				TargetPath:        alreadyMountedTarget,
				StagingTargetPath: sourceTest,
				Readonly:          true,
				VolumeContext: map[string]string{
					storageAccountField:      "teststorageaccount",
					shareNameField:           "testshare",
					mountWithWITokenField:    "true",
					serviceAccountTokenField: "fake-token",
				},
			},
			expectedErr: testutil.TestError{
				DefaultError: status.Errorf(codes.InvalidArgument, "GetAccountInfo(csi-witoken-republish-already-mounted) failed with error: clientID is empty for workload identity auth"),
				WindowsError: status.Errorf(codes.InvalidArgument, "GetAccountInfo(csi-witoken-republish-already-mounted) failed with error: clientID is empty for workload identity auth"),
			},
		},
		{
			desc: "[Success] Regular volume mounting with mountWithManagedIdentity should succeed",
			req: &csi.NodePublishVolumeRequest{VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:          "vol_1",
				TargetPath:        targetTest,
				StagingTargetPath: sourceTest,
				VolumeContext: map[string]string{
					mountWithManagedIdentityField: "true",
				},
			},
			expectedErr: testutil.TestError{},
		},
		{
			desc: "[Success] Valid request read only",
			req: &csi.NodePublishVolumeRequest{VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:          "vol_1",
				TargetPath:        targetTest,
				StagingTargetPath: sourceTest,
				Readonly:          true,
				VolumeContext:     map[string]string{mountPermissionsField: "0755"},
			},
			expectedErr: testutil.TestError{},
		},
		{
			desc: "[Success] Valid request already mounted",
			req: &csi.NodePublishVolumeRequest{VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:          "vol_1",
				TargetPath:        alreadyMountedTarget,
				StagingTargetPath: sourceTest,
				Readonly:          true},
			expectedErr: testutil.TestError{},
		},
		{
			desc: "[Success] Valid request",
			req: &csi.NodePublishVolumeRequest{VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:          "vol_1",
				TargetPath:        targetTest,
				StagingTargetPath: sourceTest,
				Readonly:          true},
			expectedErr: testutil.TestError{},
		},
		{
			desc: "[Error] invalid mountPermissions",
			req: &csi.NodePublishVolumeRequest{VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:          "vol_1",
				TargetPath:        targetTest,
				StagingTargetPath: sourceTest,
				VolumeContext:     map[string]string{mountPermissionsField: "07ab"},
			},
			expectedErr: testutil.TestError{
				DefaultError: status.Error(codes.InvalidArgument, fmt.Sprintf("invalid mountPermissions %s", "07ab")),
			},
		},
		{
			desc: "[Success] Valid request with Kata CC Mount enabled",
			req: &csi.NodePublishVolumeRequest{VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:          "vol_1",
				TargetPath:        targetTest,
				StagingTargetPath: sourceTest,
				Readonly:          true,
				VolumeContext:     map[string]string{mountPermissionsField: "0755", podNameField: "testPod", podNamespaceField: "testNamespace"},
			},
			setup: func() {
				d.isKataNode = true
				d.directVolume = mockDirectVolume
				mockDirectVolume.EXPECT().VolumeMountInfo(sourceTest).Return(&volume.MountInfo{}, nil)
				mockDirectVolume.EXPECT().Add(targetTest, gomock.Any()).Return(nil)
			},
			cleanup: func() {
			},
		},
		{
			desc: "[Error] mountWithOAuthToken with missing secretName",
			req: &csi.NodePublishVolumeRequest{VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:          "vol_1",
				TargetPath:        targetTest,
				StagingTargetPath: sourceTest,
				VolumeContext: map[string]string{
					mountWithOAuthTokenField: "true",
				},
			},
			expectedErr: testutil.TestError{
				DefaultError: status.Errorf(codes.InvalidArgument, "NodePublishVolume: secretName is required when %s is true", mountWithOAuthTokenField),
			},
		},
		{
			desc: "[Error] mountWithOAuthToken with server but secret fetch fails",
			req: &csi.NodePublishVolumeRequest{VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap},
				VolumeId:          "vol_1",
				TargetPath:        targetTest,
				StagingTargetPath: sourceTest,
				VolumeContext: map[string]string{
					mountWithOAuthTokenField: "true",
					serverNameField:          "testaccount.file.core.windows.net",
					secretNameField:          "test-secret",
				},
			},
			expectedErr: testutil.TestError{
				DefaultError: status.Errorf(codes.Internal, "NodePublishVolume: failed to get secret %s/%s: %v", "default", "test-secret", fmt.Errorf("could not get credentials from secret(%s): KubeClient is nil", "test-secret")),
			},
			setup: func() {
				d.kubeClient = nil
			},
		},
	}

	// Setup
	_ = makeDir(alreadyMountedTarget, 0755)
	mounter, err := NewFakeMounter()
	if err != nil {
		t.Fatalf("failed to get fake mounter: %v", err)
	}
	if runtime.GOOS != "windows" {
		mounter.Exec = &testingexec.FakeExec{ExactOrder: true}
	}
	d.mounter = mounter

	for _, test := range tests {
		if test.setup != nil {
			test.setup()
		}
		_, err := d.NodePublishVolume(context.Background(), test.req)
		if !testutil.AssertError(err, &test.expectedErr) {
			t.Errorf("test case: %s, \nUnexpected error: %v\nExpected error: %v", test.desc, err, test.expectedErr.GetExpectedError())
		}
		if test.cleanup != nil {
			test.cleanup()
		}
	}

	// Clean up
	err = os.RemoveAll(targetTest)
	assert.NoError(t, err)
	err = os.RemoveAll(alreadyMountedTarget)
	assert.NoError(t, err)
}

func TestNodePublishVolumeInlineSecretNamespace(t *testing.T) {
	for _, test := range []struct {
		key                      string
		expectedErrShouldContain string
		expectedSecretReadCount  int
	}{
		{
			key:                      "",
			expectedErrShouldContain: "not found",
			expectedSecretReadCount:  1,
		},
		{
			key:                      secretNamespaceField,
			expectedErrShouldContain: "not found",
			expectedSecretReadCount:  1,
		},
		{
			key:                      "SecretNamespace",
			expectedErrShouldContain: "not found",
			expectedSecretReadCount:  1,
		},
		{
			key:                      "\u017fecretNamespace",
			expectedErrShouldContain: "contains non-ASCII volume attribute",
			expectedSecretReadCount:  0,
		},
	} {
		for _, mode := range []string{inlineVolumeSecretAuthzOff, inlineVolumeSecretAuthzEnforce} {
			t.Run(test.key+"/"+mode, func(t *testing.T) {
				const podNS = "app-ns"
				const secretName = "azure-secret"
				d := NewFakeDriver()
				d.cloud = &storage.AccountRepo{}
				d.mounter = &mount.SafeFormatAndMount{Interface: mount.NewFakeMounter(nil)}
				d.inlineVolumeSecretAuthz = mode
				client := fake.NewSimpleClientset(&corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{Name: "app-pod", Namespace: podNS},
					Spec:       corev1.PodSpec{ServiceAccountName: "app-sa"},
				})
				client.PrependReactor("create", "subjectaccessreviews", func(action testingclient.Action) (bool, k8sruntime.Object, error) {
					sar := action.(testingclient.CreateAction).GetObject().(*authorizationv1.SubjectAccessReview)
					assert.Equal(t, podNS, sar.Spec.ResourceAttributes.Namespace)
					assert.Equal(t, secretName, sar.Spec.ResourceAttributes.Name)
					sar.Status.Allowed = true
					return true, sar, nil
				})
				d.kubeClient = client
				volumeContext := map[string]string{
					ephemeralField:    trueValue,
					podNameField:      "app-pod",
					podNamespaceField: podNS,
					pvcNamespaceKey:   "other-ns",
					secretNameField:   secretName,
				}
				if test.key != "" {
					volumeContext[test.key] = "other-ns"
				}
				_, err := d.NodePublishVolume(context.Background(), &csi.NodePublishVolumeRequest{
					VolumeId:      "inline-volume",
					TargetPath:    filepath.Join(t.TempDir(), "mount"),
					VolumeContext: volumeContext,
					VolumeCapability: &csi.VolumeCapability{
						AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}},
						AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER},
					},
				})
				// A missing Secret stops the request before any filesystem mount.
				assert.Equal(t, codes.InvalidArgument, status.Code(err))
				if assert.Error(t, err) {
					assert.Contains(t, err.Error(), test.expectedErrShouldContain)
				}
				var secretReads int
				for _, action := range client.Actions() {
					if action.Matches("get", "secrets") {
						secretReads++
						assert.Equal(t, podNS, action.GetNamespace())
						assert.Equal(t, secretName, action.(testingclient.GetAction).GetName())
					}
				}
				assert.Equal(t, test.expectedSecretReadCount, secretReads)
				if test.expectedSecretReadCount > 0 {
					assert.Equal(t, podNS, volumeContext[secretNamespaceField])
				}
			})
		}
	}
}

func TestNodePublishVolumeInlineAttributeKeys(t *testing.T) {
	tests := []struct {
		name       string
		key        string
		value      string
		rejectKey  bool
		rejectOpts bool
	}{
		{name: "single dotted I mount options key", key: "mountOpt\u0130ons", value: "ro", rejectKey: true},
		{name: "dotted I key with recursive bind", key: "mountOpt\u0130ons", value: "rbind", rejectKey: true},
		{name: "single long s namespace key", key: "\u017fecretNamespace", value: "other-ns", rejectKey: true},
		{name: "single Kelvin sign account key", key: "getAccount\u212aeyFromSecret", value: "false", rejectKey: true},
		{name: "Unicode server key", key: "\u017ferver", value: "example", rejectKey: true},
		{name: "Unicode unknown key", key: "custom\u00e9", value: "value", rejectKey: true},
		{name: "invalid UTF-8 key", key: "custom\xff", value: "value", rejectKey: true},
		{name: "ASCII mixed case options", key: "MountOptions", value: "ro"},
		{name: "ASCII uppercase denied options", key: "MOUNTOPTIONS", value: "bind", rejectOpts: true},
		{name: "Unicode values remain supported", key: "custom", value: "\u0130\u017f\u212a"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			d := NewFakeDriver()
			d.mounter = &mount.SafeFormatAndMount{Interface: mount.NewFakeMounter(nil)}
			client := fake.NewSimpleClientset()
			d.kubeClient = client
			volumeContext := map[string]string{
				ephemeralField:    trueValue,
				podNamespaceField: "app-ns",
				secretNameField:   "azure-secret",
				test.key:          test.value,
			}
			_, err := d.NodePublishVolume(context.Background(), &csi.NodePublishVolumeRequest{
				VolumeId:      "inline-volume",
				TargetPath:    filepath.Join(t.TempDir(), "mount"),
				VolumeContext: volumeContext,
				VolumeCapability: &csi.VolumeCapability{
					AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}},
					AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER},
				},
			})
			assert.Equal(t, codes.InvalidArgument, status.Code(err))
			if !assert.Error(t, err) {
				return
			}
			if test.rejectKey {
				assert.Contains(t, err.Error(), "non-ASCII volume attribute key")
				assert.Empty(t, client.Actions(), "reject ambiguous keys before credential lookup")
				assert.NotContains(t, volumeContext, secretNamespaceField, "reject keys before modifying the context")
			} else if test.rejectOpts {
				assert.Contains(t, err.Error(), "mount option")
				assert.Empty(t, client.Actions())
			} else {
				// A missing Secret stops accepted attributes before any filesystem mount.
				assert.Contains(t, err.Error(), "not found")
				assert.Len(t, client.Actions(), 1)
				assert.Equal(t, test.value, volumeContext[test.key])
			}
		})
	}
}

func TestAuthorizeInlineVolumeSecret(t *testing.T) {
	const (
		podNS       = "app-ns"
		podName     = "app-pod"
		saName      = "app-sa"
		secretName  = "azure-secret"
		accountName = "testaccount"
	)

	newPod := func(sa string) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: podName, Namespace: podNS},
			Spec:       corev1.PodSpec{ServiceAccountName: sa},
		}
	}
	baseContext := func() map[string]string {
		return map[string]string{
			podNameField:         podName,
			podNamespaceField:    podNS,
			secretNamespaceField: podNS,
			secretNameField:      secretName,
		}
	}

	tests := []struct {
		desc       string
		mode       string
		context    map[string]string
		nilClient  bool
		pod        *corev1.Pod
		allowed    bool
		sarErr     error
		expectDeny bool
	}{
		{
			desc:       "off mode is a no-op even when unauthorized",
			mode:       inlineVolumeSecretAuthzOff,
			context:    baseContext(),
			pod:        newPod(saName),
			allowed:    false,
			expectDeny: false,
		},
		{
			desc:       "enforce allows when SA is authorized",
			mode:       inlineVolumeSecretAuthzEnforce,
			context:    baseContext(),
			pod:        newPod(saName),
			allowed:    true,
			expectDeny: false,
		},
		{
			desc:       "enforce denies when SA is not authorized",
			mode:       inlineVolumeSecretAuthzEnforce,
			context:    baseContext(),
			pod:        newPod(saName),
			allowed:    false,
			expectDeny: true,
		},
		{
			desc:       "warn allows even when SA is not authorized",
			mode:       inlineVolumeSecretAuthzWarn,
			context:    baseContext(),
			pod:        newPod(saName),
			allowed:    false,
			expectDeny: false,
		},
		{
			desc:       "enforce denies when kube client is nil",
			mode:       inlineVolumeSecretAuthzEnforce,
			context:    baseContext(),
			nilClient:  true,
			expectDeny: true,
		},
		{
			desc: "enforce denies when pod identity is missing",
			mode: inlineVolumeSecretAuthzEnforce,
			context: map[string]string{
				secretNamespaceField: podNS,
				secretNameField:      secretName,
			},
			pod:        newPod(saName),
			expectDeny: true,
		},
		{
			desc: "enforce denies when secret but no secret namespace",
			mode: inlineVolumeSecretAuthzEnforce,
			context: map[string]string{
				secretNameField: secretName,
			},
			pod:        newPod(saName),
			expectDeny: true,
		},
		{
			desc: "no resolvable secret reference is a no-op",
			mode: inlineVolumeSecretAuthzEnforce,
			context: map[string]string{
				podNameField:      podName,
				podNamespaceField: podNS,
			},
			pod:        newPod(saName),
			allowed:    false,
			expectDeny: false,
		},
		{
			desc:       "empty pod service account defaults to 'default'",
			mode:       inlineVolumeSecretAuthzEnforce,
			context:    baseContext(),
			pod:        newPod(""),
			allowed:    true,
			expectDeny: false,
		},
	}

	for _, test := range tests {
		d := NewFakeDriver()
		d.inlineVolumeSecretAuthz = test.mode
		if test.nilClient {
			d.kubeClient = nil
		} else {
			objs := []k8sruntime.Object{}
			if test.pod != nil {
				objs = append(objs, test.pod)
			}
			client := fake.NewSimpleClientset(objs...)
			allowed := test.allowed
			sarErr := test.sarErr
			client.PrependReactor("create", "subjectaccessreviews", func(action testingclient.Action) (bool, k8sruntime.Object, error) {
				if sarErr != nil {
					return true, nil, sarErr
				}
				sar := action.(testingclient.CreateAction).GetObject().(*authorizationv1.SubjectAccessReview)
				sar.Status.Allowed = allowed
				return true, sar, nil
			})
			d.kubeClient = client
		}

		err := d.authorizeInlineVolumeSecret(context.Background(), test.context)
		if test.expectDeny {
			if err == nil {
				t.Errorf("test %q: expected PermissionDenied, got nil", test.desc)
			} else if status.Code(err) != codes.PermissionDenied {
				t.Errorf("test %q: expected PermissionDenied, got %v", test.desc, err)
			}
		} else if err != nil {
			t.Errorf("test %q: expected no error, got %v", test.desc, err)
		}
	}
}

func TestAuthorizeInlineVolumeSecretInvalidMode(t *testing.T) {
	d := NewFakeDriver()
	d.inlineVolumeSecretAuthz = "bogus"
	d.kubeClient = fake.NewSimpleClientset()
	err := d.authorizeInlineVolumeSecret(context.Background(), map[string]string{
		podNameField:      "app-pod",
		podNamespaceField: "app-ns",
		secretNameField:   "azure-secret",
	})
	if status.Code(err) != codes.InvalidArgument {
		t.Errorf("expected InvalidArgument for unknown mode, got %v", err)
	}
}

func TestAuthorizeInlineVolumeSecretSubject(t *testing.T) {
	const (
		podNS      = "app-ns"
		podName    = "app-pod"
		saName     = "app-sa"
		secretName = "azure-secret"
	)
	d := NewFakeDriver()
	d.inlineVolumeSecretAuthz = inlineVolumeSecretAuthzEnforce
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: podName, Namespace: podNS},
		Spec:       corev1.PodSpec{ServiceAccountName: saName},
	}
	client := fake.NewSimpleClientset(pod)
	var captured *authorizationv1.SubjectAccessReview
	client.PrependReactor("create", "subjectaccessreviews", func(action testingclient.Action) (bool, k8sruntime.Object, error) {
		captured = action.(testingclient.CreateAction).GetObject().(*authorizationv1.SubjectAccessReview)
		captured.Status.Allowed = true
		return true, captured, nil
	})
	d.kubeClient = client

	ctx := map[string]string{
		podNameField:         podName,
		podNamespaceField:    podNS,
		secretNamespaceField: podNS,
		secretNameField:      secretName,
	}
	if err := d.authorizeInlineVolumeSecret(context.Background(), ctx); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if captured == nil {
		t.Fatal("expected a SubjectAccessReview to be created")
	}
	if got, want := captured.Spec.User, "system:serviceaccount:app-ns:app-sa"; got != want {
		t.Errorf("User = %q, want %q", got, want)
	}
	wantGroups := map[string]bool{
		"system:serviceaccounts":        true,
		"system:serviceaccounts:app-ns": true,
		"system:authenticated":          true,
	}
	for _, g := range captured.Spec.Groups {
		delete(wantGroups, g)
	}
	if len(wantGroups) != 0 {
		t.Errorf("missing expected groups in SAR: %v (got %v)", wantGroups, captured.Spec.Groups)
	}
	ra := captured.Spec.ResourceAttributes
	if ra == nil || ra.Verb != "get" || ra.Resource != "secrets" || ra.Namespace != podNS || ra.Name != secretName || ra.Group != "" {
		t.Errorf("unexpected ResourceAttributes: %+v", ra)
	}
}

func TestNodeUnpublishVolume(t *testing.T) {
	errorTarget := testutil.GetWorkDirPath("error_is_likely_target", t)
	targetFile := testutil.GetWorkDirPath("abc.go", t)
	d := NewFakeDriver()
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	mockDirectVolume := NewMockDirectVolume(ctrl)
	d.directVolume = mockDirectVolume

	tests := []struct {
		desc         string
		setup        func()
		req          *csi.NodeUnpublishVolumeRequest
		skipOnDarwin bool
		expectedErr  testutil.TestError
		cleanup      func()
	}{
		{
			desc: "[Error] Volume ID missing",
			req:  &csi.NodeUnpublishVolumeRequest{TargetPath: targetTest},
			expectedErr: testutil.TestError{
				DefaultError: status.Error(codes.InvalidArgument, "Volume ID missing in request"),
			},
		},
		{
			desc: "[Error] Target missing",
			req:  &csi.NodeUnpublishVolumeRequest{VolumeId: "vol_1"},
			expectedErr: testutil.TestError{
				DefaultError: status.Error(codes.InvalidArgument, "Target path missing in request"),
			},
		},
		{
			desc:         "[Error] Unmount error mocked by IsLikelyNotMountPoint",
			skipOnDarwin: true,
			req:          &csi.NodeUnpublishVolumeRequest{TargetPath: errorTarget, VolumeId: "vol_1"},
			expectedErr: testutil.TestError{
				DefaultError: status.Error(codes.Internal, fmt.Sprintf("failed to unmount target %s: fake IsLikelyNotMountPoint: fake error", errorTarget)),
			},
			setup: func() {
				if runtime.GOOS == "windows" {
					d.isKataNode = true
					mockDirectVolume.EXPECT().Remove(errorTarget).Return(nil)
				}
			},
		},
		{
			desc: "[Success] Valid request",
			req:  &csi.NodeUnpublishVolumeRequest{TargetPath: targetFile, VolumeId: "vol_1"},
			setup: func() {
				d.isKataNode = true
				mockDirectVolume.EXPECT().Remove(targetFile).Return(nil)
			},
			expectedErr: testutil.TestError{},
		},
	}

	// Setup
	_ = makeDir(errorTarget, 0755)
	mounter, err := NewFakeMounter()
	if err != nil {
		t.Fatalf("failed to get fake mounter: %v", err)
	}
	if runtime.GOOS != "windows" {
		mounter.Exec = &testingexec.FakeExec{ExactOrder: true}
	}
	d.mounter = mounter

	for _, test := range tests {
		if test.setup != nil {
			test.setup()
		}
		if test.skipOnDarwin && runtime.GOOS == "darwin" {
			continue
		}
		_, err := d.NodeUnpublishVolume(context.Background(), test.req)
		if !testutil.AssertError(err, &test.expectedErr) {
			t.Errorf("test case: %s, \nUnexpected error: %v\nExpected error: %v", test.desc, err, test.expectedErr.GetExpectedError())
		}
		if test.cleanup != nil {
			test.cleanup()
		}
	}

	// Clean up
	err = os.RemoveAll(errorTarget)
	assert.NoError(t, err)
}

func TestNodeUnpublishVolumeWorkloadIdentityTokenCleanup(t *testing.T) {
	skipIfTestingOnWindows(t)
	originalTokenDir := defaultAzureOAuthTokenDir
	defaultAzureOAuthTokenDir = t.TempDir()
	t.Cleanup(func() { defaultAzureOAuthTokenDir = originalTokenDir })
	const (
		volumeID = "rg#testaccount#testshare"
		podUID   = "b2804c3e-eb46-47e2-b068-4b1d0444f1ae"
	)
	target := filepath.Join(t.TempDir(), "pods", podUID, "volumes", "kubernetes.io~csi", "volume", "mount")
	if err := os.MkdirAll(target, 0755); err != nil {
		t.Fatal(err)
	}
	baseName := "test-client-id-testaccount-" + hashVolumeIDForTokenFile(volumeID)
	removed := []string{baseName + "-" + podUID, baseName + "-" + podUID + tokenFileTemporarySuffix}
	preserved := []string{
		baseName,
		baseName + tokenFileTemporarySuffix,
		baseName + "-1640546c-bca4-4ea5-85c8-51970d6700dd",
		baseName + "-1640546c-bca4-4ea5-85c8-51970d6700dd" + tokenFileTemporarySuffix,
		"test-client-id-testaccount-" + hashVolumeIDForTokenFile("other-volume") + "-" + podUID,
		"test-client-id-testaccount-" + hashVolumeIDForTokenFile("other-volume") + "-" + podUID + tokenFileTemporarySuffix,
		baseName + "-" + podUID + ".bak",
	}
	for _, name := range append(removed, preserved...) {
		if err := os.WriteFile(filepath.Join(defaultAzureOAuthTokenDir, name), []byte("token"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	d := NewFakeDriver()
	fakeMounter := mount.NewFakeMounter(nil)
	d.mounter = &mount.SafeFormatAndMount{Interface: fakeMounter}
	assert.NoError(t, fakeMounter.Mount("//testaccount.file.core.windows.net/testshare", target, cifs, nil))
	req := &csi.NodeUnpublishVolumeRequest{VolumeId: volumeID, TargetPath: target}
	for attempt := 0; attempt < 2; attempt++ {
		resp, err := d.NodeUnpublishVolume(context.Background(), req)
		assert.NoError(t, err)
		assert.NotNil(t, resp)
		for _, name := range removed {
			assert.NoFileExists(t, filepath.Join(defaultAzureOAuthTokenDir, name))
		}
		for _, name := range preserved {
			assert.FileExists(t, filepath.Join(defaultAzureOAuthTokenDir, name))
		}
		if runtime.GOOS != "darwin" {
			mounts, err := fakeMounter.List()
			assert.NoError(t, err)
			assert.Empty(t, mounts)
			assert.NoDirExists(t, target)
		}
	}
}

func TestNodeUnpublishVolumeWorkloadIdentityTokenCleanupErrors(t *testing.T) {
	skipIfTestingOnWindows(t)
	for _, test := range []struct {
		name          string
		invalidTarget bool
		invalidPodUID bool
		invalidGlob   bool
		unmountError  bool
		removeError   bool
	}{
		{name: "invalid target is best effort", invalidTarget: true},
		{name: "invalid Pod UID is best effort", invalidPodUID: true},
		{name: "glob failure is best effort", invalidGlob: true},
		{name: "unmount failure preserves tokens", unmountError: true},
		{name: "removal failure continues cleanup", removeError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.unmountError && runtime.GOOS == "darwin" {
				t.Skip("mount cleanup is a no-op on macOS")
			}
			originalTokenDir := defaultAzureOAuthTokenDir
			defaultAzureOAuthTokenDir = t.TempDir()
			t.Cleanup(func() { defaultAzureOAuthTokenDir = originalTokenDir })
			if test.invalidGlob {
				defaultAzureOAuthTokenDir = filepath.Join(defaultAzureOAuthTokenDir, "[")
				if err := os.Mkdir(defaultAzureOAuthTokenDir, 0700); err != nil {
					t.Fatal(err)
				}
			}
			const volumeID = "rg#testaccount#testshare"
			podUID := "b2804c3e-eb46-47e2-b068-4b1d0444f1ae"
			if test.invalidPodUID {
				podUID = "invalid-pod-uid"
			}
			root := t.TempDir()
			if test.unmountError {
				root = filepath.Join(root, "error_is_likely")
			}
			target := filepath.Join(root, "pods", podUID, "volumes", "kubernetes.io~csi", "volume", "mount")
			if test.invalidTarget {
				target = filepath.Join(root, "target")
			}
			if err := os.MkdirAll(target, 0755); err != nil {
				t.Fatal(err)
			}
			tokenPath := filepath.Join(defaultAzureOAuthTokenDir, "test-client-id-testaccount-"+hashVolumeIDForTokenFile(volumeID)+"-"+podUID)
			pendingPath := tokenPath + tokenFileTemporarySuffix
			if test.removeError {
				if err := os.Mkdir(tokenPath, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(tokenPath, "keep"), []byte("data"), 0600); err != nil {
					t.Fatal(err)
				}
			} else if err := os.WriteFile(tokenPath, []byte("token"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(pendingPath, []byte("token"), 0600); err != nil {
				t.Fatal(err)
			}
			d := NewFakeDriver()
			mounter, err := NewFakeMounter()
			if err != nil {
				t.Fatal(err)
			}
			d.mounter = mounter
			resp, err := d.NodeUnpublishVolume(context.Background(), &csi.NodeUnpublishVolumeRequest{VolumeId: volumeID, TargetPath: target})
			if test.unmountError {
				assert.ErrorContains(t, err, "failed to unmount target")
				assert.Equal(t, codes.Internal, status.Code(err))
				assert.Nil(t, resp)
			} else {
				assert.NoError(t, err)
				assert.NotNil(t, resp)
			}
			if test.removeError {
				assert.FileExists(t, filepath.Join(tokenPath, "keep"))
				assert.NoFileExists(t, pendingPath, "one removal failure must not prevent cleaning up other token files")
			} else {
				assert.FileExists(t, tokenPath)
				assert.FileExists(t, pendingPath)
			}
		})
	}
}

func TestNodeStageVolume(t *testing.T) {
	stdVolCap := csi.VolumeCapability{
		AccessType: &csi.VolumeCapability_Mount{
			Mount: &csi.VolumeCapability_MountVolume{},
		},
	}
	groupVolCap := csi.VolumeCapability{
		AccessType: &csi.VolumeCapability_Mount{
			Mount: &csi.VolumeCapability_MountVolume{
				VolumeMountGroup: "test_vmgroup",
			},
		},
	}

	var (
		errorMountSensSource   = testutil.GetWorkDirPath("error_mount_sens_source", t)
		sourceTest             = testutil.GetWorkDirPath("source_test", t)
		azureStagingTargetPath = testutil.GetWorkDirPath("azure.go", t)
		proxyMountPath         = testutil.GetWorkDirPath("proxy-mount", t)
		testDiskPath           = fmt.Sprintf("%s/test_disk.vhd", proxyMountPath)
	)

	volContextEmptyDiskName := map[string]string{
		fsTypeField:     "ext4",
		protocolField:   "nfs",
		diskNameField:   "",
		shareNameField:  "test_sharename",
		serverNameField: "test_servername",
		folderNameField: "test_folder",
	}
	volContextEmptyShareName := map[string]string{
		fsTypeField:     "smb",
		diskNameField:   "test_disk.vhd",
		shareNameField:  "test_sharename",
		serverNameField: "",
	}
	volContextNfs := map[string]string{
		fsTypeField:           "nfs",
		diskNameField:         "test_disk.vhd",
		shareNameField:        "test_sharename",
		serverNameField:       "test_servername",
		mountPermissionsField: "0755",
	}
	volContext := map[string]string{
		fsTypeField:           "smb",
		diskNameField:         "test_disk.vhd",
		shareNameField:        "test_sharename",
		serverNameField:       "test_servername",
		mountPermissionsField: "0755",
	}
	volContextFsType := map[string]string{
		fsTypeField:     "ext4",
		diskNameField:   "test_disk.vhd",
		shareNameField:  "test_sharename",
		serverNameField: "test_servername",
	}
	errorSource := `\\test_servername\test_sharename`
	errorSourceNFS := `testaccount.file.core.windows.net:/testaccount/test_sharename`

	secrets := map[string]string{
		"accountname": "k8s",
		"accountkey":  "testkey",
	}
	d := NewFakeDriver()

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	mockResolver := NewMockResolver(ctrl)
	mockDirectVolume := NewMockDirectVolume(ctrl)
	d.isKataNode = false

	tests := []struct {
		desc          string
		setup         func()
		req           *csi.NodeStageVolumeRequest
		execScripts   []ExecArgs
		skipOnDarwin  bool
		skipOnWindows bool
		expectedErr   testutil.TestError
		// use this field only when Windows
		// gives flaky error messages due
		// to CSI proxy
		// This field holds the base error message
		// that is common amongst all other flaky
		// error messages
		flakyWindowsErrorMessage string
		cleanup                  func()
		enableAZNFSForNFSMounts  bool
		shouldEnableProxy        bool
		storageEndpointSuffix    string
		expectedSource           string
	}{
		{
			desc:        "[Error] Volume ID missing",
			req:         &csi.NodeStageVolumeRequest{},
			execScripts: nil,
			expectedErr: testutil.TestError{
				DefaultError: status.Error(codes.InvalidArgument, "Volume ID missing in request"),
			},
		},
		{
			desc: "[Error] Stage target path missing",
			req:  &csi.NodeStageVolumeRequest{VolumeId: "vol_1"},
			expectedErr: testutil.TestError{
				DefaultError: status.Error(codes.InvalidArgument, "Staging target not provided"),
			},
		},
		{
			desc: "[Error] Volume capabilities missing",
			req:  &csi.NodeStageVolumeRequest{VolumeId: "vol_1", StagingTargetPath: sourceTest},
			expectedErr: testutil.TestError{
				DefaultError: status.Error(codes.InvalidArgument, "Volume capability not provided"),
			},
		},
		{
			desc: "[Error] GetAccountInfo error parsing volume id",
			req: &csi.NodeStageVolumeRequest{VolumeId: "vol_1", StagingTargetPath: sourceTest,
				VolumeCapability: &stdVolCap},
			expectedErr: testutil.TestError{
				DefaultError: status.Error(codes.InvalidArgument, "failed to get file share name from vol_1"),
			},
		},
		{
			desc: "[Error] Invalid fsType",
			req: &csi.NodeStageVolumeRequest{VolumeId: "vol_1", StagingTargetPath: sourceTest,
				VolumeCapability: &stdVolCap,
				VolumeContext: map[string]string{
					fsTypeField:                "test_fs",
					shareNameField:             "test_sharename",
					serverNameField:            "test_servername",
					storageEndpointSuffixField: ".core",
					pvcNamespaceKey:            "pvcname",
					pvcNameKey:                 "pvc",
					pvNameKey:                  "pv",
				}},
			expectedErr: testutil.TestError{
				DefaultError: status.Error(codes.InvalidArgument, "fsType(test_fs) is not supported, supported fsType list: [cifs smb nfs ext4 ext3 ext2 xfs]"),
			},
		},
		{
			desc: "[Error] Invalid protocol",
			req: &csi.NodeStageVolumeRequest{VolumeId: "vol_1", StagingTargetPath: sourceTest,
				VolumeCapability: &stdVolCap,
				VolumeContext: map[string]string{
					protocolField:   "test_protocol",
					shareNameField:  "test_sharename",
					serverNameField: "test_servername",
				}},
			expectedErr: testutil.TestError{
				DefaultError: status.Error(codes.InvalidArgument, "protocol(test_protocol) is not supported, supported protocol list: [smb nfs]"),
			},
		},
		{
			desc: "[Error] Invalid folderName",
			req: &csi.NodeStageVolumeRequest{VolumeId: "vol_1", StagingTargetPath: sourceTest,
				VolumeCapability: &stdVolCap,
				VolumeContext: map[string]string{
					folderNameField: "my*folder",
					shareNameField:  "test_sharename",
					serverNameField: "test_servername",
				}},
			expectedErr: testutil.TestError{
				DefaultError: status.Errorf(codes.InvalidArgument, "invalid folderName: folderName(\"my*folder\") contains invalid character in segment \"my*folder\", characters \\:*?\"<>| are not allowed"),
			},
		},
		{
			desc: "[Error] Invalid fsGroupChangePolicy",
			req: &csi.NodeStageVolumeRequest{VolumeId: "vol_1", StagingTargetPath: sourceTest,
				VolumeCapability: &stdVolCap,
				VolumeContext: map[string]string{
					fsGroupChangePolicyField: "test_fsGroupChangePolicy",
					shareNameField:           "test_sharename",
					serverNameField:          "test_servername",
				}},
			expectedErr: testutil.TestError{
				DefaultError: status.Error(codes.InvalidArgument, "fsGroupChangePolicy(test_fsGroupChangePolicy) is not supported, supported fsGroupChangePolicy list: [None Always OnRootMismatch]"),
			},
		},
		{
			desc: "[Error] Invalid mountWithManagedIdentity",
			req: &csi.NodeStageVolumeRequest{VolumeId: "vol_1", StagingTargetPath: sourceTest,
				VolumeCapability: &stdVolCap,
				VolumeContext: map[string]string{
					mountWithManagedIdentityField: "invalid",
					shareNameField:                "test_sharename",
					serverNameField:               "test_servername",
				}},
			expectedErr: testutil.TestError{
				DefaultError: status.Errorf(codes.InvalidArgument, "GetAccountInfo(vol_1) failed with error: invalid %s: %s in volume context", mountWithManagedIdentityField, "invalid"),
			},
		},
		{
			desc: "[Error] Empty accountname",
			req: &csi.NodeStageVolumeRequest{VolumeId: "vol_1", StagingTargetPath: sourceTest,
				VolumeCapability: &stdVolCap,
				VolumeContext: map[string]string{
					shareNameField:  "test_sharename",
					serverNameField: "test_servername",
				}},
			expectedErr: testutil.TestError{
				DefaultError: status.Errorf(codes.Internal, "accountName() or accountKey is empty"),
			},
		},
		{
			desc: "folderName placeholder expansion",
			req: &csi.NodeStageVolumeRequest{VolumeId: "vol_1", StagingTargetPath: sourceTest,
				VolumeCapability: &stdVolCap,
				VolumeContext: map[string]string{
					shareNameField:             "test_sharename",
					serverNameField:            "test_servername",
					storageEndpointSuffixField: ".core",
					folderNameField:            "${pvc.metadata.name}/${pvc.metadata.namespace}",
					pvcNameKey:                 "my-pvc",
					pvcNamespaceKey:            "my-ns",
					pvNameKey:                  "my-pv",
				}},
			expectedErr: testutil.TestError{
				DefaultError: status.Errorf(codes.Internal, "accountName() or accountKey is empty"),
			},
		},
		{
			desc: "folderName with leading slash is normalized",
			req: &csi.NodeStageVolumeRequest{VolumeId: "vol_1", StagingTargetPath: sourceTest,
				VolumeCapability: &stdVolCap,
				VolumeContext: map[string]string{
					shareNameField:             "test_sharename",
					serverNameField:            "test_servername",
					storageEndpointSuffixField: ".core",
					folderNameField:            "/aa/bb",
				}},
			expectedErr: testutil.TestError{
				DefaultError: status.Errorf(codes.Internal, "accountName() or accountKey is empty"),
			},
		},
		{
			desc: "[Error] Volume operation in progress",
			setup: func() {
				d.volumeLocks.TryAcquire(fmt.Sprintf("%s-%s", "vol_1##", sourceTest))
			},
			req: &csi.NodeStageVolumeRequest{VolumeId: "vol_1##", StagingTargetPath: sourceTest,
				VolumeCapability: &stdVolCap,
				VolumeContext:    volContext,
				Secrets:          secrets},
			expectedErr: testutil.TestError{
				DefaultError: status.Error(codes.Aborted, fmt.Sprintf(volumeOperationAlreadyExistsFmt, "vol_1##")),
			},
			cleanup: func() {
				d.volumeLocks.Release(fmt.Sprintf("%s-%s", "vol_1##", sourceTest))
			},
		},
		{
			desc: "[Error] Not a Directory",
			req: &csi.NodeStageVolumeRequest{VolumeId: "vol_1##", StagingTargetPath: azureStagingTargetPath,
				VolumeCapability: &stdVolCap,
				VolumeContext:    volContext,
				Secrets:          secrets},
			expectedErr: testutil.TestError{
				DefaultError: status.Error(codes.Internal, fmt.Sprintf("MkdirAll %s failed with error: mkdir %s: not a directory", azureStagingTargetPath, azureStagingTargetPath)),
				WindowsError: status.Error(codes.Internal, fmt.Sprintf("Could not mount target %v: mkdir %s: The system cannot find the path specified.", azureStagingTargetPath, azureStagingTargetPath)),
			},
		},
		{
			desc: "[Error] Empty Disk Name",
			req: &csi.NodeStageVolumeRequest{VolumeId: "vol_1##", StagingTargetPath: sourceTest,
				VolumeCapability: &stdVolCap,
				VolumeContext:    volContextEmptyDiskName,
				Secrets:          secrets},
			expectedErr: testutil.TestError{
				DefaultError: status.Errorf(codes.Internal, "diskname could not be empty, targetPath: %s", sourceTest),
			},
		},
		{
			desc: "[Error] PV disk path: diskName traversal is rejected",
			req: &csi.NodeStageVolumeRequest{VolumeId: "vol_1##", StagingTargetPath: sourceTest,
				VolumeCapability: &stdVolCap,
				VolumeContext: map[string]string{
					fsTypeField:     "ext4",
					diskNameField:   "../../../../host/marker.vhd",
					shareNameField:  "test_sharename",
					serverNameField: "test_servername",
				},
				Secrets: secrets},
			expectedErr: testutil.TestError{
				DefaultError: status.Errorf(codes.InvalidArgument, "invalid %s %q: contains directory traversal sequence", "diskName", "../../../../host/marker.vhd"),
			},
		},
		{
			desc: "[Error] FormatAndMount mocked by exec commands with protocol as nfs",
			req: &csi.NodeStageVolumeRequest{VolumeId: "vol_1##", StagingTargetPath: sourceTest,
				VolumeCapability: &stdVolCap,
				VolumeContext: map[string]string{
					fsTypeField:                "ext4",
					protocolField:              "nfs",
					diskNameField:              "test_disk.vhd",
					shareNameField:             "test_sharename",
					serverNameField:            "testaccount.file.core.windows.net",
					ephemeralField:             "true",
					mountOptionsField:          "test_ephemeral",
					storageEndpointSuffixField: ".core.windows.net",
					storageAccountField:        "testaccount",
				},
				Secrets: secrets},
			execScripts: []ExecArgs{
				{"blkid", []string{"-p", "-s", "TYPE", "-s", "PTTYPE", "-o", "export", testDiskPath}, "", &testingexec.FakeExitError{Status: 2}},
				{"mkfs.ext4", []string{"-F", "-m0", testDiskPath}, "", fmt.Errorf("formatting failed")},
			},
			skipOnDarwin: true,
			flakyWindowsErrorMessage: fmt.Sprintf("volume(vol_1##) mount %s on %v failed with "+
				"empty mountOptions(len: 1) or sensitiveMountOptions(len: 0) is not allowed",
				errorSourceNFS, proxyMountPath),
			expectedErr: testutil.TestError{
				DefaultError: status.Errorf(codes.Internal, "could not format %v and mount it at %v", sourceTest, testDiskPath),
			},
		},
		{
			desc: "[Error] Failed SMB mount mocked by MountSensitive",
			req: &csi.NodeStageVolumeRequest{VolumeId: "vol_1##", StagingTargetPath: errorMountSensSource,
				VolumeCapability: &stdVolCap,
				VolumeContext:    volContext,
				Secrets:          secrets},
			skipOnDarwin:  true,
			skipOnWindows: true,
			flakyWindowsErrorMessage: fmt.Sprintf("volume(vol_1##) mount %s on %v failed "+
				"with smb mapping failed with error: rpc error: code = Unknown desc = NewSmbGlobalMapping failed.",
				errorSource, errorMountSensSource),
			expectedErr: testutil.TestError{
				DefaultError: status.Errorf(codes.Internal, "volume(vol_1##) mount //test_servername/test_sharename on %v failed with fake MountSensitive: target error", errorMountSensSource),
			},
		},
		{
			desc: "[Error] FormatAndMount mocked by exec commands",
			req: &csi.NodeStageVolumeRequest{VolumeId: "vol_1##", StagingTargetPath: sourceTest,
				VolumeCapability: &stdVolCap,
				VolumeContext:    volContextFsType,
				Secrets:          secrets},
			execScripts: []ExecArgs{
				{"blkid", []string{"-p", "-s", "TYPE", "-s", "PTTYPE", "-o", "export", testDiskPath}, "", &testingexec.FakeExitError{Status: 2}},
				{"mkfs.ext4", []string{"-F", "-m0", testDiskPath}, "", fmt.Errorf("formatting failed")},
			},
			skipOnDarwin:  true,
			skipOnWindows: true,
			flakyWindowsErrorMessage: fmt.Sprintf("volume(vol_1##) mount %s on %v failed with "+
				"smb mapping failed with error: rpc error: code = Unknown desc = NewSmbGlobalMapping failed.",
				errorSource, proxyMountPath),
			expectedErr: testutil.TestError{
				DefaultError: status.Errorf(codes.Internal, "could not format %v and mount it at %v", sourceTest, testDiskPath),
			},
		},
		{
			desc: "[Success] Valid request",
			req: &csi.NodeStageVolumeRequest{VolumeId: "vol_1##", StagingTargetPath: sourceTest,
				VolumeCapability: &stdVolCap,
				VolumeContext:    volContext,
				Secrets:          secrets},
			skipOnWindows: true,
			flakyWindowsErrorMessage: fmt.Sprintf("volume(vol_1##) mount %s on %v failed with "+
				"smb mapping failed with error: rpc error: code = Unknown desc = NewSmbGlobalMapping failed.",
				errorSource, sourceTest),
			expectedErr: testutil.TestError{},
		},
		{
			desc: "[Success] Valid request with share name empty",
			req: &csi.NodeStageVolumeRequest{VolumeId: "vol_1##", StagingTargetPath: sourceTest,
				VolumeCapability: &stdVolCap,
				VolumeContext:    volContextEmptyShareName,
				Secrets:          secrets},
			storageEndpointSuffix: "test_suffix",
			skipOnWindows:         true,
			flakyWindowsErrorMessage: fmt.Sprintf("volume(vol_1##) mount \\\\k8s.file.test_suffix\\test_sharename on %v failed with "+
				"smb mapping failed with error: rpc error: code = Unknown desc = NewSmbGlobalMapping failed.",
				sourceTest),
			expectedErr: testutil.TestError{},
		},
		{
			desc: "[Success] Valid request with fsType as nfs",
			req: &csi.NodeStageVolumeRequest{VolumeId: "vol_1##", StagingTargetPath: sourceTest,
				VolumeCapability: &stdVolCap,
				VolumeContext:    volContextNfs,
				Secrets:          secrets},
			skipOnWindows: true,
			flakyWindowsErrorMessage: fmt.Sprintf("volume(vol_1##) mount %s on %v failed with "+
				"smb mapping failed with error: rpc error: code = Unknown desc = NewSmbGlobalMapping failed.",
				errorSource, sourceTest),
			expectedErr: testutil.TestError{},
		},
		{
			desc: "[Error] NFS + use-aznfs-for-nfs-mounts requires azurefile-proxy",
			req: &csi.NodeStageVolumeRequest{VolumeId: "vol_1##", StagingTargetPath: sourceTest,
				VolumeCapability: &stdVolCap,
				VolumeContext: map[string]string{
					fsTypeField:           "nfs",
					protocolField:         "nfs",
					diskNameField:         "test_disk.vhd",
					shareNameField:        "test_sharename",
					serverNameField:       "test_servername",
					mountPermissionsField: "0755",
				},
				Secrets: secrets},
			skipOnWindows:           true,
			enableAZNFSForNFSMounts: true,
			expectedErr: testutil.TestError{
				DefaultError: status.Error(
					codes.InvalidArgument,
					"aznfs mounts (encryptInTransit or use-aznfs-for-nfs-mounts) are only available when azurefile-proxy is enabled",
				),
			},
		},
		{
			desc: "[Success] valid request with use-aznfs-for-nfs-mounts enabled should have notls mountoption",
			req: &csi.NodeStageVolumeRequest{VolumeId: "vol_1##", StagingTargetPath: sourceTest,
				VolumeCapability: &stdVolCap,
				VolumeContext: map[string]string{
					fsTypeField:           "nfs",
					protocolField:         "nfs",
					diskNameField:         "test_disk.vhd",
					shareNameField:        "test_sharename",
					serverNameField:       "test_servername",
					mountPermissionsField: "0755",
				},
				Secrets: secrets},
			skipOnWindows:           true,
			shouldEnableProxy:       true,
			enableAZNFSForNFSMounts: true,
			expectedErr:             testutil.TestError{},
			setup: func() {
				listener, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatalf("failed to start fake proxy listener: %v", err)
				}
				proxyServer := grpc.NewServer()
				mountServer := &fakeProxyMountServer{
					validateMountOptions: func(mountOptions []string) bool {
						hasNoTLS := false
						for _, option := range mountOptions {
							if option == "notls" {
								hasNoTLS = true
							}
						}
						return hasNoTLS
					},
				}
				mount_azurefile.RegisterMountServiceServer(proxyServer, mountServer)
				go func() {
					_ = proxyServer.Serve(listener)
				}()

				d.azurefileProxyEndpoint = listener.Addr().String()
				t.Cleanup(func() {
					proxyServer.Stop()
					_ = listener.Close()
				})
			},
		},
		{
			desc: "[Success] valid request with encryptionIntransit and use-aznfs-for-nfs-mounts enabled should not have notls mountoptions",
			req: &csi.NodeStageVolumeRequest{VolumeId: "vol_1##", StagingTargetPath: sourceTest,
				VolumeCapability: &stdVolCap,
				VolumeContext: map[string]string{
					fsTypeField:           "nfs",
					protocolField:         "nfs",
					diskNameField:         "test_disk.vhd",
					shareNameField:        "test_sharename",
					serverNameField:       "test_servername",
					mountPermissionsField: "0755",
					encryptInTransitField: "true",
				},
				Secrets: secrets},
			skipOnWindows:           true,
			shouldEnableProxy:       true,
			enableAZNFSForNFSMounts: true,
			expectedErr:             testutil.TestError{},
			setup: func() {
				listener, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatalf("failed to start fake proxy listener: %v", err)
				}
				proxyServer := grpc.NewServer()
				mountServer := &fakeProxyMountServer{
					validateMountOptions: func(mountOptions []string) bool {
						hasNoTLS := false
						for _, option := range mountOptions {
							if option == "notls" {
								hasNoTLS = true
							}
						}
						// Expected not to have notls in mount options
						return !hasNoTLS
					},
				}
				mount_azurefile.RegisterMountServiceServer(proxyServer, mountServer)
				go func() {
					_ = proxyServer.Serve(listener)
				}()

				d.azurefileProxyEndpoint = listener.Addr().String()
				t.Cleanup(func() {
					proxyServer.Stop()
					_ = listener.Close()
				})
			},
		},
		{
			desc: "[Success] Valid request with supported fsType disk",
			req: &csi.NodeStageVolumeRequest{VolumeId: "vol_1##", StagingTargetPath: sourceTest,
				VolumeCapability: &stdVolCap,
				VolumeContext:    volContextFsType,
				Secrets:          secrets},
			skipOnWindows: true,
			execScripts: []ExecArgs{
				{"blkid", []string{"-p", "-s", "TYPE", "-s", "PTTYPE", "-o", "export", testDiskPath}, "", nil},
				{"mkfs.ext4", []string{"-F", "-m0", testDiskPath}, "", nil},
			},
			flakyWindowsErrorMessage: fmt.Sprintf("volume(vol_1##) mount %s on %v failed with "+
				"smb mapping failed with error: rpc error: code = Unknown desc = NewSmbGlobalMapping failed.",
				errorSource, proxyMountPath),
			expectedErr: testutil.TestError{},
		},
		{
			desc: "[Error] ",
			req: &csi.NodeStageVolumeRequest{VolumeId: "vol_1##", StagingTargetPath: sourceTest,
				VolumeCapability: &groupVolCap,
				VolumeContext:    volContextFsType,
				Secrets:          secrets},
			skipOnWindows: true,
			execScripts: []ExecArgs{
				{"blkid", []string{"-p", "-s", "TYPE", "-s", "PTTYPE", "-o", "export", testDiskPath}, "", nil},
				{"mkfs.ext4", []string{"-F", "-m0", testDiskPath}, "", nil},
			},
			flakyWindowsErrorMessage: fmt.Sprintf("volume(vol_1##) mount %s on %v failed with "+
				"smb mapping failed with error: rpc error: code = Unknown desc = NewSmbGlobalMapping failed.",
				errorSource, proxyMountPath),
			expectedErr: testutil.TestError{
				DefaultError: status.Error(codes.Internal, fmt.Sprintf("SetVolumeOwnership with volume(vol_1##) on %s failed with %v", proxyMountPath, fmt.Errorf("convert test_vmgroup to int failed with strconv.Atoi: parsing \"test_vmgroup\": invalid syntax"))),
			},
		},
		{
			desc: "[Error] invalid mountPermissions",
			req: &csi.NodeStageVolumeRequest{VolumeId: "vol_1##", StagingTargetPath: sourceTest,
				VolumeCapability: &stdVolCap,
				VolumeContext: map[string]string{
					shareNameField:        "test_sharename",
					mountPermissionsField: "07ab",
				},
				Secrets: secrets},
			expectedErr: testutil.TestError{
				DefaultError: status.Error(codes.InvalidArgument, fmt.Sprintf("invalid mountPermissions %s", "07ab")),
			},
		},
		{
			desc: "[Error] only one of mountWithManagedIdentity, mountWithOAuthToken, and mountWithWorkloadIdentityToken can be true",
			req: &csi.NodeStageVolumeRequest{VolumeId: "vol_1##", StagingTargetPath: sourceTest,
				VolumeCapability: &stdVolCap,
				VolumeContext: map[string]string{
					shareNameField:                "test_sharename",
					storageAccountField:           "test_accountname",
					serviceAccountTokenField:      "token",
					mountWithManagedIdentityField: "true",
					mountWithWITokenField:         "true",
				},
				Secrets: secrets},
			expectedErr: testutil.TestError{
				DefaultError: status.Error(codes.InvalidArgument, fmt.Sprintf("only one of %q, %q, and %q can be true", mountWithManagedIdentityField, mountWithOAuthTokenField, mountWithWITokenField)),
			},
		},
		{
			desc: "[Error] mountWithOAuthToken not supported with NFS",
			req: &csi.NodeStageVolumeRequest{VolumeId: "vol_1##", StagingTargetPath: sourceTest,
				VolumeCapability: &stdVolCap,
				VolumeContext: map[string]string{
					shareNameField:           "test_sharename",
					storageAccountField:      "test_accountname",
					mountWithOAuthTokenField: "true",
					protocolField:            "nfs",
				},
				Secrets: secrets},
			expectedErr: testutil.TestError{
				DefaultError: status.Error(codes.InvalidArgument, "mountWithOAuthToken is not supported with NFS protocol"),
				WindowsError: status.Error(codes.InvalidArgument, "mountWithOAuthToken is not supported on Windows"),
			},
		},
		{
			desc: "[Error] mountWithOAuthToken missing secretName",
			req: &csi.NodeStageVolumeRequest{VolumeId: "vol_1##", StagingTargetPath: sourceTest,
				VolumeCapability: &stdVolCap,
				VolumeContext: map[string]string{
					shareNameField:           "test_sharename",
					storageAccountField:      "test_accountname",
					mountWithOAuthTokenField: "true",
				},
				Secrets: secrets},
			expectedErr: testutil.TestError{
				DefaultError: status.Error(codes.InvalidArgument, "secretName is required when mountWithOAuthToken is true"),
				WindowsError: status.Error(codes.InvalidArgument, "mountWithOAuthToken is not supported on Windows"),
			},
		},
		{
			desc: "[Error] mountWithOAuthToken with createFolderIfNotExist",
			req: &csi.NodeStageVolumeRequest{VolumeId: "vol_1##", StagingTargetPath: sourceTest,
				VolumeCapability: &stdVolCap,
				VolumeContext: map[string]string{
					shareNameField:              "test_sharename",
					storageAccountField:         "test_accountname",
					mountWithOAuthTokenField:    "true",
					secretNameField:             "test-secret",
					createFolderIfNotExistField: "true",
				},
				Secrets: secrets},
			expectedErr: testutil.TestError{
				DefaultError: status.Error(codes.InvalidArgument, "createFolderIfNotExist is not supported with mountWithOAuthToken"),
				WindowsError: status.Error(codes.InvalidArgument, "mountWithOAuthToken is not supported on Windows"),
			},
		},
		{
			desc: "[Success] Valid request with Kata CC Mount enabled",
			setup: func() {
				d.resolver = mockResolver
				d.directVolume = mockDirectVolume
				if runtime.GOOS != "windows" {
					d.isKataNode = true
					mockIPAddr := &net.IPAddr{IP: net.ParseIP("192.168.1.1")}
					mockDirectVolume.EXPECT().VolumeMountInfo(sourceTest).Return(nil, nil)
					mockResolver.EXPECT().ResolveIPAddr("ip", "test_servername").Return(mockIPAddr, nil)
					mockDirectVolume.EXPECT().Add(sourceTest, gomock.Any()).Return(nil)
				}
			},
			req: &csi.NodeStageVolumeRequest{VolumeId: "vol_1##", StagingTargetPath: sourceTest,
				VolumeCapability: &stdVolCap,
				VolumeContext: map[string]string{
					fsTypeField:           "smb",
					diskNameField:         "test_disk.vhd",
					shareNameField:        "test_sharename",
					serverNameField:       "test_servername",
					mountPermissionsField: "0755",
				},
				Secrets: secrets},
			skipOnWindows: true,
		},
		{
			desc: "non-inline volume should preserve customer server",
			setup: func() {
				d.isKataNode = false
			},
			req: &csi.NodeStageVolumeRequest{
				VolumeId:          "vol_1##",
				StagingTargetPath: sourceTest,
				VolumeCapability:  &stdVolCap,
				VolumeContext: map[string]string{
					shareNameField:             "test_sharename",
					serverNameField:            "10.10.24.244",
					storageEndpointSuffixField: ".core.windows.net",
				},
				Secrets: secrets,
			},
			flakyWindowsErrorMessage: fmt.Sprintf("volume(vol_1##) mount \\\\10.10.24.244\\test_sharename on %v failed with ",
				sourceTest),
		},
		{
			desc: "[Error] inline volume should reject arbitrary server address",
			setup: func() {
				d.isKataNode = false
			},
			req: &csi.NodeStageVolumeRequest{
				VolumeId:          "vol_1##",
				StagingTargetPath: sourceTest,
				VolumeCapability:  &stdVolCap,
				VolumeContext: map[string]string{
					shareNameField:             "test_sharename",
					serverNameField:            "10.10.24.244",
					storageEndpointSuffixField: ".core.windows.net",
					storageAccountField:        "10.10.24.244",
					ephemeralField:             "true",
				},
				Secrets: secrets,
			},
			expectedErr: testutil.TestError{
				DefaultError: status.Error(codes.InvalidArgument, "invalid server error: invalid server \"10.10.24.244\": IP addresses are not allowed"),
			},
		},
		{
			desc: "[Error] inline volume with untrusted storage endpoint suffix should be rejected before creating folder",
			setup: func() {
				d.isKataNode = false
			},
			req: &csi.NodeStageVolumeRequest{
				VolumeId:          "vol_1##",
				StagingTargetPath: sourceTest,
				VolumeCapability:  &stdVolCap,
				VolumeContext: map[string]string{
					shareNameField:              "test_sharename",
					serverNameField:             "k8s.file.core.windows.net",
					storageEndpointSuffixField:  "untrusted.suffix",
					ephemeralField:              "true",
					folderNameField:             "folder",
					createFolderIfNotExistField: "true",
				},
				Secrets: secrets,
			},
			expectedErr: testutil.TestError{
				DefaultError: status.Error(codes.InvalidArgument, "storageEndpointSuffix \"untrusted.suffix\" does not match configured cloud suffix \"core.windows.net\""),
			},
		},
		{
			desc: "inline volume accepts private Azure DNS zone endpoint",
			setup: func() {
				d.isKataNode = false
			},
			req: &csi.NodeStageVolumeRequest{
				VolumeId:          "vol_1##",
				StagingTargetPath: sourceTest,
				VolumeCapability:  &stdVolCap,
				VolumeContext: map[string]string{
					shareNameField:             "test_sharename",
					serverNameField:            "k8s.z32.privatelink.file.storage.azure.net",
					storageEndpointSuffixField: "core.windows.net",
					ephemeralField:             "true",
				},
				Secrets: secrets,
			},
			flakyWindowsErrorMessage: fmt.Sprintf("volume(vol_1##) mount \\\\k8s.z32.privatelink.file.storage.azure.net\\test_sharename on %v failed with ",
				sourceTest),
		},
		{
			desc: "inline server is preserved for SMB mount",
			setup: func() {
				d.isKataNode = false
			},
			req: &csi.NodeStageVolumeRequest{
				VolumeId:          "vol_1##",
				StagingTargetPath: sourceTest,
				VolumeCapability:  &stdVolCap,
				VolumeContext: map[string]string{
					shareNameField:  "test_sharename",
					serverNameField: "K8S.FILE.CORE.WINDOWS.NET.",
					ephemeralField:  "true",
				},
				Secrets: secrets,
			},
			skipOnWindows:  true,
			expectedSource: "//K8S.FILE.CORE.WINDOWS.NET./test_sharename",
		},
		{
			desc: "inline server is preserved for NFS mount",
			setup: func() {
				d.isKataNode = false
			},
			req: &csi.NodeStageVolumeRequest{
				VolumeId:          "vol_1##",
				StagingTargetPath: sourceTest,
				VolumeCapability:  &stdVolCap,
				VolumeContext: map[string]string{
					shareNameField:      "test_sharename",
					storageAccountField: "k8s",
					serverNameField:     "K8S.FILE.CORE.WINDOWS.NET.",
					protocolField:       "nfs",
					ephemeralField:      "true",
				},
			},
			skipOnWindows:  true,
			expectedSource: "K8S.FILE.CORE.WINDOWS.NET.:/k8s/test_sharename",
		},
	}

	// Setup
	for _, test := range tests {

		if test.setup != nil {
			test.setup()
		}
		if test.skipOnDarwin && runtime.GOOS == "darwin" {
			continue
		}
		if test.skipOnWindows && runtime.GOOS == "windows" {
			continue
		}
		mounter, err := NewFakeMounter()
		if err != nil {
			t.Fatalf("failed to get fake mounter: %v", err)
		}
		d.useAZNFSForNFSMounts = false
		d.enableAzurefileProxy = false
		if test.enableAZNFSForNFSMounts {
			d.WithEnableAznfsForNFSMounts()
		}
		if test.shouldEnableProxy {
			d.enableAzurefileProxy = true
		}

		if runtime.GOOS != "windows" {
			fakeExec := &testingexec.FakeExec{ExactOrder: true}
			for _, script := range test.execScripts {
				fakeCmd := &testingexec.FakeCmd{}
				cmdAction := makeFakeCmd(fakeCmd, script.command, script.args...)
				outputAction := makeFakeOutput(script.output, script.err)
				fakeCmd.CombinedOutputScript = append(fakeCmd.CombinedOutputScript, outputAction)
				fakeExec.CommandScript = append(fakeExec.CommandScript, cmdAction)
			}
			mounter.Exec = fakeExec
		}

		d.mounter = mounter
		if test.expectedSource != "" {
			mounter.Interface = mount.NewFakeMounter(nil)
		}
		clientFactory := mock_azclient.NewMockClientFactory(ctrl)
		mockAccountClient := mock_accountclient.NewMockInterface(ctrl)
		clientFactory.EXPECT().GetAccountClientForSub(gomock.Any()).Return(mockAccountClient, nil).AnyTimes()
		storageEndpointSuffix := test.storageEndpointSuffix
		if storageEndpointSuffix == "" {
			storageEndpointSuffix = defaultStorageEndPointSuffix
		}
		d.cloud = &storage.AccountRepo{
			Environment:          &azclient.Environment{StorageEndpointSuffix: storageEndpointSuffix},
			NetworkClientFactory: clientFactory,
			ComputeClientFactory: clientFactory,
		}

		_, err = d.NodeStageVolume(context.Background(), test.req)
		if test.expectedSource != "" && assert.NoError(t, err, test.desc) {
			mounts, listErr := mounter.List()
			assert.NoError(t, listErr)
			found := false
			for _, point := range mounts {
				if point.Device == test.expectedSource {
					found = true
				}
			}
			assert.True(t, found, "mount source %q not found: %+v", test.expectedSource, mounts)
		}
		// separate assertion for flaky error messages
		if test.flakyWindowsErrorMessage != "" && runtime.GOOS == "windows" {
			if !matchFlakyWindowsError(err, test.flakyWindowsErrorMessage) {
				t.Errorf("test case: %s, \nUnexpected error: %v\nExpected error: %v", test.desc, err, test.flakyWindowsErrorMessage)
			}
		} else {
			if !testutil.AssertError(err, &test.expectedErr) {
				t.Errorf("test case: %s, \nUnexpected error: %v\nExpected error: %v", test.desc, err, test.expectedErr.GetExpectedError())
			}
		}
		if test.cleanup != nil {
			test.cleanup()
		}
	}

	// Clean up
	err := os.RemoveAll(sourceTest)
	assert.NoError(t, err)
	err = os.RemoveAll(proxyMount)
	assert.NoError(t, err)
	err = os.RemoveAll(errorMountSensSource)
	assert.NoError(t, err)
}

func TestValidateInlineSMBMountOptions(t *testing.T) {
	tests := []struct {
		desc          string
		mountOptions  []string
		expectedError string
	}{
		{
			desc:         "empty options",
			mountOptions: []string{"", "  "},
		},
		{
			desc:         "options without values",
			mountOptions: []string{"ro", "nosharesock"},
		},
		{
			desc: "allowed options",
			mountOptions: []string{
				"acdirmax=30,acregmax=30,actimeo=30,cache=strict,closetimeo=0",
				"dir_mode=0777,file_mode=0777,gid=1000,max_channels=4",
				"mfsymlinks,nobrl,nosharesock,ro,sloppy,uid=1000,vers=3.1.1",
			},
		},
		{
			desc:         "read-write override",
			mountOptions: []string{"rw"},
		},
		{
			desc:          "bind option",
			mountOptions:  []string{"bind"},
			expectedError: `mount option "bind" is not supported for ephemeral volumes`,
		},
		{
			desc:          "recursive bind option",
			mountOptions:  []string{"rbind"},
			expectedError: `mount option "rbind" is not supported for ephemeral volumes`,
		},
		{
			desc:          "cred option",
			mountOptions:  []string{"cred=/tmp/credentials"},
			expectedError: `mount option "cred" is not supported for ephemeral volumes`,
		},
		{
			desc:          "credentials option with arbitrary path",
			mountOptions:  []string{"credentials=/proc/self/fd/0"},
			expectedError: `mount option "credentials" is not supported for ephemeral volumes`,
		},
		{
			desc:          "mixed case and whitespace",
			mountOptions:  []string{" CREDENTIALS = /dev/zero "},
			expectedError: `mount option "CREDENTIALS" is not supported for ephemeral volumes`,
		},
		{
			desc:          "addr option",
			mountOptions:  []string{"addr=203.0.113.10"},
			expectedError: `mount option "addr" is not supported for ephemeral volumes`,
		},
		{
			desc:          "packed IP option",
			mountOptions:  []string{"nosharesock,ip=203.0.113.10"},
			expectedError: `mount option "ip" is not supported for ephemeral volumes`,
		},
		{
			desc:          "packed mixed case UNC option",
			mountOptions:  []string{"ro, UNC = //attacker/share"},
			expectedError: `mount option "UNC" is not supported for ephemeral volumes`,
		},
		{
			desc:          "target alias",
			mountOptions:  []string{"target=//attacker/share"},
			expectedError: `mount option "target" is not supported for ephemeral volumes`,
		},
		{
			desc:          "path alias",
			mountOptions:  []string{"path=//attacker/share"},
			expectedError: `mount option "path" is not supported for ephemeral volumes`,
		},
		{
			desc:          "Kerberos security option",
			mountOptions:  []string{"sec=krb5"},
			expectedError: `mount option "sec" is not supported for ephemeral volumes`,
		},
		{
			desc:          "credential UID option",
			mountOptions:  []string{"cruid=0"},
			expectedError: `mount option "cruid" is not supported for ephemeral volumes`,
		},
		{
			desc:          "upcall target option",
			mountOptions:  []string{"upcall_target=mount"},
			expectedError: `mount option "upcall_target" is not supported for ephemeral volumes`,
		},
		{
			desc:          "CIFS ACL option",
			mountOptions:  []string{"cifsacl"},
			expectedError: `mount option "cifsacl" is not supported for ephemeral volumes`,
		},
		{
			desc:          "mode from SID option",
			mountOptions:  []string{"modefromsid"},
			expectedError: `mount option "modefromsid" is not supported for ephemeral volumes`,
		},
		{
			desc:         "unknown option is not denied",
			mountOptions: []string{"unknown=value"},
		},
		{
			desc:          "non-ASCII option key",
			mountOptions:  []string{"rb\u0130nd"},
			expectedError: "non-ASCII mount option key \"rb\u0130nd\" is not supported for ephemeral volumes",
		},
		{
			desc:          "packed non-ASCII option key",
			mountOptions:  []string{"ro,\u017fec=krb5"},
			expectedError: "non-ASCII mount option key \"\u017fec\" is not supported for ephemeral volumes",
		},
		{
			desc:          "invalid UTF-8 option key",
			mountOptions:  []string{"custom\xff=value"},
			expectedError: `non-ASCII mount option key "custom\xff" is not supported for ephemeral volumes`,
		},
		{
			desc:         "Unicode option value",
			mountOptions: []string{"unknown=\u0130\u017f\u212a"},
		},
	}

	for _, test := range tests {
		t.Run(test.desc, func(t *testing.T) {
			err := validateInlineSMBMountOptions(test.mountOptions)
			if test.expectedError == "" {
				assert.NoError(t, err)
			} else {
				assert.EqualError(t, err, test.expectedError)
			}
		})
	}
}

func TestValidateInlineVolumeServer(t *testing.T) {
	tests := []struct {
		desc          string
		server        string
		accountName   string
		suffix        string
		expectedError string
	}{
		{
			desc:        "public endpoint",
			server:      "account.file.core.windows.net",
			accountName: "account",
			suffix:      "core.windows.net",
		},
		{
			desc:        "private link endpoint",
			server:      "account.privatelink.file.core.windows.net",
			accountName: "account",
			suffix:      "core.windows.net",
		},
		{
			desc:        "AFS endpoint",
			server:      "account.afs.core.windows.net",
			accountName: "account",
			suffix:      "core.windows.net",
		},
		{
			desc:        "secondary endpoint",
			server:      "account-secondary.file.core.windows.net",
			accountName: "account",
			suffix:      "core.windows.net",
		},
		{
			desc:        "sovereign cloud endpoint",
			server:      "account.file.core.chinacloudapi.cn",
			accountName: "account",
			suffix:      "core.chinacloudapi.cn",
		},
		{
			desc:        "Azure DNS zone endpoint",
			server:      "account.z32.file.storage.azure.net",
			accountName: "account",
			suffix:      "core.windows.net",
		},
		{
			desc:        "private Azure DNS zone endpoint",
			server:      "account.z1.privatelink.afs.storage.azure.net",
			accountName: "account",
			suffix:      "core.windows.net",
		},
		{
			desc:        "case insensitive endpoint",
			server:      "ACCOUNT.FILE.CORE.WINDOWS.NET",
			accountName: "Account",
			suffix:      ".CORE.WINDOWS.NET.",
		},
		{
			desc:        "trailing DNS dot",
			server:      "account.file.core.windows.net.",
			accountName: "account",
			suffix:      "core.windows.net",
		},
		{
			desc:        "DNS zone endpoint with trailing slash",
			server:      "account.z32.file.storage.azure.net/",
			accountName: "account",
			suffix:      "core.windows.net",
		},
		{
			desc:          "empty server",
			accountName:   "account",
			suffix:        "core.windows.net",
			expectedError: `invalid server "": hostname is required`,
		},
		{
			desc:          "leading whitespace",
			server:        " account.file.core.windows.net",
			accountName:   "account",
			suffix:        "core.windows.net",
			expectedError: `invalid server " account.file.core.windows.net": hostname contains an invalid character`,
		},
		{
			desc:          "IP address",
			server:        "10.0.0.1",
			accountName:   "account",
			suffix:        "core.windows.net",
			expectedError: `invalid server "10.0.0.1": IP addresses are not allowed`,
		},
		{
			desc:          "HTTPS IP address still rejected by parser",
			server:        "https://203.0.113.10",
			accountName:   "account",
			suffix:        "core.windows.net",
			expectedError: `invalid server "https://203.0.113.10": IP addresses are not allowed`,
		},
		{
			desc:          "explicit port",
			server:        "account.file.core.windows.net:445",
			accountName:   "account",
			suffix:        "core.windows.net",
			expectedError: `invalid server "account.file.core.windows.net:445": hostname contains an invalid character`,
		},
		{
			desc:          "path",
			server:        "account.file.core.windows.net/share",
			accountName:   "account",
			suffix:        "core.windows.net",
			expectedError: `invalid server "account.file.core.windows.net/share": paths are not allowed`,
		},
		{
			desc:          "wrong account",
			server:        "other.file.core.windows.net",
			accountName:   "account",
			suffix:        "core.windows.net",
			expectedError: `invalid server "other.file.core.windows.net": hostname must match storage account "account" in the configured Azure cloud`,
		},
		{
			desc:          "NFS path still rejected by parser",
			server:        "account.file.core.windows.net:/path-to-share",
			accountName:   "account",
			suffix:        "core.windows.net",
			expectedError: `invalid server "account.file.core.windows.net:/path-to-share": paths are not allowed`,
		},
		{
			desc:          "custom hostname still rejected by account restrictions",
			server:        "us.bank-dns.com",
			accountName:   "account",
			suffix:        "core.windows.net",
			expectedError: `invalid server "us.bank-dns.com": hostname must match storage account "account" in the configured Azure cloud`,
		},
		{
			desc:          "wrong cloud suffix",
			server:        "account.file.example.com",
			accountName:   "account",
			suffix:        "core.windows.net",
			expectedError: `invalid server "account.file.example.com": hostname must match storage account "account" in the configured Azure cloud`,
		},
		{
			desc:          "invalid Azure DNS zone",
			server:        "account.z0.file.storage.azure.net",
			accountName:   "account",
			suffix:        "core.windows.net",
			expectedError: `invalid server "account.z0.file.storage.azure.net": hostname must match storage account "account" in the configured Azure cloud`,
		},
		{
			desc:          "Azure DNS zone unavailable in sovereign cloud",
			server:        "account.z32.file.storage.azure.net",
			accountName:   "account",
			suffix:        "core.chinacloudapi.cn",
			expectedError: `invalid server "account.z32.file.storage.azure.net": hostname must match storage account "account" in the configured Azure cloud`,
		},
		{
			desc:          "empty account",
			server:        "account.file.core.windows.net",
			suffix:        "core.windows.net",
			expectedError: "invalid server configuration: account name or storage endpoint suffix is empty",
		},
		{
			desc:          "empty suffix",
			server:        "account.file.core.windows.net",
			accountName:   "account",
			expectedError: "invalid server configuration: account name or storage endpoint suffix is empty",
		},
	}

	for _, test := range tests {
		t.Run(test.desc, func(t *testing.T) {
			err := validateInlineVolumeServer(test.server, test.accountName, test.suffix)
			if test.expectedError == "" {
				assert.NoError(t, err)
			} else {
				assert.EqualError(t, err, test.expectedError)
			}
		})
	}
}

func TestValidateInlineVolumeServerFormat(t *testing.T) {
	tests := []struct {
		name        string
		server      string
		errorString string
	}{
		{name: "normalized hostname", server: "ACCOUNT.FILE.CORE.WINDOWS.NET."},
		{name: "custom hostname format", server: "files.example.com"},
		{name: "custom bank hostname", server: "us.bank-dns.com"},
		{name: "custom cloud hostname", server: "storage.siemens.cloud"},
		{name: "custom directory hostname", server: "storage.sbicdirectory.com"},
		{name: "single label hostname", server: "literalstorageaccountname"},
		{name: "trailing slash", server: "account.file.core.windows.net/"},
		{name: "share suffix", server: "account.file.core.windows.net/share"},
		{name: "nested share suffix", server: "literalstorageaccountname/share/folder_1/file.txt"},
		{name: "NFS suffix", server: "account.file.core.windows.net:/path-to-share"},
		{name: "NFS root", server: "account.file.core.windows.net:/"},
		{name: "NFS account and share path", server: "account.file.core.windows.net:/f80c3617ffe9d4f8792e717/pvcn-1278c468-6572-4118-a9ca-b2c1d3068e05"},
		{name: "HTTPS NFS account and share path", server: "https://f80c3617ffe9d4f8792e717.file.core.windows.net:/f80c3617ffe9d4f8792e717/pvcn-1278c468-6572-4118-a9ca-b2c1d3068e05"},
		{name: "HTTPS NFS root", server: "https://f80c3617ffe9d4f8792e717.file.core.windows.net:/"},
		{name: "IPv4 address", server: "203.0.113.10"},
		{name: "HTTPS IPv4 address", server: "https://203.0.113.10"},
		{name: "IPv4 NFS path", server: "203.0.113.10:/account/share"},
		{name: "HTTPS IPv4 NFS path", server: "https://203.0.113.10:/account/share"},
		{name: "HTTPS custom DNS", server: "https://us.bank-dns.com"},
		{name: "backslash path", server: `account.file.core.windows.net\share`, errorString: "backslashes are not allowed"},
		{name: "URL", server: "https://account.file.core.windows.net"},
		{name: "case insensitive HTTPS URL", server: "HTTPS://ACCOUNT.FILE.CORE.WINDOWS.NET"},
		{name: "URL with path", server: "https://account.file.core.windows.net/share"},
		{name: "URL with trailing slash", server: "https://account.file.core.windows.net/"},
		{name: "HTTP URL", server: "http://account.file.core.windows.net/share", errorString: "only HTTPS endpoints are allowed"},
		{name: "file URL", server: "file:///var/lib/kubelet", errorString: "only HTTPS endpoints are allowed"},
		{name: "UNC path", server: `\\account.file.core.windows.net\share`, errorString: "backslashes are not allowed"},
		{name: "empty hostname", server: "", errorString: "hostname is required"},
		{name: "absolute host path", server: "/var/lib/kubelet/pods/writer/volumes/kubernetes.io~empty-dir/scratch/", errorString: "hostname is required"},
		{name: "option prefixed host path", server: "-aT/var/lib/kubelet/pods/writer/scratch/", errorString: "must not start or end with a hyphen"},
		{name: "missing NFS hostname", server: ":/var/lib/kubelet", errorString: "hostname is required"},
		{name: "path with option separator", server: "files.example.com/share,bind", errorString: "path contains an invalid character"},
		{name: "path with space", server: "files.example.com/share extra", errorString: "path contains an invalid character"},
		{name: "path with newline", server: "files.example.com/share\nextra", errorString: "path contains an invalid character"},
		{name: "path with NUL", server: "files.example.com/share\x00", errorString: "path contains an invalid character"},
		{name: "encoded path suffix", server: "files.example.com/share%2fother", errorString: "path contains an invalid character"},
		{name: "path with colon", server: "files.example.com/share:/other", errorString: "path contains an invalid character"},
		{name: "multiple NFS separators", server: "files.example.com::/share", errorString: "hostname contains an invalid character"},
		{name: "parent path segment", server: "files.example.com/share/../other", errorString: "relative path segments are not allowed"},
		{name: "current path segment", server: "files.example.com/./share", errorString: "relative path segments are not allowed"},
		{name: "userinfo", server: "user@account.file.core.windows.net", errorString: "invalid character"},
		{name: "empty port", server: "account.file.core.windows.net:", errorString: "invalid character"},
		{name: "empty query", server: "account.z32.file.storage.azure.net?", errorString: "query strings and fragments are not allowed"},
		{name: "empty fragment", server: "account.z32.file.storage.azure.net#", errorString: "query strings and fragments are not allowed"},
		{name: "option delimiter", server: "account.z32.file.storage.azure.net,option=value", errorString: "invalid character"},
		{name: "embedded space", server: "account.file.core.windows.net extra", errorString: "invalid server"},
		{name: "tab", server: "account\t.file.core.windows.net", errorString: "invalid server"},
		{name: "newline", server: "account\n.file.core.windows.net", errorString: "invalid server"},
		{name: "NUL", server: "account\x00.file.core.windows.net", errorString: "invalid server"},
		{name: "encoded path", server: "account.file.core.windows.net%2fshare", errorString: "invalid server"},
		{name: "Unicode hostname", server: "acc\u043eunt.file.core.windows.net", errorString: "invalid character"},
		{name: "leading hyphen", server: "-account.file.core.windows.net", errorString: "must not start or end with a hyphen"},
		{name: "empty label", server: "account..file.core.windows.net", errorString: "hostname labels"},
		{name: "oversized label", server: strings.Repeat("a", 64) + ".file.core.windows.net", errorString: "hostname labels"},
		{name: "oversized hostname", server: strings.Repeat(strings.Repeat("a", 63)+".", 4), errorString: "hostname exceeds"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := validateInlineVolumeServerFormat(test.server)
			if test.errorString != "" {
				if assert.Error(t, err) {
					assert.Contains(t, err.Error(), test.errorString)
				}
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestValidateInlineVolumeServerHTTPS(t *testing.T) {
	tests := []struct {
		server string
		valid  bool
	}{
		{server: "https://account.file.core.windows.net", valid: true},
		{server: "HTTPS://ACCOUNT.FILE.CORE.WINDOWS.NET", valid: true},
		{server: "https://account.z32.file.storage.azure.net", valid: true},
		{server: "http://account.file.core.windows.net"},
		{server: "https://other.file.core.windows.net"},
		{server: "https://account.file.core.windows.net/", valid: true},
		{server: "https://account.file.core.windows.net/share"},
		{server: "https://user@account.file.core.windows.net"},
		{server: "https://account.file.core.windows.net:443"},
		{server: "https://account.file.core.windows.net?"},
		{server: "https://account.file.core.windows.net#"},
		{server: "https://account.file.core.windows.net%2fshare"},
	}
	for _, test := range tests {
		t.Run(test.server, func(t *testing.T) {
			err := validateInlineVolumeServer(test.server, "account", defaultStorageEndPointSuffix)
			if test.valid {
				assert.NoError(t, err)
			} else {
				assert.Error(t, err)
			}
		})
	}
}

func TestNodeUnstageVolume(t *testing.T) {
	var (
		errorTarget = testutil.GetWorkDirPath("error_is_likely_target", t)
		targetFile  = testutil.GetWorkDirPath("abc.go", t)
	)
	d := NewFakeDriver()
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	clientFactory := mock_azclient.NewMockClientFactory(ctrl)
	d.cloud = &storage.AccountRepo{
		Environment:          &azclient.Environment{StorageEndpointSuffix: "test_suffix"},
		ComputeClientFactory: clientFactory,
		NetworkClientFactory: clientFactory,
	}
	mockDirectVolume := NewMockDirectVolume(ctrl)
	d.directVolume = mockDirectVolume

	tests := []struct {
		desc         string
		setup        func()
		req          *csi.NodeUnstageVolumeRequest
		skipOnDarwin bool
		expectedErr  testutil.TestError
		cleanup      func()
	}{
		{
			desc: "[Error] Volume ID missing",
			req:  &csi.NodeUnstageVolumeRequest{StagingTargetPath: targetTest},
			expectedErr: testutil.TestError{
				DefaultError: status.Error(codes.InvalidArgument, "Volume ID missing in request"),
			},
		},
		{
			desc: "[Error] Target missing",
			req:  &csi.NodeUnstageVolumeRequest{VolumeId: "vol_1"},
			expectedErr: testutil.TestError{
				DefaultError: status.Error(codes.InvalidArgument, "Staging target not provided"),
			},
		},
		{
			desc: "[Error] Volume operation in progress",
			setup: func() {
				d.volumeLocks.TryAcquire(fmt.Sprintf("%s-%s", "vol_1", targetFile))
			},
			req: &csi.NodeUnstageVolumeRequest{StagingTargetPath: targetFile, VolumeId: "vol_1"},
			expectedErr: testutil.TestError{
				DefaultError: status.Error(codes.Aborted, fmt.Sprintf(volumeOperationAlreadyExistsFmt, "vol_1")),
			},
			cleanup: func() {
				d.volumeLocks.Release(fmt.Sprintf("%s-%s", "vol_1", targetFile))
			},
		},
		{
			desc:         "[Error] CleanupMountPoint error mocked by IsLikelyNotMountPoint",
			req:          &csi.NodeUnstageVolumeRequest{StagingTargetPath: errorTarget, VolumeId: "vol_1"},
			skipOnDarwin: true,
			expectedErr: testutil.TestError{
				DefaultError: status.Error(codes.Internal, fmt.Sprintf("failed to unmount staging target %v: fake IsLikelyNotMountPoint: fake error", errorTarget)),
			},
			setup: func() {
				if runtime.GOOS == "windows" {
					d.isKataNode = true
					mockDirectVolume.EXPECT().Remove(errorTarget).Return(nil)
				}
			},
		},
		{
			desc: "[Success] Valid request",
			req:  &csi.NodeUnstageVolumeRequest{StagingTargetPath: targetFile, VolumeId: "vol_1"},
			setup: func() {
				d.isKataNode = true
				mockDirectVolume.EXPECT().Remove(targetFile).Return(nil)
			},
			expectedErr: testutil.TestError{},
		},
	}

	// Setup
	_ = makeDir(errorTarget, 0755)
	mounter, err := NewFakeMounter()
	if err != nil {
		t.Fatalf("failed to get fake mounter: %v", err)
	}
	if runtime.GOOS != "windows" {
		mounter.Exec = &testingexec.FakeExec{ExactOrder: true}
	}
	d.mounter = mounter

	for _, test := range tests {

		if test.setup != nil {
			test.setup()
		}
		if test.skipOnDarwin && runtime.GOOS == "darwin" {
			continue
		}
		_, err := d.NodeUnstageVolume(context.Background(), test.req)
		if !testutil.AssertError(err, &test.expectedErr) {
			t.Errorf("Desc: %v\nUnexcpected error: %v\nExpected: %v", test.desc, err, test.expectedErr.GetExpectedError())
		}
		if test.cleanup != nil {
			test.cleanup()
		}
	}

	// Clean up
	err = os.RemoveAll(errorTarget)
	assert.NoError(t, err)
}

func TestNodeGetVolumeStats(t *testing.T) {
	nonexistedPath := "/not/a/real/directory"
	fakePath := "/tmp/fake-volume-path"

	tests := []struct {
		desc        string
		req         *csi.NodeGetVolumeStatsRequest
		expectedErr error
	}{
		{
			desc:        "[Error] Volume ID missing",
			req:         &csi.NodeGetVolumeStatsRequest{VolumePath: targetTest},
			expectedErr: status.Error(codes.InvalidArgument, "NodeGetVolumeStats volume ID was empty"),
		},
		{
			desc:        "[Error] VolumePath missing",
			req:         &csi.NodeGetVolumeStatsRequest{VolumeId: "vol_1"},
			expectedErr: status.Error(codes.InvalidArgument, "NodeGetVolumeStats volume path was empty"),
		},
		{
			desc:        "[Error] Incorrect volume path",
			req:         &csi.NodeGetVolumeStatsRequest{VolumePath: nonexistedPath, VolumeId: "vol_1"},
			expectedErr: status.Errorf(codes.NotFound, "path /not/a/real/directory does not exist"),
		},
		{
			desc:        "[Success] Standard success",
			req:         &csi.NodeGetVolumeStatsRequest{VolumePath: fakePath, VolumeId: "vol_1"},
			expectedErr: nil,
		},
	}

	// Setup
	_ = makeDir(fakePath, 0755)
	d := NewFakeDriver()
	d.cloud = &storage.AccountRepo{
		Environment: &azclient.Environment{StorageEndpointSuffix: "test_suffix"},
	}
	for _, test := range tests {
		if runtime.GOOS == "darwin" {
			continue
		}
		_, err := d.NodeGetVolumeStats(context.Background(), test.req)
		//t.Errorf("[debug] error: %v\n metrics: %v", err, metrics)
		if !reflect.DeepEqual(err, test.expectedErr) {
			t.Errorf("desc: %v, expected error: %v, actual error: %v", test.desc, test.expectedErr, err)
		}
	}

	// Clean up
	err := os.RemoveAll(fakePath)
	assert.NoError(t, err)
}

func TestEnsureMountPoint(t *testing.T) {
	errorTarget := "./error_is_likely_target"
	alreadyExistTarget := "./false_is_likely_exist_target"
	falseTarget := "./false_is_likely_target"
	azureFile := "./azure.go"

	tests := []struct {
		desc                 string
		target               string
		shouldUnmount        bool
		expectedErr          error
		expectedUnmountCount uint
	}{
		{
			desc:                 "[Error] Mocked by IsLikelyNotMountPoint",
			target:               errorTarget,
			shouldUnmount:        true,
			expectedErr:          fmt.Errorf("fake IsLikelyNotMountPoint: fake error"),
			expectedUnmountCount: 0, // If IsLikelyNotMountPoint returns error, unmount should not be called
		},
		{
			desc:                 "[Error] Error opening file",
			target:               falseTarget,
			shouldUnmount:        true,
			expectedErr:          &os.PathError{Op: "open", Path: "./false_is_likely_target", Err: syscall.ENOENT},
			expectedUnmountCount: 1,
		},
		{
			desc:                 "[Error] Not a directory",
			target:               azureFile,
			shouldUnmount:        true,
			expectedErr:          &os.PathError{Op: "mkdir", Path: "./azure.go", Err: syscall.ENOTDIR},
			expectedUnmountCount: 0,
		},
		{
			desc:                 "[Success] Successful run",
			target:               targetTest,
			shouldUnmount:        true,
			expectedErr:          nil,
			expectedUnmountCount: 0,
		},
		{
			desc:                 "[Success] Already existing mount",
			target:               alreadyExistTarget,
			shouldUnmount:        true,
			expectedErr:          nil,
			expectedUnmountCount: 0,
		},
		{
			desc:                 "[Error] Opening file with shouldUnmount false",
			target:               falseTarget,
			shouldUnmount:        false,
			expectedErr:          &os.PathError{Op: "open", Path: "./false_is_likely_target", Err: syscall.ENOENT},
			expectedUnmountCount: 0, // Since Unmount flag is false, unmount count should be 0
		},
		{
			desc:                 "[Error] Opening file with shouldUnmount false and unmount will return error shouldn't alter expected error",
			target:               falseTarget,
			shouldUnmount:        false,
			expectedErr:          &os.PathError{Op: "open", Path: "./false_is_likely_target", Err: syscall.ENOENT},
			expectedUnmountCount: 0,
		},
		{
			desc:                 "[Success] Successful run with shouldUnmount false",
			target:               targetTest,
			shouldUnmount:        false,
			expectedErr:          nil,
			expectedUnmountCount: 0,
		},
	}

	// Setup
	_ = makeDir(alreadyExistTarget, 0755)
	d := NewFakeDriver()
	fakeMounter := &fakeMounter{}
	fakeExec := &testingexec.FakeExec{ExactOrder: true}
	d.mounter = &mount.SafeFormatAndMount{
		Interface: fakeMounter,
		Exec:      fakeExec,
	}

	for _, test := range tests {
		_, err := d.ensureMountPoint(test.target, 0777, test.shouldUnmount, false)
		if !reflect.DeepEqual(err, test.expectedErr) {
			t.Errorf("[%s]: Unexpected Error: %v, expected error: %v", test.desc, err, test.expectedErr)
		}
		if fakeMounter.unmountCount != test.expectedUnmountCount {
			t.Errorf("[%s]: Unexpected unmount count: %d, expected: %d", test.desc, fakeMounter.unmountCount, test.expectedUnmountCount)
		}
		// Reset unmount count before each test case
		fakeMounter.unmountCount = 0
	}

	// Clean up
	err := os.RemoveAll(alreadyExistTarget)
	assert.NoError(t, err)
	err = os.RemoveAll(targetTest)
	assert.NoError(t, err)
}

func TestEnsureMountPointEphemeralLogVerbosity(t *testing.T) {
	// The "already mounted to target ..." log is demoted to V(6) for the
	// ephemeral (CSI inline) volume path to avoid flooding logs on kubelet
	// republish reconciles. Non-ephemeral callers must keep V(2) visibility.
	alreadyMountedTarget := "./false_is_likely_ephemeral_target"
	_ = makeDir(alreadyMountedTarget, 0755)
	defer func() { _ = os.RemoveAll(alreadyMountedTarget) }()

	d := NewFakeDriver()
	fakeMounter := &fakeMounter{}
	fakeExec := &testingexec.FakeExec{ExactOrder: true}
	d.mounter = &mount.SafeFormatAndMount{
		Interface: fakeMounter,
		Exec:      fakeExec,
	}

	buf := new(bytes.Buffer)
	// klog defaults to logtostderr=true, which bypasses SetOutput. Disable it
	// so the buffer captures the log output.
	klog.LogToStderr(false)
	defer klog.LogToStderr(true)
	klog.SetOutput(buf)
	defer klog.SetOutput(io.Discard)
	var vLevel klog.Level
	defer func() { _ = vLevel.Set("0") }()

	tests := []struct {
		name         string
		v            string
		ephemeralVol bool
		expectLog    bool
	}{
		{
			name:         "non-ephemeral: already-mounted log is visible at V(2)",
			v:            "2",
			ephemeralVol: false,
			expectLog:    true,
		},
		{
			name:         "ephemeral: already-mounted log is suppressed at V(2)",
			v:            "2",
			ephemeralVol: true,
			expectLog:    false,
		},
		{
			name:         "ephemeral: already-mounted log is visible at V(6)",
			v:            "6",
			ephemeralVol: true,
			expectLog:    true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_ = vLevel.Set(test.v)
			buf.Reset()

			// shouldUnmount=false hits the fast "already mounted" branch.
			_, err := d.ensureMountPoint(alreadyMountedTarget, 0777, false, test.ephemeralVol)
			assert.NoError(t, err)
			klog.Flush()

			if test.expectLog {
				assert.Contains(t, buf.String(), "already mounted to target")
			} else {
				assert.NotContains(t, buf.String(), "already mounted to target")
			}
		})
	}
}

func TestMakeDir(t *testing.T) {
	//Successfully create directory
	err := makeDir(targetTest, 0755)
	assert.NoError(t, err)

	//Failed case
	err = makeDir("./azure.go", 0755)
	var e *os.PathError
	if !errors.As(err, &e) {
		t.Errorf("Unexpected Error: %v", err)
	}

	// Remove the directory created
	err = os.RemoveAll(targetTest)
	assert.NoError(t, err)
}

func TestNodeExpandVolume(t *testing.T) {
	d := NewFakeDriver()
	req := csi.NodeExpandVolumeRequest{}
	resp, err := d.NodeExpandVolume(context.Background(), &req)
	assert.Nil(t, resp)
	if !reflect.DeepEqual(err, status.Error(codes.Unimplemented, "")) {
		t.Errorf("Unexpected error: %v", err)
	}
}

func TestCheckGidPresentInMountFlags(t *testing.T) {
	tests := []struct {
		desc       string
		MountFlags []string
		result     bool
	}{
		{
			desc:       "[Success] Gid present in mount flags",
			MountFlags: []string{"gid=3000"},
			result:     true,
		},
		{
			desc:       "[Success] Gid not present in mount flags",
			MountFlags: []string{},
			result:     false,
		},
	}

	for _, test := range tests {
		gIDPresent := checkGidPresentInMountFlags(test.MountFlags)
		if gIDPresent != test.result {
			t.Errorf("[%s]: Expected result : %t, Actual result: %t", test.desc, test.result, gIDPresent)
		}
	}

}

func TestNodePublishVolumeIdempotentMount(t *testing.T) {
	if runtime.GOOS == "windows" || os.Getuid() != 0 {
		return
	}
	_ = makeDir(sourceTest, 0755)
	_ = makeDir(targetTest, 0755)
	d := NewFakeDriver()
	d.mounter = &mount.SafeFormatAndMount{
		Interface: mount.New(""),
		Exec:      exec.New(),
	}

	volumeCap := csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER}
	req := csi.NodePublishVolumeRequest{VolumeCapability: &csi.VolumeCapability{AccessMode: &volumeCap},
		VolumeId:          "vol_1",
		TargetPath:        targetTest,
		StagingTargetPath: sourceTest,
		Readonly:          true}

	_, err := d.NodePublishVolume(context.Background(), &req)
	assert.NoError(t, err)
	_, err = d.NodePublishVolume(context.Background(), &req)
	assert.NoError(t, err)

	// ensure the target not be mounted twice
	targetAbs, err := filepath.Abs(targetTest)
	assert.NoError(t, err)

	mountList, err := d.mounter.List()
	assert.NoError(t, err)
	mountPointNum := 0
	for _, mountPoint := range mountList {
		if mountPoint.Path == targetAbs {
			mountPointNum++
		}
	}
	assert.Equal(t, 1, mountPointNum)
	err = d.mounter.Unmount(targetTest)
	assert.NoError(t, err)
	_ = d.mounter.Unmount(targetTest)
	err = os.RemoveAll(sourceTest)
	assert.NoError(t, err)
	err = os.RemoveAll(targetTest)
	assert.NoError(t, err)
}

func TestShouldUseServiceAccountToken(t *testing.T) {
	tests := []struct {
		name   string
		attrib map[string]string
		expect bool
	}{
		{
			name:   "witoken true",
			attrib: map[string]string{mountWithWITokenField: trueValue},
			expect: true,
		},
		{
			name: "clientID without managed identity",
			attrib: map[string]string{
				clientIDField:                 "client-id",
				mountWithManagedIdentityField: "",
			},
			expect: true,
		},
		{
			name: "clientID with managed identity true",
			attrib: map[string]string{
				clientIDField:                 "client-id",
				mountWithManagedIdentityField: "True",
			},
			expect: false,
		},
		{
			name:   "no wi configuration",
			attrib: map[string]string{},
			expect: false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result := shouldUseServiceAccountToken(test.attrib)
			if result != test.expect {
				t.Fatalf("shouldUseServiceAccountToken() = %t, want %t for attrib %v", result, test.expect, test.attrib)
			}
		})
	}
}

func makeFakeCmd(fakeCmd *testingexec.FakeCmd, cmd string, args ...string) testingexec.FakeCommandAction {
	c := cmd
	a := args
	return func(_ string, _ ...string) exec.Cmd {
		return testingexec.InitFakeCmd(fakeCmd, c, a...)
	}
}

func makeFakeOutput(output string, err error) testingexec.FakeAction {
	o := output
	return func() ([]byte, []byte, error) {
		return []byte(o), nil, err
	}
}

func TestSetCredentialCacheWithOAuthToken(t *testing.T) {
	tests := []struct {
		desc          string
		volumeContext map[string]string
		setupDriver   func(d *Driver)
		expectedErr   string
		expectSkip    bool
	}{
		{
			desc: "missing secretName",
			volumeContext: map[string]string{
				mountWithOAuthTokenField: "true",
			},
			expectedErr: "secretName is required",
		},
		{
			desc: "kubeClient is nil",
			volumeContext: map[string]string{
				secretNameField: "test-secret",
				serverNameField: "testaccount.file.core.windows.net",
			},
			setupDriver: func(d *Driver) {
				d.kubeClient = nil
			},
			expectedErr: "KubeClient is nil",
		},
		{
			desc: "oauthtoken missing in secret",
			volumeContext: map[string]string{
				secretNameField: "test-secret",
				serverNameField: "testaccount.file.core.windows.net",
			},
			setupDriver: func(d *Driver) {
				secret := &corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: "test-secret", Namespace: "default"},
					Data:       map[string][]byte{defaultSecretAccountName: []byte("testaccount")},
				}
				d.kubeClient = fake.NewSimpleClientset(secret)
			},
			expectedErr: fmt.Sprintf("%s not found in secret", defaultSecretOAuthToken),
		},
		{
			desc: "skip refresh when token SHA unchanged",
			volumeContext: map[string]string{
				secretNameField: "test-secret",
				serverNameField: "testaccount.file.core.windows.net",
			},
			setupDriver: func(d *Driver) {
				token := "test-oauth-token-value"
				secret := &corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: "test-secret", Namespace: "default"},
					Data: map[string][]byte{
						defaultSecretAccountName: []byte("testaccount"),
						defaultSecretOAuthToken:  []byte(token),
					},
				}
				d.kubeClient = fake.NewSimpleClientset(secret)
				// pre-populate SHA cache
				tokenSHA := fmt.Sprintf("%x", sha256.Sum256([]byte(token)))
				d.oauthTokenSHAMap.Store("testaccount.file.core.windows.net", tokenSHA)
			},
			expectSkip: true,
		},
	}

	for _, test := range tests {
		t.Run(test.desc, func(t *testing.T) {
			d := NewFakeDriver()
			if test.setupDriver != nil {
				test.setupDriver(d)
			}
			_, err := d.setCredentialCacheWithOAuthToken(context.Background(), "vol_1", test.volumeContext)
			if test.expectSkip {
				assert.NoError(t, err)
			} else if test.expectedErr != "" {
				assert.Error(t, err)
				assert.Contains(t, err.Error(), test.expectedErr)
			}
		})
	}
}

func TestGetKerberosHost(t *testing.T) {
	tests := []struct {
		name     string
		server   string
		expected string
	}{
		{
			name:     "canonical name is unchanged",
			server:   "acct.file.core.windows.net",
			expected: "acct.file.core.windows.net",
		},
		{
			name:     "privatelink name is canonicalized",
			server:   "acct.privatelink.file.core.windows.net",
			expected: "acct.file.core.windows.net",
		},
		{
			name:     "privatelink in China cloud",
			server:   "acct.privatelink.file.core.chinacloudapi.cn",
			expected: "acct.file.core.chinacloudapi.cn",
		},
		{
			name:     "privatelink in US government cloud",
			server:   "acct.privatelink.file.core.usgovcloudapi.net",
			expected: "acct.file.core.usgovcloudapi.net",
		},
		{
			name:     "empty server",
			server:   "",
			expected: "",
		},
		{
			name:     "custom endpoint without privatelink label",
			server:   "acct.file.example.com",
			expected: "acct.file.example.com",
		},
		{
			name:     "only strips first .privatelink.file. occurrence",
			server:   "acct.privatelink.file.privatelink.file.core.windows.net",
			expected: "acct.file.privatelink.file.core.windows.net",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := getKerberosHost(tc.server)
			if got != tc.expected {
				t.Errorf("getKerberosHost(%q) = %q, want %q", tc.server, got, tc.expected)
			}
		})
	}
}

func TestValidateDiskIsRegularFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("skipping symlink-based test on windows")
	}
	shareDir := t.TempDir()

	regularPath := filepath.Join(shareDir, "disk.vhd")
	if err := os.WriteFile(regularPath, []byte("data"), 0600); err != nil {
		t.Fatal(err)
	}

	// A CIFS-emulated symlink surfaces to the VFS as a symlink; model that with a
	// real symlink and assert the no-follow check rejects it regardless of target.
	symlinkPath := filepath.Join(shareDir, "link.vhd")
	if err := os.Symlink("/etc/hostname", symlinkPath); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		desc      string
		diskPath  string
		expectErr bool
	}{
		{desc: "regular file is accepted", diskPath: regularPath, expectErr: false},
		{desc: "missing file is tolerated", diskPath: filepath.Join(shareDir, "absent.vhd"), expectErr: false},
		{desc: "symlink is rejected", diskPath: symlinkPath, expectErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.desc, func(t *testing.T) {
			err := validateDiskIsRegularFile(tc.diskPath)
			if tc.expectErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

// fakeCredentialCacheCommand exercises the real command boundary without using
// Entra, Kerberos, or an installed azfilesauthmanager binary.
func fakeCredentialCacheCommand(t *testing.T) (string, func() int) {
	t.Helper()
	skipIfTestingOnWindows(t)
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	succeed := filepath.Join(dir, "succeed")
	script := "#!/bin/sh\nprintf 'call\\n' >> \"$AZUREFILE_TEST_AUTH_CALLS\"\nif [ ! -f \"$AZUREFILE_TEST_AUTH_SUCCESS\" ]; then\n  echo 'test authentication rejected'\n  exit 1\nfi\n"
	if err := os.WriteFile(filepath.Join(dir, "azfilesauthmanager"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("AZUREFILE_TEST_AUTH_CALLS", calls)
	t.Setenv("AZUREFILE_TEST_AUTH_SUCCESS", succeed)
	return succeed, func() int {
		t.Helper()
		data, err := os.ReadFile(calls)
		if os.IsNotExist(err) {
			return 0
		}
		if err != nil {
			t.Fatal(err)
		}
		return strings.Count(string(data), "call\n")
	}
}

func TestNodePublishVolumeWorkloadIdentityAuthenticationRetry(t *testing.T) {
	skipIfTestingOnWindows(t)
	for _, tokenSource := range []string{"volumeContext", "secrets", "both"} {
		for _, ephemeral := range []bool{false, true} {
			t.Run(fmt.Sprintf("tokenSource=%s/ephemeral=%t", tokenSource, ephemeral), func(t *testing.T) {
				succeed, authCalls := fakeCredentialCacheCommand(t)
				originalTokenDir := defaultAzureOAuthTokenDir
				defaultAzureOAuthTokenDir = t.TempDir()
				t.Cleanup(func() { defaultAzureOAuthTokenDir = originalTokenDir })
				d := NewFakeDriver()
				fakeMounter := mount.NewFakeMounter(nil)
				d.mounter = &mount.SafeFormatAndMount{Interface: fakeMounter}
				req := &csi.NodePublishVolumeRequest{
					VolumeId:         "rg#testaccount#testshare",
					TargetPath:       filepath.Join(t.TempDir(), "target"),
					VolumeCapability: &csi.VolumeCapability{AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}}},
					VolumeContext: map[string]string{
						mountWithWITokenField:    "true",
						mountPermissionsField:    "0755",
						clientIDField:            "test-client-id",
						tenantIDField:            "test-tenant-id",
						storageAccountField:      "testaccount",
						shareNameField:           "testshare",
						podUUIDField:             "test-pod-uid",
						ephemeralField:           fmt.Sprint(ephemeral),
						serviceAccountTokenField: `{"api://AzureADTokenExchange":{"token":"test-federated-token","expirationTimestamp":"2025-01-01T00:00:00Z"}}`,
					},
				}
				tokens := req.VolumeContext
				if tokenSource != "volumeContext" {
					req.Secrets = map[string]string{
						serviceAccountTokenField: req.VolumeContext[serviceAccountTokenField],
					}
					tokens = req.Secrets
					if tokenSource == "secrets" {
						delete(req.VolumeContext, serviceAccountTokenField)
					} else {
						req.VolumeContext[serviceAccountTokenField] = strings.ReplaceAll(req.VolumeContext[serviceAccountTokenField], "test-federated-token", "stale-context-token")
					}
				}
				tokenPath := filepath.Join(defaultAzureOAuthTokenDir, "test-client-id-testaccount-"+hashVolumeIDForTokenFile(req.VolumeId)+"-test-pod-uid")
				pendingPath := tokenPath + tokenFileTemporarySuffix
				for attempt := 1; attempt <= 2; attempt++ {
					_, err := d.NodePublishVolume(context.Background(), req)
					if assert.Error(t, err) {
						assert.Equal(t, codes.Internal, status.Code(err))
						assert.Contains(t, err.Error(), "setCredentialCache failed")
					}
					assert.Equal(t, attempt, authCalls(), "identical token must authenticate again after failure")
					assert.Empty(t, fakeMounter.GetLog(), "authentication failure must not mount the volume")
					assert.NoFileExists(t, tokenPath)
					token, err := os.ReadFile(pendingPath)
					assert.NoError(t, err)
					assert.Equal(t, "test-federated-token", string(token), "failed authentication leaves the token file for retry")
				}
				if err := os.WriteFile(succeed, nil, 0600); err != nil {
					t.Fatal(err)
				}
				_, err := d.NodePublishVolume(context.Background(), req)
				assert.NoError(t, err)
				assert.Equal(t, 3, authCalls())
				assert.NoFileExists(t, pendingPath)
				token, err := os.ReadFile(tokenPath)
				assert.NoError(t, err)
				assert.Equal(t, "test-federated-token", string(token))
				if runtime.GOOS == "darwin" {
					// SMBMount is a no-op on macOS. Seed the fake mount so the
					// republish below still exercises an already-mounted volume.
					assert.Empty(t, fakeMounter.GetLog())
					assert.NoError(t, fakeMounter.Mount("//testaccount.file.core.windows.net/testshare", req.TargetPath, cifs, nil))
				}
				assert.NotEmpty(t, fakeMounter.GetLog())
				mounted, err := d.ensureMountPoint(req.TargetPath, 0755, false, ephemeral)
				assert.NoError(t, err)
				assert.True(t, mounted, "republish must exercise an already-mounted volume")
				fakeMounter.ResetLog()
				_, err = d.NodePublishVolume(context.Background(), req)
				assert.NoError(t, err)
				assert.Equal(t, 3, authCalls(), "a successfully authenticated unchanged token must not repeat credential setup")
				assert.Empty(t, fakeMounter.GetLog(), "healthy republish should reuse the existing mount")
				tokens[serviceAccountTokenField] = strings.ReplaceAll(tokens[serviceAccountTokenField], "test-federated-token", "rotated-federated-token")
				if err := os.Remove(succeed); err != nil {
					t.Fatal(err)
				}
				_, err = d.NodePublishVolume(context.Background(), req)
				assert.ErrorContains(t, err, "setCredentialCache failed")
				assert.Equal(t, 4, authCalls())
				token, err = os.ReadFile(tokenPath)
				assert.NoError(t, err)
				assert.Equal(t, "test-federated-token", string(token), "failed rotation must preserve the last committed token")
				token, err = os.ReadFile(pendingPath)
				assert.NoError(t, err)
				assert.Equal(t, "rotated-federated-token", string(token))
				if err := os.WriteFile(succeed, nil, 0600); err != nil {
					t.Fatal(err)
				}
				_, err = d.NodePublishVolume(context.Background(), req)
				assert.NoError(t, err)
				assert.Equal(t, 5, authCalls())
				assert.NoFileExists(t, pendingPath)
				token, err = os.ReadFile(tokenPath)
				assert.NoError(t, err)
				assert.Equal(t, "rotated-federated-token", string(token))
				_, err = d.NodePublishVolume(context.Background(), req)
				assert.NoError(t, err)
				assert.Equal(t, 5, authCalls(), "committed rotation must deduplicate subsequent publishes")
				assert.Empty(t, fakeMounter.GetLog(), "rotation must not remount an existing volume")
				if tokenSource == "secrets" {
					assert.NotContains(t, req.VolumeContext, serviceAccountTokenField, "secret tokens must not be copied into volume context")
				}
			})
		}
	}
}

func TestNodePublishVolumeWorkloadIdentityLegacyTokenRetry(t *testing.T) {
	skipIfTestingOnWindows(t)
	for _, ephemeral := range []bool{false, true} {
		t.Run(fmt.Sprintf("ephemeral=%t", ephemeral), func(t *testing.T) {
			succeed, authCalls := fakeCredentialCacheCommand(t)
			originalTokenDir := defaultAzureOAuthTokenDir
			defaultAzureOAuthTokenDir = t.TempDir()
			t.Cleanup(func() { defaultAzureOAuthTokenDir = originalTokenDir })
			d := NewFakeDriver()
			fakeMounter := mount.NewFakeMounter(nil)
			d.mounter = &mount.SafeFormatAndMount{Interface: fakeMounter}
			req := &csi.NodePublishVolumeRequest{
				VolumeId:         "rg#testaccount#testshare",
				TargetPath:       filepath.Join(t.TempDir(), "target"),
				VolumeCapability: &csi.VolumeCapability{AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}}},
				VolumeContext: map[string]string{
					mountWithWITokenField:    "true",
					mountPermissionsField:    "0755",
					clientIDField:            "test-client-id",
					tenantIDField:            "test-tenant-id",
					storageAccountField:      "testaccount",
					shareNameField:           "testshare",
					ephemeralField:           fmt.Sprint(ephemeral),
					serviceAccountTokenField: `{"api://AzureADTokenExchange":{"token":"legacy-token"}}`,
				},
			}
			tokenPath := filepath.Join(defaultAzureOAuthTokenDir, "test-client-id-testaccount-"+hashVolumeIDForTokenFile(req.VolumeId))
			// Pre-upgrade files could remain after failed credential setup.
			if err := os.WriteFile(tokenPath, []byte("legacy-token"), 0600); err != nil {
				t.Fatal(err)
			}
			for attempt := 1; attempt <= 2; attempt++ {
				resp, err := d.NodePublishVolume(context.Background(), req)
				assert.ErrorContains(t, err, "setCredentialCache failed")
				assert.Equal(t, codes.Internal, status.Code(err))
				assert.NotNil(t, resp)
				assert.Equal(t, attempt, authCalls(), "a matching legacy file must not bypass authentication")
				assert.Empty(t, fakeMounter.GetLog(), "failed authentication must prevent mounting")
				data, readErr := os.ReadFile(tokenPath)
				assert.NoError(t, readErr)
				assert.Equal(t, "legacy-token", string(data))
				assert.NoFileExists(t, tokenPath+tokenFileTemporarySuffix)
			}
			if err := os.WriteFile(succeed, nil, 0600); err != nil {
				t.Fatal(err)
			}
			_, err := d.NodePublishVolume(context.Background(), req)
			assert.NoError(t, err)
			assert.Equal(t, 3, authCalls())
			if runtime.GOOS == "darwin" {
				assert.NoError(t, fakeMounter.Mount("//testaccount.file.core.windows.net/testshare", req.TargetPath, cifs, nil))
			}
			mounted, err := d.ensureMountPoint(req.TargetPath, 0755, false, ephemeral)
			assert.NoError(t, err)
			assert.True(t, mounted)
			fakeMounter.ResetLog()
			_, err = d.NodePublishVolume(context.Background(), req)
			assert.NoError(t, err)
			assert.Equal(t, 4, authCalls(), "requests without Pod UID must reauthenticate even after success")
			assert.Empty(t, fakeMounter.GetLog(), "reauthentication must reuse the existing mount")
		})
	}
}

func TestNodeStageVolumeWorkloadIdentityTokenLock(t *testing.T) {
	skipIfTestingOnWindows(t)
	for _, podUID := range []string{"", "test-pod-uid"} {
		for _, flag := range []string{"true", "1"} {
			t.Run(fmt.Sprintf("podUID=%s/flag=%s", podUID, flag), func(t *testing.T) {
				succeed, authCalls := fakeCredentialCacheCommand(t)
				if err := os.WriteFile(succeed, nil, 0600); err != nil {
					t.Fatal(err)
				}
				originalTokenDir := defaultAzureOAuthTokenDir
				defaultAzureOAuthTokenDir = t.TempDir()
				t.Cleanup(func() { defaultAzureOAuthTokenDir = originalTokenDir })
				d := NewFakeDriver()
				fakeMounter := mount.NewFakeMounter(nil)
				d.mounter = &mount.SafeFormatAndMount{Interface: fakeMounter}
				req := &csi.NodeStageVolumeRequest{
					VolumeId:          "rg#testaccount#testshare",
					StagingTargetPath: filepath.Join(t.TempDir(), "target"),
					VolumeCapability:  &csi.VolumeCapability{AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}}},
					VolumeContext: map[string]string{
						mountWithWITokenField:    flag,
						mountPermissionsField:    "0755",
						clientIDField:            "test-client-id",
						tenantIDField:            "test-tenant-id",
						storageAccountField:      "testaccount",
						shareNameField:           "testshare",
						podUUIDField:             podUID,
						serviceAccountTokenField: `{"api://AzureADTokenExchange":{"token":"token-B"}}`,
					},
				}
				name := "test-client-id-testaccount-" + hashVolumeIDForTokenFile(req.VolumeId)
				if podUID != "" {
					name += "-" + podUID
				}
				finalPath := filepath.Join(defaultAzureOAuthTokenDir, name)
				pendingPath := finalPath + tokenFileTemporarySuffix
				if err := os.WriteFile(finalPath, []byte("previous-token"), 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(pendingPath, []byte("token-A"), 0600); err != nil {
					t.Fatal(err)
				}
				lockKey := fmt.Sprintf("%s-%s", req.VolumeId, req.StagingTargetPath)
				if !d.volumeLocks.TryAcquire(lockKey) {
					t.Fatal("failed to acquire test lock")
				}
				resp, err := d.NodeStageVolume(context.Background(), req)
				d.volumeLocks.Release(lockKey)
				assert.Nil(t, resp)
				assert.Equal(t, codes.Aborted, status.Code(err))
				assert.Equal(t, 0, authCalls())
				assert.Empty(t, fakeMounter.GetLog())
				pending, err := os.ReadFile(pendingPath)
				assert.NoError(t, err)
				assert.Equal(t, "token-A", string(pending), "an aborted request must not overwrite the in-flight JWT")
				committed, err := os.ReadFile(finalPath)
				assert.NoError(t, err)
				assert.Equal(t, "previous-token", string(committed))

				resp, err = d.NodeStageVolume(context.Background(), req)
				assert.NoError(t, err)
				assert.NotNil(t, resp)
				assert.Equal(t, 1, authCalls(), "the rejected JWT must authenticate on retry")
				assert.NoFileExists(t, pendingPath)
				committed, err = os.ReadFile(finalPath)
				assert.NoError(t, err)
				assert.Equal(t, "token-B", string(committed))
			})
		}
	}
}

func TestNodePublishVolumeWorkloadIdentityRenameRetry(t *testing.T) {
	skipIfTestingOnWindows(t)
	for _, ephemeral := range []bool{false, true} {
		t.Run(fmt.Sprintf("ephemeral=%t", ephemeral), func(t *testing.T) {
			succeed, authCalls := fakeCredentialCacheCommand(t)
			if err := os.WriteFile(succeed, nil, 0600); err != nil {
				t.Fatal(err)
			}
			originalTokenDir := defaultAzureOAuthTokenDir
			defaultAzureOAuthTokenDir = t.TempDir()
			t.Cleanup(func() { defaultAzureOAuthTokenDir = originalTokenDir })
			d := NewFakeDriver()
			fakeMounter := mount.NewFakeMounter(nil)
			d.mounter = &mount.SafeFormatAndMount{Interface: fakeMounter}
			req := &csi.NodePublishVolumeRequest{
				VolumeId:         "rg#testaccount#testshare",
				TargetPath:       filepath.Join(t.TempDir(), "target"),
				VolumeCapability: &csi.VolumeCapability{AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}}},
				VolumeContext: map[string]string{
					mountWithWITokenField:    "true",
					mountPermissionsField:    "0755",
					clientIDField:            "test-client-id",
					tenantIDField:            "test-tenant-id",
					storageAccountField:      "testaccount",
					shareNameField:           "testshare",
					podUUIDField:             "test-pod-uid",
					ephemeralField:           fmt.Sprint(ephemeral),
					serviceAccountTokenField: `{"api://AzureADTokenExchange":{"token":"test-federated-token"}}`,
				},
			}
			tokenPath := filepath.Join(defaultAzureOAuthTokenDir, "test-client-id-testaccount-"+hashVolumeIDForTokenFile(req.VolumeId)+"-test-pod-uid")
			pendingPath := tokenPath + tokenFileTemporarySuffix
			// A directory at the final path makes rename fail after mounting.
			if err := os.Mkdir(tokenPath, 0700); err != nil {
				t.Fatal(err)
			}
			_, err := d.NodePublishVolume(context.Background(), req)
			assert.ErrorContains(t, err, "failed to rename tokenfilepath")
			assert.Equal(t, codes.Internal, status.Code(err))
			assert.Equal(t, 1, authCalls())
			assert.FileExists(t, pendingPath)
			if runtime.GOOS == "darwin" {
				assert.NoError(t, fakeMounter.Mount("//testaccount.file.core.windows.net/testshare", req.TargetPath, cifs, nil))
			}
			assert.NotEmpty(t, fakeMounter.GetLog(), "mounting must precede token commit")
			mounted, err := d.ensureMountPoint(req.TargetPath, 0755, false, ephemeral)
			assert.NoError(t, err)
			assert.True(t, mounted, "rename failure must leave the successful mount intact")
			fakeMounter.ResetLog()

			if err := os.Remove(tokenPath); err != nil {
				t.Fatal(err)
			}
			_, err = d.NodePublishVolume(context.Background(), req)
			assert.NoError(t, err)
			assert.Equal(t, 2, authCalls(), "an uncommitted authentication must be retried")
			assert.NoFileExists(t, pendingPath)
			token, err := os.ReadFile(tokenPath)
			assert.NoError(t, err)
			assert.Equal(t, "test-federated-token", string(token))
			assert.Empty(t, fakeMounter.GetLog(), "retry must commit the token without remounting")
		})
	}
}

type workloadIdentityMountRetryMounter struct {
	*mount.FakeMounter
	mountErr error
}

func (m *workloadIdentityMountRetryMounter) MountSensitive(source, target, fsType string, options, sensitiveOptions []string) error {
	if m.mountErr != nil {
		return m.mountErr
	}
	return m.FakeMounter.MountSensitive(source, target, fsType, options, sensitiveOptions)
}

func TestNodePublishVolumeWorkloadIdentityMountRetry(t *testing.T) {
	skipIfTestingOnWindows(t)
	if runtime.GOOS == "darwin" {
		t.Skip("SMBMount is a no-op on macOS")
	}
	for _, ephemeral := range []bool{false, true} {
		t.Run(fmt.Sprintf("ephemeral=%t", ephemeral), func(t *testing.T) {
			succeed, authCalls := fakeCredentialCacheCommand(t)
			if err := os.WriteFile(succeed, nil, 0600); err != nil {
				t.Fatal(err)
			}
			originalTokenDir := defaultAzureOAuthTokenDir
			defaultAzureOAuthTokenDir = t.TempDir()
			t.Cleanup(func() { defaultAzureOAuthTokenDir = originalTokenDir })
			d := NewFakeDriver()
			fakeMounter := &workloadIdentityMountRetryMounter{
				FakeMounter: mount.NewFakeMounter(nil),
				mountErr:    errors.New("test SMB authentication failed"),
			}
			d.mounter = &mount.SafeFormatAndMount{Interface: fakeMounter}
			req := &csi.NodePublishVolumeRequest{
				VolumeId:         "rg#testaccount#testshare",
				TargetPath:       filepath.Join(t.TempDir(), "target"),
				VolumeCapability: &csi.VolumeCapability{AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}}},
				VolumeContext: map[string]string{
					mountWithWITokenField:    "true",
					mountPermissionsField:    "0755",
					clientIDField:            "test-client-id",
					tenantIDField:            "test-tenant-id",
					storageAccountField:      "testaccount",
					shareNameField:           "testshare",
					podUUIDField:             "test-pod-uid",
					ephemeralField:           fmt.Sprint(ephemeral),
					serviceAccountTokenField: `{"api://AzureADTokenExchange":{"token":"test-federated-token"}}`,
				},
			}
			tokenPath := filepath.Join(defaultAzureOAuthTokenDir, "test-client-id-testaccount-"+hashVolumeIDForTokenFile(req.VolumeId)+"-test-pod-uid")
			pendingPath := tokenPath + tokenFileTemporarySuffix
			for attempt := 1; attempt <= 2; attempt++ {
				_, err := d.NodePublishVolume(context.Background(), req)
				assert.ErrorContains(t, err, "test SMB authentication failed")
				assert.Equal(t, codes.Internal, status.Code(err))
				assert.Equal(t, attempt, authCalls())
				assert.NoFileExists(t, tokenPath, "successful credential setup alone must not commit the token")
				token, err := os.ReadFile(pendingPath)
				assert.NoError(t, err)
				assert.Equal(t, "test-federated-token", string(token))
				mounts, err := fakeMounter.List()
				assert.NoError(t, err)
				assert.Empty(t, mounts)
			}
			fakeMounter.mountErr = nil
			_, err := d.NodePublishVolume(context.Background(), req)
			assert.NoError(t, err)
			assert.Equal(t, 3, authCalls(), "mount retry must repeat credential setup")
			assert.NoFileExists(t, pendingPath)
			token, err := os.ReadFile(tokenPath)
			assert.NoError(t, err)
			assert.Equal(t, "test-federated-token", string(token))
			mounts, err := fakeMounter.List()
			assert.NoError(t, err)
			assert.Len(t, mounts, 1)

			fakeMounter.ResetLog()
			_, err = d.NodePublishVolume(context.Background(), req)
			assert.NoError(t, err)
			assert.Equal(t, 3, authCalls(), "a committed token must deduplicate subsequent credential setup")
			assert.Empty(t, fakeMounter.GetLog())
		})
	}
}

func TestNodeUnstageVolumeWorkloadIdentityTokenCleanup(t *testing.T) {
	skipIfTestingOnWindows(t)
	originalTokenDir := defaultAzureOAuthTokenDir
	defaultAzureOAuthTokenDir = t.TempDir()
	t.Cleanup(func() { defaultAzureOAuthTokenDir = originalTokenDir })
	d := NewFakeDriver()
	d.mounter = &mount.SafeFormatAndMount{Interface: mount.NewFakeMounter(nil)}
	const volumeID = "rg#testaccount#testshare"
	baseName := "test-client-id-testaccount-" + hashVolumeIDForTokenFile(volumeID)
	removed := []string{
		baseName,
		baseName + tokenFileTemporarySuffix,
		baseName + "-pod-A",
		baseName + "-pod-A" + tokenFileTemporarySuffix,
		baseName + "-pod-B",
		baseName + "-pod-B" + tokenFileTemporarySuffix,
	}
	preserved := []string{
		"test-client-id-testaccount-" + hashVolumeIDForTokenFile("other-volume") + "-pod-A",
		"test-client-id-testaccount-" + hashVolumeIDForTokenFile("other-volume") + "-pod-A" + tokenFileTemporarySuffix,
	}
	for _, name := range append(removed, preserved...) {
		if err := os.WriteFile(filepath.Join(defaultAzureOAuthTokenDir, name), []byte("token"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	req := &csi.NodeUnstageVolumeRequest{
		VolumeId:          volumeID,
		StagingTargetPath: filepath.Join(t.TempDir(), "globalmount"),
	}
	for attempt := 0; attempt < 2; attempt++ {
		_, err := d.NodeUnstageVolume(context.Background(), req)
		assert.NoError(t, err)
		for _, name := range removed {
			assert.NoFileExists(t, filepath.Join(defaultAzureOAuthTokenDir, name))
		}
		for _, name := range preserved {
			assert.FileExists(t, filepath.Join(defaultAzureOAuthTokenDir, name))
		}
	}
}

func TestSetCredentialCacheWithOAuthTokenAuthenticationRetry(t *testing.T) {
	succeed, authCalls := fakeCredentialCacheCommand(t)
	d := NewFakeDriver()
	const server = "testaccount.file.core.windows.net"
	const token = "test-oauth-token"
	d.kubeClient = fake.NewSimpleClientset(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "test-secret", Namespace: "default"},
		Data:       map[string][]byte{defaultSecretAccountName: []byte("testaccount"), defaultSecretOAuthToken: []byte(token)},
	})
	volumeContext := map[string]string{secretNameField: "test-secret", serverNameField: server}
	for attempt := 1; attempt <= 2; attempt++ {
		_, err := d.setCredentialCacheWithOAuthToken(context.Background(), "vol", volumeContext)
		assert.Error(t, err)
		assert.Equal(t, attempt, authCalls())
		_, cached := d.oauthTokenSHAMap.Load(server)
		assert.False(t, cached, "failed authentication must not cache the token hash")
	}
	if err := os.WriteFile(succeed, nil, 0600); err != nil {
		t.Fatal(err)
	}
	_, err := d.setCredentialCacheWithOAuthToken(context.Background(), "vol", volumeContext)
	assert.NoError(t, err)
	assert.Equal(t, 3, authCalls())
	cached, ok := d.oauthTokenSHAMap.Load(server)
	assert.True(t, ok)
	assert.Equal(t, fmt.Sprintf("%x", sha256.Sum256([]byte(token))), cached)
	_, err = d.setCredentialCacheWithOAuthToken(context.Background(), "vol", volumeContext)
	assert.NoError(t, err)
	assert.Equal(t, 3, authCalls(), "successful OAuth authentication should deduplicate an unchanged token")
}
