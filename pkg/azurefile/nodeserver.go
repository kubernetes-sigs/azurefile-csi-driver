/*
Copyright 2017 The Kubernetes Authors.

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
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	armstorage "github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/storage/armstorage/v2"
	"github.com/container-storage-interface/spec/lib/go/csi"
	volume "github.com/kata-containers/kata-containers/src/runtime/pkg/direct-volume"

	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apiserver/pkg/authentication/serviceaccount"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/klog/v2"
	"k8s.io/kubernetes/pkg/volume/util"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"golang.org/x/net/context"
	"google.golang.org/grpc"
	mount_azurefile "sigs.k8s.io/azurefile-csi-driver/pkg/azurefile-proxy/pb"
	csiMetrics "sigs.k8s.io/azurefile-csi-driver/pkg/metrics"
	volumehelper "sigs.k8s.io/azurefile-csi-driver/pkg/util"
	azcache "sigs.k8s.io/cloud-provider-azure/pkg/cache"
	"sigs.k8s.io/cloud-provider-azure/pkg/metrics"
)

var getRuntimeClassForPodFunc = getRuntimeClassForPod
var isConfidentialRuntimeClassFunc = isConfidentialRuntimeClass
var nonASCIIKey = regexp.MustCompile(`[^\x00-\x7F]`)

type MountClient struct {
	service mount_azurefile.MountServiceClient
}

// NewMountClient returns a new mount client
func NewMountClient(cc *grpc.ClientConn) *MountClient {
	service := mount_azurefile.NewMountServiceClient(cc)
	return &MountClient{service}
}

// NodePublishVolume mount the volume from staging to target path
func (d *Driver) NodePublishVolume(ctx context.Context, req *csi.NodePublishVolumeRequest) (resp *csi.NodePublishVolumeResponse, returnedErr error) {
	mc := csiMetrics.NewCSIMetricContext("node_publish_volume")
	defer func() {
		mc.Observe(returnedErr == nil)
	}()

	// Track inline (ephemeral) volume usage independently of persistent
	// volumes; the outcome is the NodePublishVolume result.
	if strings.EqualFold(req.GetVolumeContext()[ephemeralField], trueValue) {
		inlineMC := csiMetrics.NewCSIMetricContext("inline_mount")
		defer func() {
			inlineMC.Observe(returnedErr == nil)
		}()
	}

	volCap := req.GetVolumeCapability()
	if volCap == nil {
		return nil, status.Error(codes.InvalidArgument, "Volume capability missing in request")
	}
	if len(req.GetVolumeId()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Volume ID missing in request")
	}
	target := req.GetTargetPath()
	if len(target) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Target path not provided")
	}

	volumeID := req.GetVolumeId()
	secrets := req.GetSecrets()

	mountPermissions := d.mountPermissions
	context := req.GetVolumeContext()
	serviceAccountTokens := getServiceAccountTokens(secrets, context)
	if context != nil {
		if strings.EqualFold(context[ephemeralField], trueValue) {
			// Keep case-folded validation and lowercased mount parsing equivalent.
			for key := range context {
				if nonASCIIKey.MatchString(key) {
					return nil, status.Errorf(codes.InvalidArgument, "ephemeral volume request contains non-ASCII volume attribute key %q", key)
				}
			}
			// Reject case duplicate keys
			if key, ok := caseCollidingKey(context); ok {
				return nil, status.Error(codes.InvalidArgument, fmt.Sprintf("ephemeral volume request contains case-colliding volume attribute keys that normalize to %q", key))
			}
			setKeyValueInMap(context, secretNamespaceField, context[podNamespaceField])
			// Inline volumes do not support the VHD disk feature.
			if getValueInMap(context, diskNameField) != "" || isDiskFsType(getValueInMap(context, fsTypeField)) {
				return nil, status.Error(codes.InvalidArgument, "VHD disk feature (diskName or disk fsType) is not supported for ephemeral volumes")
			}
			mountOptions := strings.TrimSpace(getValueInMap(context, mountOptionsField))
			// isWorkloadIdentity reports whether this inline volume authenticates
			// with workload identity (either token-based via mountWithWorkloadIdentityToken
			// or key-based via a non-empty clientID).
			isWorkloadIdentity := strings.EqualFold(getValueInMap(context, mountWithWITokenField), trueValue) || shouldUseServiceAccountToken(context)
			mountFlags := req.GetVolumeCapability().GetMount().GetMountFlags()
			inlineMountOptions := append([]string(nil), mountFlags...)
			inlineMountOptions = append(inlineMountOptions, mountOptions)
			if err := validateInlineSMBMountOptions(inlineMountOptions); err != nil {
				return nil, status.Error(codes.InvalidArgument, err.Error())
			}
			// When Managed Identity or OAuth token is used for ephemeral volumes then reject the request.
			// Allowing access for inline volume with identity will open up risk of arbitrary pods accessing fileshares with node identity permissions.
			if strings.EqualFold(getValueInMap(context, mountWithManagedIdentityField), trueValue) {
				return nil, status.Error(codes.InvalidArgument, fmt.Sprintf("mountWithManagedIdentity cannot be used for ephemeral volumes, please use either %s or secret based authentication", mountWithWITokenField))
			}
			if strings.EqualFold(getValueInMap(context, mountWithOAuthTokenField), trueValue) {
				return nil, status.Error(codes.InvalidArgument, "mountWithOAuthToken cannot be used for ephemeral volumes, please use secret based authentication")
			}

			if d.canSkipRepublishNodeStage(context, target) {
				klog.V(2).Infof("NodePublishVolume: ephemeral volume(%s) already mounted on %s, skipping NodeStageVolume (no time-bound credential to refresh)", volumeID, target)
				return &csi.NodePublishVolumeResponse{}, nil
			}
			if !d.allowInlineVolumeKeyAccessWithIdentity && !isWorkloadIdentity {
				// only get storage account from secret when not using managed identity or workload identity
				setKeyValueInMap(context, getAccountKeyFromSecretField, trueValue)
				setKeyValueInMap(context, storageAccountField, "")
			}
			// For secret-based inline volumes, confirm the mounting pod's own ServiceAccount
			// is authorized to read the referenced Secret before mounting.
			if !isWorkloadIdentity {
				if err := d.authorizeInlineVolumeSecret(ctx, context); err != nil {
					return nil, err
				}
			}
			klog.V(6).Infof("NodePublishVolume: ephemeral volume(%s) mount on %s", volumeID, target)
			_, err := d.NodeStageVolume(ctx, &csi.NodeStageVolumeRequest{
				StagingTargetPath: target,
				VolumeContext:     context,
				VolumeCapability:  volCap,
				VolumeId:          volumeID,
				Secrets:           secrets,
			})
			return &csi.NodePublishVolumeResponse{}, err
		}

		if serviceAccountTokens != "" && shouldUseServiceAccountToken(context) {
			if d.canSkipRepublishNodeStage(context, target) {
				klog.V(2).Infof("NodePublishVolume: volume(%s) already mounted on %s with clientID auth, skipping NodeStageVolume (no time-bound credential to refresh)", volumeID, target)
				return &csi.NodePublishVolumeResponse{}, nil
			}
			klog.V(2).Infof("NodePublishVolume: volume(%s) mount on %s with service account token, clientID: %s, mountWithWIToken: %s", volumeID, target, getValueInMap(context, clientIDField), getValueInMap(context, mountWithWITokenField))
			_, err := d.NodeStageVolume(ctx, &csi.NodeStageVolumeRequest{
				StagingTargetPath: target,
				VolumeContext:     context,
				VolumeCapability:  volCap,
				VolumeId:          volumeID,
				Secrets:           secrets,
			})
			return &csi.NodePublishVolumeResponse{}, err
		}

		if perm := getValueInMap(context, mountPermissionsField); perm != "" {
			var err error
			if mountPermissions, err = strconv.ParseUint(perm, 8, 32); err != nil {
				return nil, status.Errorf(codes.InvalidArgument, "invalid mountPermissions %s", perm)
			}
		}

		if d.enableKataCCMount && context[podNameField] != "" && context[podNamespaceField] != "" {
			confidentialContainerLabel := getValueInMap(context, confidentialContainerLabelField)
			if !d.isKataNode && confidentialContainerLabel != "" {
				klog.V(2).Infof("NodePublishVolume: checking if node %s is a kata node with confidential container label %s", d.NodeID, confidentialContainerLabel)
				d.isKataNode = isKataNode(ctx, d.NodeID, confidentialContainerLabel, d.kubeClient)
			}

			if d.isKataNode {
				runtimeClass, err := getRuntimeClassForPodFunc(ctx, d.kubeClient, context[podNameField], context[podNamespaceField])
				if err != nil {
					return nil, status.Errorf(codes.Internal, "failed to get runtime class for pod %s/%s: %v", context[podNamespaceField], context[podNameField], err)
				}
				klog.V(2).Infof("NodePublishVolume: volume(%s) mount on %s with runtimeClass %s", volumeID, target, runtimeClass)
				runtimeClassHandler := getValueInMap(context, runtimeClassHandlerField)
				if runtimeClassHandler == "" {
					runtimeClassHandler = defaultRuntimeClassHandler
				}
				isConfidentialRuntimeClass, err := isConfidentialRuntimeClassFunc(ctx, d.kubeClient, runtimeClass, runtimeClassHandler)
				if err != nil {
					return nil, status.Errorf(codes.Internal, "failed to check if runtime class %s is confidential: %v", runtimeClass, err)
				}
				if isConfidentialRuntimeClass {
					klog.V(2).Infof("NodePublishVolume for volume(%s) where runtimeClass is %s", volumeID, runtimeClass)
					source := req.GetStagingTargetPath()
					if len(source) == 0 {
						return nil, status.Error(codes.InvalidArgument, "Staging target not provided")
					}
					// Load the mount info from staging area
					mountInfo, err := d.directVolume.VolumeMountInfo(source)
					if err != nil {
						return nil, status.Errorf(codes.Internal, "failed to load mount info from %s: %v", source, err)
					}
					if mountInfo == nil {
						return nil, status.Errorf(codes.Internal, "mount info is nil for volume %s", volumeID)
					}
					data, err := json.Marshal(mountInfo)
					if err != nil {
						return nil, status.Errorf(codes.Internal, "failed to marshal mount info %s: %v", source, err)
					}
					if err = d.directVolume.Add(target, string(data)); err != nil {
						return nil, status.Errorf(codes.Internal, "failed to save mount info %s: %v", target, err)
					}
					klog.V(2).Infof("NodePublishVolume: direct volume mount %s at %s successfully", source, target)
					return &csi.NodePublishVolumeResponse{}, nil
				}
			}
		}
	}

	source := req.GetStagingTargetPath()
	if len(source) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Staging target not provided")
	}

	mountOptions := []string{"bind"}
	if req.GetReadonly() {
		mountOptions = append(mountOptions, "ro")
	}

	// mountWithOAuthToken: validate and refresh credential cache BEFORE ensureMountPoint so that
	// a stale mount (token expired → "required key not available") can recover.
	// ensureMountPoint does ReadDir to validate the mount, which will fail if the
	// kernel credential cache has an expired token, leading to an unmount attempt
	// that fails with "target is busy". Refreshing first gives the kernel a valid
	// token before the ReadDir check.
	var oauthServer string
	isMountWithOAuthToken := context != nil && strings.EqualFold(getValueInMap(context, mountWithOAuthTokenField), trueValue)
	if isMountWithOAuthToken {
		var err error
		oauthServer, err = d.setCredentialCacheWithOAuthToken(ctx, volumeID, context)
		if err != nil {
			st := status.Convert(err)
			return nil, status.Errorf(st.Code(), "NodePublishVolume: %s", st.Message())
		}
		klog.V(2).Infof("NodePublishVolume: refreshed OAuth token credential cache for volume(%s) server(%s)", volumeID, oauthServer)
	}

	// NodePublishVolume should only alter volume content after the initial successful mount.
	mnt, err := d.ensureMountPoint(target, os.FileMode(mountPermissions), false, false)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "Could not mount target %s: %v", target, err)
	}
	if mnt {
		klog.V(2).Infof("NodePublishVolume: %s is already mounted", target)
		return &csi.NodePublishVolumeResponse{}, nil
	}

	if err = preparePublishPath(target, d.mounter); err != nil {
		return nil, status.Errorf(codes.Internal, "prepare publish failed for %s with error: %v", target, err)
	}

	klog.V(2).Infof("NodePublishVolume: mounting %s at %s with mountOptions: %v", source, target, mountOptions)
	if err := d.mounter.Mount(source, target, "", mountOptions); err != nil {
		if removeErr := os.Remove(target); removeErr != nil {
			return nil, status.Errorf(codes.Internal, "Could not remove mount target %s: %v", target, removeErr)
		}
		return nil, status.Errorf(codes.Internal, "Could not mount %s at %s: %v", source, target, err)
	}
	klog.V(2).Infof("NodePublishVolume: mount %s at %s successfully", source, target)

	return &csi.NodePublishVolumeResponse{}, nil
}

// NodeUnpublishVolume unmount the volume from the target path
func (d *Driver) NodeUnpublishVolume(_ context.Context, req *csi.NodeUnpublishVolumeRequest) (resp *csi.NodeUnpublishVolumeResponse, returnedErr error) {
	mc := csiMetrics.NewCSIMetricContext("node_unpublish_volume")
	defer func() {
		mc.Observe(returnedErr == nil)
	}()

	if len(req.GetVolumeId()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Volume ID missing in request")
	}
	if len(req.GetTargetPath()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Target path missing in request")
	}
	targetPath := req.GetTargetPath()
	volumeID := req.GetVolumeId()

	klog.V(2).Infof("NodeUnpublishVolume: unmounting volume %s on %s", volumeID, targetPath)
	if err := CleanupMountPoint(d.mounter, targetPath, true /*extensiveMountPointCheck*/); err != nil {
		return nil, status.Errorf(codes.Internal, "failed to unmount target %s: %v", targetPath, err)
	}

	// Remove the tokenfile directory if one exist for given volumeID and podUUID
	if runtime.GOOS != "windows" {
		// Get tokenfiles associated to volume and pod
		tokenFilePaths, err := getTokenFilesForTarget(volumeID, targetPath)
		if err != nil {
			klog.Warningf("NodeUnpublishVolume: unable to find token files for the volume: %s error: %v", volumeID, err)
		} else {
			for _, tokenFile := range tokenFilePaths {
				if rmErr := os.Remove(tokenFile); rmErr != nil && !os.IsNotExist(rmErr) {
					klog.Warningf("NodeUnpublishVolume: unable to remove the token file: %s error: %v", tokenFile, rmErr)
				}
			}
		}

	}

	if d.enableKataCCMount && d.isKataNode {
		klog.V(2).Infof("NodeUnpublishVolume: remove direct volume mount info %s from %s", volumeID, targetPath)
		// Remove deletes the direct volume path including all the files inside it.
		// if there is no kata-cc mountinfo present on this path, it will return nil.
		if err := d.directVolume.Remove(targetPath); err != nil {
			if strings.Contains(err.Error(), "file name too long") {
				klog.Warningf("NodeUnpublishVolume: direct volume mount info %s not found on %s, ignoring error", volumeID, targetPath)
				return &csi.NodeUnpublishVolumeResponse{}, nil
			}
			return nil, status.Errorf(codes.Internal, "failed to direct volume remove mount info %s: %v", targetPath, err)
		}
	}
	klog.V(2).Infof("NodeUnpublishVolume: unmount volume %s on %s successfully", volumeID, targetPath)

	return &csi.NodeUnpublishVolumeResponse{}, nil
}

// NodeStageVolume mount the volume to a staging path
func (d *Driver) NodeStageVolume(ctx context.Context, req *csi.NodeStageVolumeRequest) (resp *csi.NodeStageVolumeResponse, returnedErr error) {
	if len(req.GetVolumeId()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Volume ID missing in request")
	}
	targetPath := req.GetStagingTargetPath()
	if len(targetPath) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Staging target not provided")
	}
	volumeCapability := req.GetVolumeCapability()
	if volumeCapability == nil {
		return nil, status.Error(codes.InvalidArgument, "Volume capability not provided")
	}

	volumeID := req.GetVolumeId()
	context := req.GetVolumeContext()
	serviceAccountTokens := getServiceAccountTokens(req.GetSecrets(), context)

	if serviceAccountTokens == "" && shouldUseServiceAccountToken(context) {
		klog.V(2).Infof("Skip NodeStageVolume for volume(%s) since clientID(%s) or mountWithWIToken(%s) is provided but service account token is empty", volumeID, getValueInMap(context, clientIDField), getValueInMap(context, mountWithWITokenField))
		return &csi.NodeStageVolumeResponse{}, nil
	}

	mountFlags := req.GetVolumeCapability().GetMount().GetMountFlags()
	volumeMountGroup := req.GetVolumeCapability().GetMount().GetVolumeMountGroup()
	gidPresent := checkGidPresentInMountFlags(mountFlags)

	if isReadOnlyFromCapability(volumeCapability) {
		mountFlags = util.JoinMountOptions(mountFlags, []string{"ro"})
		klog.V(2).Infof("CSI volume is read-only, mounting with extra option ro")
	}

	mc := csiMetrics.NewCSIMetricContext("node_stage_volume").WithBasicVolumeInfo(d.cloud.ResourceGroup, "", d.Name)
	defer func() {
		mc.WithAdditionalVolumeInfo(VolumeID, volumeID).Observe(returnedErr == nil)
	}()

	lockKey := fmt.Sprintf("%s-%s", volumeID, targetPath)
	if acquired := d.volumeLocks.TryAcquire(lockKey); !acquired {
		return nil, status.Errorf(codes.Aborted, volumeOperationAlreadyExistsFmt, volumeID)
	}
	defer d.volumeLocks.Release(lockKey)

	rgName, accountName, accountKey, fileShareName, diskName, subsID, tenantID, tokenFilePath, err := d.GetAccountInfo(ctx, volumeID, req.GetSecrets(), context)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, fmt.Sprintf("GetAccountInfo(%s) failed with error: %v", volumeID, err))
	}
	if fileShareName == "" {
		return nil, status.Error(codes.InvalidArgument, fmt.Sprintf("failed to get file share name from %s", volumeID))
	}
	// don't respect fsType from req.GetVolumeCapability().GetMount().GetFsType()
	// since it's ext4 by default on Linux
	var fsType, server, protocol, ephemeralVolMountOptions, storageEndpointSuffix, folderName, clientID string
	var ephemeralVol, createFolderIfNotExist, encryptInTransit, mountWithManagedIdentity, mountWithOAuthToken, mountWithWIToken bool
	volumeMetadataReplaceMap := map[string]string{}

	mountPermissions := d.mountPermissions
	performChmodOp := (mountPermissions > 0)
	fsGroupChangePolicy := d.fsGroupChangePolicy
	for k, v := range context {
		if nonASCIIKey.MatchString(k) {
			return nil, status.Error(codes.InvalidArgument, fmt.Sprintf("non-ASCII volumeAttribute %q is not supported", k))
		}
		switch strings.ToLower(k) {
		case fsTypeField:
			fsType = v
		case protocolField:
			protocol = v
		case diskNameField:
			diskName = v
		case folderNameField:
			folderName = strings.Trim(v, "/") // normalize "/" or "///" to empty (root)
			if folderName != "" {
				if err := isValidFolderName(folderName); err != nil {
					return nil, status.Errorf(codes.InvalidArgument, "invalid folderName: %v", err)
				}
			}
		case createFolderIfNotExistField:
			createFolderIfNotExist = strings.EqualFold(v, trueValue)
		case serverNameField:
			server = v
		case ephemeralField:
			ephemeralVol = strings.EqualFold(v, trueValue)
		case mountOptionsField:
			ephemeralVolMountOptions = v
		case storageEndpointSuffixField:
			storageEndpointSuffix = v
		case fsGroupChangePolicyField:
			fsGroupChangePolicy = v
		case pvcNamespaceKey:
			volumeMetadataReplaceMap[pvcNamespaceMetadata] = v
		case pvcNameKey:
			volumeMetadataReplaceMap[pvcNameMetadata] = v
		case pvNameKey:
			volumeMetadataReplaceMap[pvNameMetadata] = v
		case mountPermissionsField:
			if v != "" {
				var perm uint64
				if perm, err = strconv.ParseUint(v, 8, 32); err != nil {
					return nil, status.Errorf(codes.InvalidArgument, "invalid mountPermissions %s", v)
				}
				if perm == 0 {
					performChmodOp = false
				} else {
					mountPermissions = perm
				}
			}
		case encryptInTransitField:
			encryptInTransit, err = strconv.ParseBool(v)
			if err != nil {
				return nil, status.Error(codes.InvalidArgument, fmt.Sprintf("Volume context property %q must be a boolean value: %v", k, err))
			}
		case mountWithManagedIdentityField:
			mountWithManagedIdentity, err = strconv.ParseBool(v)
			if err != nil {
				return nil, status.Error(codes.InvalidArgument, fmt.Sprintf("Volume context property %q must be a boolean value: %v", k, err))
			}
		case mountWithOAuthTokenField:
			mountWithOAuthToken, err = strconv.ParseBool(v)
			if err != nil {
				return nil, status.Error(codes.InvalidArgument, fmt.Sprintf("Volume context property %q must be a boolean value: %v", k, err))
			}
		case mountWithWITokenField:
			mountWithWIToken, err = strconv.ParseBool(v)
			if err != nil {
				return nil, status.Error(codes.InvalidArgument, fmt.Sprintf("Volume context property %q must be a boolean value: %v", k, err))
			}
		case clientIDField:
			clientID = v
		}
	}

	if server == "" && accountName == "" {
		return nil, status.Error(codes.InvalidArgument, fmt.Sprintf("failed to get account name from %s", volumeID))
	}

	if !isSupportedFsType(fsType) {
		return nil, status.Errorf(codes.InvalidArgument, "fsType(%s) is not supported, supported fsType list: %v", fsType, supportedFsTypeList)
	}

	if !isSupportedProtocol(protocol) {
		return nil, status.Errorf(codes.InvalidArgument, "protocol(%s) is not supported, supported protocol list: %v", protocol, supportedProtocolList)
	}

	if !isSupportedFSGroupChangePolicy(fsGroupChangePolicy) {
		return nil, status.Errorf(codes.InvalidArgument, "fsGroupChangePolicy(%s) is not supported, supported fsGroupChangePolicy list: %v", fsGroupChangePolicy, supportedFSGroupChangePolicyList)
	}

	if (mountWithManagedIdentity && mountWithWIToken) || (mountWithManagedIdentity && mountWithOAuthToken) || (mountWithWIToken && mountWithOAuthToken) {
		return nil, status.Error(codes.InvalidArgument, fmt.Sprintf("only one of %q, %q, and %q can be true", mountWithManagedIdentityField, mountWithOAuthTokenField, mountWithWITokenField))
	}

	if mountWithOAuthToken {
		if err := validateMountWithOAuthToken(protocol, fsType, context); err != nil {
			return nil, err
		}
	}

	trueStorageEndPointSuffix := d.getStorageEndPointSuffix()
	if ephemeralVol {
		requestedSuffix := strings.Trim(strings.TrimSpace(storageEndpointSuffix), ".")
		trustedSuffix := strings.Trim(strings.TrimSpace(trueStorageEndPointSuffix), ".")
		if requestedSuffix != "" && !strings.EqualFold(requestedSuffix, trustedSuffix) {
			return nil, status.Errorf(codes.InvalidArgument, "storageEndpointSuffix %q does not match configured cloud suffix %q", storageEndpointSuffix, trueStorageEndPointSuffix)
		}
		// Use the configured suffix for every inline endpoint, including data-plane
		// requests made by createFolderIfNotExists.
		storageEndpointSuffix = trueStorageEndPointSuffix
	} else if strings.TrimSpace(storageEndpointSuffix) == "" {
		storageEndpointSuffix = trueStorageEndPointSuffix
	}

	// replace pv/pvc name namespace metadata in fileShareName and folderName
	fileShareName = replaceWithMap(fileShareName, volumeMetadataReplaceMap)
	folderName = replaceWithMap(folderName, volumeMetadataReplaceMap)
	// Normalize folderName: trim leading/trailing slashes to prevent double-slash
	// in the mount source path (e.g., //<server>/<share>//aa/bb).
	folderName = strings.Trim(folderName, "/")

	osSeparator := string(os.PathSeparator)
	if strings.TrimSpace(server) == "" {
		// server address is "accountname.file.core.windows.net" by default
		server = fmt.Sprintf("%s.file.%s", accountName, storageEndpointSuffix)
	}
	// Validate custom server addresses against the storage account endpoints.
	if err := d.validateServerAddress(ctx, subsID, rgName, server, accountName, trueStorageEndPointSuffix); err != nil {
		return nil, status.Error(codes.InvalidArgument, fmt.Sprintf("invalid server error: %s", err.Error()))
	}

	source := fmt.Sprintf("%s%s%s%s%s", osSeparator, osSeparator, server, osSeparator, fileShareName)
	if protocol == nfs {
		source = fmt.Sprintf("%s:/%s/%s", server, accountName, fileShareName)
	}
	if folderName != "" {
		if createFolderIfNotExist {
			if err := d.createFolderIfNotExists(ctx, accountName, accountKey, fileShareName, folderName, storageEndpointSuffix); err != nil {
				klog.Warningf("Failed to create folder %s in share %s: %v", folderName, fileShareName, err)
				// Continue with mounting - folder might already exist or be created by other means
			}
		}
		source = fmt.Sprintf("%s%s%s", source, osSeparator, folderName)
	}

	cifsMountPath := targetPath
	cifsMountFlags := mountFlags
	if !gidPresent && volumeMountGroup != "" {
		cifsMountFlags = append(cifsMountFlags, fmt.Sprintf("gid=%s", volumeMountGroup))
	}
	isDiskMount := isDiskFsType(fsType)
	if isDiskMount {
		// Reuse traversal check from GetFileShareInfo.
		if err := validateVolumeIDSegment("diskName", diskName); err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		if !strings.HasSuffix(diskName, vhdSuffix) {
			return nil, status.Errorf(codes.Internal, "diskname could not be empty, targetPath: %s", targetPath)
		}
		cifsMountFlags = []string{"dir_mode=0777,file_mode=0777,cache=strict,actimeo=30", "nostrictsync"}
		cifsMountPath = filepath.Join(filepath.Dir(targetPath), proxyMount)
	}

	if err := validateSMBCredentialValues(accountName, accountKey); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	var mountOptions, sensitiveMountOptions []string
	if protocol == nfs {
		mountOptions = util.JoinMountOptions(mountFlags, []string{"vers=4,minorversion=1,sec=sys"})
		mountOptions = appendDefaultNfsMountOptions(mountOptions, d.appendNoResvPortOption, d.appendActimeoOption)
	} else {
		if (mountWithManagedIdentity || mountWithWIToken) && clientID == "" {
			clientID = d.cloud.Config.AzureAuthConfig.UserAssignedIdentityID
		}

		if mountWithManagedIdentity && runtime.GOOS != "windows" {
			sensitiveMountOptions = []string{"sec=krb5,cruid=0,upcall_target=mount", fmt.Sprintf("username=%s", clientID)}
			klog.V(2).Infof("using managed identity %s for volume %s with mount options: %v", clientID, volumeID, sensitiveMountOptions)
		} else if mountWithWIToken && runtime.GOOS != "windows" {
			sensitiveMountOptions = []string{"sec=krb5,cruid=0,upcall_target=mount"}
			klog.V(2).Infof("using workload identity token for volume %s with mount options: %v", volumeID, sensitiveMountOptions)
			if tokenFilePath != "" {
				// Kerberos SPN must be the canonical <account>.file.<suffix>; the CIFS
				// mount source below still uses `server` (which may be privatelink).
				krbHost := getKerberosHost(server)
				// always set credential cache when token file is provided even mount does not happen
				if out, err := setCredentialCache(krbHost, clientID, tenantID, tokenFilePath, "", d.getActiveDirectoryEndpoint(), d.getStorageResource()); err != nil {
					return nil, status.Errorf(codes.Internal, "setCredentialCache failed for %s with error: %v, output: %s", krbHost, err, out)
				}
			}
		} else if mountWithOAuthToken && runtime.GOOS != "windows" {
			sensitiveMountOptions = []string{"sec=krb5,cruid=0,upcall_target=mount"}
			secretName := getValueInMap(context, secretNameField)
			secretNamespace := getSecretNamespace(context)
			klog.V(2).Infof("using OAuth token from secret(%s/%s) for volume %s", secretNamespace, secretName, volumeID)
			// always refresh credential cache when mountWithOAuthToken is set, even if mount does not happen
			if _, err := d.setCredentialCacheWithOAuthToken(ctx, volumeID, context); err != nil {
				return nil, err
			}
		} else {
			if accountName == "" || accountKey == "" {
				return nil, status.Errorf(codes.Internal, "accountName(%s) or accountKey is empty", accountName)
			}
			if runtime.GOOS == "windows" {
				mountOptions = []string{fmt.Sprintf("AZURE\\%s", accountName)}
				sensitiveMountOptions = []string{accountKey}
			} else {
				if err := os.MkdirAll(targetPath, os.FileMode(mountPermissions)); err != nil {
					return nil, status.Error(codes.Internal, fmt.Sprintf("MkdirAll %s failed with error: %v", targetPath, err))
				}
				// parameters suggested by https://azure.microsoft.com/en-us/documentation/articles/storage-how-to-use-files-linux/
				sensitiveMountOptions = []string{fmt.Sprintf("username=%s,password=%s", accountName, accountKey)}
			}
		}

		if runtime.GOOS != "windows" {
			if ephemeralVol {
				cifsMountFlags = util.JoinMountOptions(cifsMountFlags, strings.Split(ephemeralVolMountOptions, ","))
			}
			mountOptions = appendDefaultCifsMountOptions(cifsMountFlags, d.appendNoShareSockOption, d.appendClosetimeoOption)
			if isDiskMount {
				// A VHD PV is loop-mounted from a plain data blob and never needs CIFS
				// symlink emulation (enabled by default).
				if opts, existed := removeOptionIfExists(mountOptions, mfsymlinks); existed {
					mountOptions = opts
				}
			}
		}
	}

	klog.V(2).Infof("cifsMountPath(%v) fstype(%v) volumeID(%v) mountflags(%v) mountOptions(%v) volumeMountGroup(%s)", cifsMountPath, fsType, volumeID, mountFlags, mountOptions, volumeMountGroup)

	isDirMounted, err := d.ensureMountPoint(cifsMountPath, os.FileMode(mountPermissions), true, ephemeralVol)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "Could not mount target %s: %v", cifsMountPath, err)
	}
	if isDirMounted {
		klog.V(2).Infof("NodeStageVolume: volume %s is already mounted on %s", volumeID, targetPath)
	} else {
		mountFsType := cifs
		if protocol == nfs {
			mountFsType = nfs
			if newOptions, exists := removeOptionIfExists(mountOptions, encryptInTransitField); exists {
				klog.V(2).Infof("encryptInTransit is set in mountOptions(%v), enabling encryptInTransit", mountOptions)
				encryptInTransit = true
				mountOptions = newOptions
			}
			if encryptInTransit || d.useAZNFSForNFSMounts {
				mountFsType = aznfs
			}
			if d.useAZNFSForNFSMounts && !encryptInTransit {
				mountOptions = append(mountOptions, "notls")
				klog.V(2).Infof("azurefile driver is configured to use aznfs for all nfs mounts, adding notls to mount options for volume %s since encryptInTransit is disabled", volumeID)
			}
		}
		if mountFsType == aznfs && !d.enableAzurefileProxy {
			return nil, status.Error(codes.InvalidArgument, "aznfs mounts (encryptInTransit or use-aznfs-for-nfs-mounts) are only available when azurefile-proxy is enabled")
		}

		if err := prepareStagePath(cifsMountPath, d.mounter); err != nil {
			return nil, status.Errorf(codes.Internal, "prepare stage path failed for %s with error: %v", cifsMountPath, err)
		}
		if mountFsType == aznfs {
			klog.V(2).Infof("either of encryptInTransit (%t) (or) useAZNFSForNFSMounts (%t) is enabled, mount by azurefile-proxy", encryptInTransit, d.useAZNFSForNFSMounts)
			mountMC := csiMetrics.NewCSIMetricContext("node_stage_volume_mount").WithBasicVolumeInfo(rgName, subsID, d.Name)
			mountErr := d.mountWithProxy(ctx, source, cifsMountPath, mountFsType, mountOptions, sensitiveMountOptions)
			mountMC.ObserveMountWithLabels(mountErr == nil, csiMetrics.Protocol, mountFsType, csiMetrics.StorageAccount, accountName,
				csiMetrics.SubscriptionID, subsID, csiMetrics.MountErrorReason, classifyMountError(mountErr))
			if mountErr != nil {
				if strings.Contains(mountErr.Error(), "no such file or directory") {
					return nil, status.Errorf(codes.Internal, "mount with proxy failed for %s with error: %v. "+
						"Encryption in Transit (EiT) does not support Ubuntu 20.04, please upgrade your node OS version.", cifsMountPath, mountErr)
				}
				return nil, status.Errorf(codes.Internal, "mount with proxy failed for %s with error: %v", cifsMountPath, mountErr)
			}
			klog.V(2).Infof("mount with proxy succeeded for %s", cifsMountPath)
		} else {
			execFunc := func() error {
				if mountWithManagedIdentity && protocol != nfs && runtime.GOOS != "windows" {
					// Kerberos SPN must be the canonical <account>.file.<suffix>; the CIFS
					// mount source below still uses `source` (which may be privatelink).
					krbHost := getKerberosHost(server)
					if out, err := setCredentialCache(krbHost, clientID, tenantID, tokenFilePath, "", d.getActiveDirectoryEndpoint(), d.getStorageResource()); err != nil {
						return fmt.Errorf("%w for %s with error: %v, output: %s", errCredentialCacheSetup, krbHost, err, out)
					}
				}
				return SMBMount(d.mounter, source, cifsMountPath, mountFsType, mountOptions, sensitiveMountOptions)
			}
			timeoutFunc := func() error {
				return fmt.Errorf("mount operation timed out after %d seconds: source=%s, target=%s", MountTimeoutInSec, source, cifsMountPath)
			}
			mountMC := csiMetrics.NewCSIMetricContext("node_stage_volume_mount").WithBasicVolumeInfo(rgName, subsID, d.Name)
			mountErr := volumehelper.WaitUntilTimeout(MountTimeoutInSec*time.Second, execFunc, timeoutFunc)
			if !errors.Is(mountErr, errCredentialCacheSetup) {
				mountMC.ObserveMountWithLabels(mountErr == nil, csiMetrics.Protocol, mountFsType, csiMetrics.StorageAccount, accountName,
					csiMetrics.SubscriptionID, subsID, csiMetrics.MountErrorReason, classifyMountError(mountErr))
			}
			if mountErr != nil {
				var helpLinkMsg string
				if d.appendMountErrorHelpLink {
					helpLinkMsg = "\nPlease refer to http://aka.ms/filemounterror for possible causes and solutions for mount errors."
				}
				return nil, status.Error(codes.Internal, fmt.Sprintf("volume(%s) mount %s on %s failed with %v%s", volumeID, source, cifsMountPath, mountErr, helpLinkMsg))
			}
		}
		if protocol == nfs {
			if performChmodOp {
				if err := chmodIfPermissionMismatch(targetPath, os.FileMode(mountPermissions)); err != nil {
					return nil, status.Error(codes.Internal, err.Error())
				}
			} else {
				klog.V(2).Infof("skip chmod on targetPath(%s) since mountPermissions is set as 0", targetPath)
			}
		}
		klog.V(2).Infof("volume(%s) mount %s on %s succeeded", volumeID, source, cifsMountPath)
	}

	if mountWithWIToken && runtime.GOOS != "windows" {
		// Rename the tokenFilePath if it contains tokenFileTemporarySuffix
		if strings.HasSuffix(tokenFilePath, tokenFileTemporarySuffix) {
			klog.V(4).Infof("Renaming token file %s to remove temporary suffix for volume %s", tokenFilePath, volumeID)
			tokenFilePathWithoutSuffix := strings.TrimSuffix(tokenFilePath, tokenFileTemporarySuffix)
			if err = os.Rename(tokenFilePath, tokenFilePathWithoutSuffix); err != nil {
				return nil, status.Errorf(codes.Internal, "failed to rename tokenfilepath %s after successfully setting credential cache error: %v", tokenFilePath, err)
			}
		}
	}

	// If runtime OS is not windows and protocol is not nfs, save mountInfo.json
	if d.enableKataCCMount && d.isKataNode {
		if runtime.GOOS != "windows" && protocol != nfs {
			// Check if mountInfo.json is already present at the targetPath
			isMountInfoPresent, err := d.directVolume.VolumeMountInfo(cifsMountPath)
			if err != nil && !os.IsNotExist(err) {
				return nil, status.Errorf(codes.Internal, "Could not save direct volume mount info %s: %v", cifsMountPath, err)
			}
			if isMountInfoPresent != nil {
				klog.V(2).Infof("NodeStageVolume: mount info for volume %s is already present on %s", volumeID, targetPath)
			} else {
				mountFsType := cifs
				ipAddr, err := d.resolver.ResolveIPAddr("ip", server)
				if err != nil {
					klog.V(2).ErrorS(err, "Couldn't resolve IP")
					return nil, err
				}
				mountOptions = append(mountOptions, "addr="+ipAddr.IP.String())
				mountInfo := volume.MountInfo{
					VolumeType: "azurefile",
					Device:     source,
					FsType:     mountFsType,
					Metadata: map[string]string{
						"sensitiveMountOptions": strings.Join(sensitiveMountOptions, ","),
					},
					Options: mountOptions,
				}
				data, _ := json.Marshal(mountInfo)
				if err := d.directVolume.Add(cifsMountPath, string(data)); err != nil {
					return nil, status.Errorf(codes.Internal, "Could not save direct volume mount info %s: %v", cifsMountPath, err)
				}
				klog.V(2).Infof("NodeStageVolume: mount info for volume %s saved on %s", volumeID, targetPath)
			}
		} else {
			klog.V(2).Infof("NodeStageVolume: skip saving mount info for volume %s on %s, runtime OS: %s, protocol: %s", volumeID, targetPath, runtime.GOOS, protocol)
		}
	}

	if isDiskMount {
		mnt, err := d.ensureMountPoint(targetPath, os.FileMode(mountPermissions), true, ephemeralVol)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "mount %s on target %s failed with %v", volumeID, targetPath, err)
		}
		if mnt {
			klog.V(2).Infof("NodeStageVolume: volume %s is already mounted on %s", volumeID, targetPath)
			return &csi.NodeStageVolumeResponse{}, nil
		}

		diskPath := filepath.Join(cifsMountPath, diskName)
		if err := validateDiskIsRegularFile(diskPath); err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "invalid disk source: %v", err)
		}
		options := util.JoinMountOptions(mountFlags, []string{"loop"})
		if strings.HasPrefix(fsType, "ext") {
			// following mount options are only valid for ext2/ext3/ext4 file systems
			options = util.JoinMountOptions(options, []string{"noatime", "barrier=1", "errors=remount-ro"})
		}

		klog.V(2).Infof("NodeStageVolume: volume %s formatting %s and mounting at %s with mount options(%s)", volumeID, targetPath, diskPath, options)
		// FormatAndMount will format only if needed
		mountMC := csiMetrics.NewCSIMetricContext("node_stage_volume_mount").WithBasicVolumeInfo(rgName, subsID, d.Name)
		mountErr := d.mounter.FormatAndMount(diskPath, targetPath, fsType, options)
		mountMC.ObserveMountWithLabels(mountErr == nil, csiMetrics.Protocol, "disk", csiMetrics.StorageAccount, accountName,
			csiMetrics.SubscriptionID, subsID, csiMetrics.MountErrorReason, classifyMountError(mountErr))
		if mountErr != nil {
			return nil, status.Error(codes.Internal, fmt.Sprintf("could not format %s and mount it at %s", targetPath, diskPath))
		}
		klog.V(2).Infof("NodeStageVolume: volume %s format %s and mounting at %s successfully", volumeID, targetPath, diskPath)
	}

	if protocol == nfs || isDiskMount {
		if volumeMountGroup != "" && fsGroupChangePolicy != FSGroupChangeNone {
			klog.V(2).Infof("set gid of volume(%s) as %s using fsGroupChangePolicy(%s)", volumeID, volumeMountGroup, fsGroupChangePolicy)
			if err := SetVolumeOwnership(cifsMountPath, volumeMountGroup, fsGroupChangePolicy); err != nil {
				return nil, status.Error(codes.Internal, fmt.Sprintf("SetVolumeOwnership with volume(%s) on %s failed with %v", volumeID, cifsMountPath, err))
			}
		}
	}

	return &csi.NodeStageVolumeResponse{}, nil
}

// validateDiskIsRegularFile verifies that diskPath is a real regular file. A
// missing file is left to fail naturally later in FormatAndMount, and an
// existing symlink is always reported as a link (never "not found") because
// Lstat does not traverse it.
func validateDiskIsRegularFile(diskPath string) error {
	if fi, err := os.Lstat(diskPath); err == nil && !fi.Mode().IsRegular() {
		return fmt.Errorf("disk path %q is not a regular file (mode %s)", diskPath, fi.Mode())
	}
	return nil
}

// NodeUnstageVolume unmount the volume from the staging path
func (d *Driver) NodeUnstageVolume(_ context.Context, req *csi.NodeUnstageVolumeRequest) (*csi.NodeUnstageVolumeResponse, error) {
	volumeID := req.GetVolumeId()
	if len(volumeID) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Volume ID missing in request")
	}
	stagingTargetPath := req.GetStagingTargetPath()
	if len(stagingTargetPath) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Staging target not provided")
	}

	lockKey := fmt.Sprintf("%s-%s", volumeID, stagingTargetPath)
	if acquired := d.volumeLocks.TryAcquire(lockKey); !acquired {
		return nil, status.Errorf(codes.Aborted, volumeOperationAlreadyExistsFmt, volumeID)
	}
	defer d.volumeLocks.Release(lockKey)

	mc := csiMetrics.NewCSIMetricContext("node_unstage_volume").WithBasicVolumeInfo(d.cloud.ResourceGroup, "", d.Name)
	isOperationSucceeded := false
	defer func() {
		mc.WithAdditionalVolumeInfo(VolumeID, volumeID).Observe(isOperationSucceeded)
	}()

	klog.V(2).Infof("NodeUnstageVolume: unmount volume %s on %s", volumeID, stagingTargetPath)
	if err := SMBUnmount(d.mounter, stagingTargetPath, true /*extensiveMountPointCheck*/, d.removeSMBMountOnWindows); err != nil {
		return nil, status.Errorf(codes.Internal, "failed to unmount staging target %s: %v", stagingTargetPath, err)
	}

	if runtime.GOOS != "windows" {
		targetPath := filepath.Join(filepath.Dir(stagingTargetPath), proxyMount)
		klog.V(2).Infof("NodeUnstageVolume: CleanupMountPoint volume %s on %s", volumeID, targetPath)
		if err := CleanupMountPoint(d.mounter, targetPath, false); err != nil {
			return nil, status.Errorf(codes.Internal, "failed to unmount staging target %s: %v", targetPath, err)
		}
	}

	if d.enableKataCCMount && d.isKataNode {
		klog.V(2).Infof("NodeUnstageVolume: remove direct volume mount info %s from %s", volumeID, stagingTargetPath)
		if err := d.directVolume.Remove(stagingTargetPath); err != nil {
			return nil, status.Errorf(codes.Internal, "failed to remove mount info %s: %v", stagingTargetPath, err)
		}
	}

	klog.V(2).Infof("NodeUnstageVolume: unmount volume %s on %s successfully", volumeID, stagingTargetPath)

	// Best effort removal of any per-volume workload-identity token cache file
	// written by GetAccountInfo for this volume.
	if runtime.GOOS != "windows" {
		tokenFileBaseGlob := filepath.Join(defaultAzureOAuthTokenDir, "*-"+hashVolumeIDForTokenFile(volumeID))
		for _, tokenFileGlob := range []string{tokenFileBaseGlob, tokenFileBaseGlob + tokenFileTemporarySuffix, tokenFileBaseGlob + "-*"} {
			if matches, globErr := filepath.Glob(tokenFileGlob); globErr != nil {
				klog.Warningf("NodeUnstageVolume: failed to list token cache files for volume %s: %v", volumeID, globErr)
			} else {
				for _, tokenFile := range matches {
					if rmErr := os.Remove(tokenFile); rmErr != nil && !os.IsNotExist(rmErr) {
						klog.Warningf("NodeUnstageVolume: failed to remove token cache file %s for volume %s: %v", tokenFile, volumeID, rmErr)
					}
				}
			}
		}
	}

	isOperationSucceeded = true
	return &csi.NodeUnstageVolumeResponse{}, nil
}

// NodeGetCapabilities return the capabilities of the Node plugin
func (d *Driver) NodeGetCapabilities(_ context.Context, _ *csi.NodeGetCapabilitiesRequest) (*csi.NodeGetCapabilitiesResponse, error) {
	return &csi.NodeGetCapabilitiesResponse{
		Capabilities: d.NSCap,
	}, nil
}

// NodeGetInfo return info of the node on which this plugin is running
func (d *Driver) NodeGetInfo(_ context.Context, _ *csi.NodeGetInfoRequest) (*csi.NodeGetInfoResponse, error) {
	return &csi.NodeGetInfoResponse{
		NodeId: d.NodeID,
	}, nil
}

// NodeGetVolumeStats get volume stats
func (d *Driver) NodeGetVolumeStats(ctx context.Context, req *csi.NodeGetVolumeStatsRequest) (*csi.NodeGetVolumeStatsResponse, error) {
	if len(req.VolumeId) == 0 {
		return nil, status.Error(codes.InvalidArgument, "NodeGetVolumeStats volume ID was empty")
	}
	if len(req.VolumePath) == 0 {
		return nil, status.Error(codes.InvalidArgument, "NodeGetVolumeStats volume path was empty")
	}

	// check if the volume stats is cached
	cache, err := d.volStatsCache.Get(ctx, req.VolumeId, azcache.CacheReadTypeDefault)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "%v", err)
	}
	if cache != nil {
		resp := cache.(*csi.NodeGetVolumeStatsResponse)
		klog.V(6).Infof("NodeGetVolumeStats: volume stats for volume %s path %s is cached", req.VolumeId, req.VolumePath)
		return resp, nil
	}

	// fileShareName in volumeID may contain subPath, e.g. csi-shared-config/ASCP01/certs
	// get the file share name without subPath from volumeID and check the cache again using new volumeID
	var newVolID string
	if _, accountName, fileShareName, _, secretNamespace, _, err := GetFileShareInfo(req.VolumeId); err == nil {
		if splitStr := strings.Split(fileShareName, "/"); len(splitStr) > 1 {
			fileShareName = splitStr[0]
		}
		// get new volumeID
		if accountName != "" && fileShareName != "" {
			newVolID = fmt.Sprintf(volumeIDTemplate, "", accountName, fileShareName, "", "", secretNamespace)
		}
	}

	if cache, err = d.volStatsCache.Get(ctx, newVolID, azcache.CacheReadTypeDefault); err != nil {
		return nil, status.Errorf(codes.Internal, "%v", err)
	}
	if cache != nil {
		resp := cache.(*csi.NodeGetVolumeStatsResponse)
		klog.V(6).Infof("NodeGetVolumeStats: volume stats for volume %s path %s is cached", req.VolumeId, req.VolumePath)
		return resp, nil
	}

	if _, err := os.Lstat(req.VolumePath); err != nil {
		if os.IsNotExist(err) {
			return nil, status.Errorf(codes.NotFound, "path %s does not exist", req.VolumePath)
		}
		return nil, status.Errorf(codes.Internal, "failed to stat file %s: %v", req.VolumePath, err)
	}

	if d.printVolumeStatsCallLogs {
		klog.V(2).Infof("NodeGetVolumeStats: begin to get VolumeStats on volume %s path %s", req.VolumeId, req.VolumePath)
	} else {
		klog.V(6).Infof("NodeGetVolumeStats: begin to get VolumeStats on volume %s path %s", req.VolumeId, req.VolumePath)
	}

	azureMC := metrics.NewMetricContext(azureFileCSIDriverName, "node_get_volume_stats", d.cloud.ResourceGroup, "", d.Name)
	azureMC.LogLevel = 6 // change log level
	isOperationSucceeded := false
	defer func() {
		azureMC.ObserveOperationWithResult(isOperationSucceeded, VolumeID, req.VolumeId)
	}()

	resp, err := GetVolumeStats(req.VolumePath, d.enableWindowsHostProcess)
	if err == nil && resp != nil {
		if d.printVolumeStatsCallLogs {
			klog.V(2).Infof("NodeGetVolumeStats: volume stats for volume %s path %s is %v", req.VolumeId, req.VolumePath, resp)
		} else {
			klog.V(6).Infof("NodeGetVolumeStats: volume stats for volume %s path %s is %v", req.VolumeId, req.VolumePath, resp)
		}
		// cache the volume stats per volume
		d.volStatsCache.Set(req.VolumeId, resp)
		if newVolID != "" {
			d.volStatsCache.Set(newVolID, resp)
		}
	}
	isOperationSucceeded = true
	return resp, err
}

// NodeExpandVolume node expand volume
// N/A for azure file
func (d *Driver) NodeExpandVolume(_ context.Context, _ *csi.NodeExpandVolumeRequest) (*csi.NodeExpandVolumeResponse, error) {
	return nil, status.Error(codes.Unimplemented, "")
}

// ensureMountPoint: create mount point if not exists
// return <true, nil> if it's already a mounted point otherwise return <false, nil>
// ephemeralVol indicates whether this call is on the CSI ephemeral (inline) volume
// short-circuit path; kubelet reconciles those on every sync loop, so the
// "already mounted" log is demoted to V(6) to avoid log flooding.
func (d *Driver) ensureMountPoint(target string, perm os.FileMode, shouldUnmount, ephemeralVol bool) (bool, error) {
	notMnt, err := d.mounter.IsLikelyNotMountPoint(target)
	if err != nil && !os.IsNotExist(err) {
		if IsCorruptedDir(target) {
			notMnt = false
			klog.Warningf("detected corrupted mount for targetPath [%s]", target)
		} else {
			return !notMnt, err
		}
	}

	if runtime.GOOS != "windows" {
		// Check all the mountpoints in case IsLikelyNotMountPoint
		// cannot handle --bind mount
		mountList, err := d.mounter.List()
		if err != nil {
			return !notMnt, err
		}

		targetAbs, err := filepath.Abs(target)
		if err != nil {
			return !notMnt, err
		}

		for _, mountPoint := range mountList {
			if mountPoint.Path == targetAbs {
				notMnt = false
				break
			}
		}
	}

	if !notMnt {
		// testing original mount point, make sure the mount link is valid
		// Use ReadDir(1) instead of full os.ReadDir to avoid expensive directory listing
		f, err := os.Open(target)
		if err == nil {
			defer f.Close()
			_, err = f.ReadDir(1)
			// EOF means empty directory, which is valid
			if err == io.EOF {
				err = nil
			}
		}
		if err == nil {
			if ephemeralVol {
				klog.V(6).Infof("already mounted to target %s", target)
			} else {
				klog.V(2).Infof("already mounted to target %s", target)
			}
			return !notMnt, nil
		}
		if shouldUnmount {
			klog.Warningf("ReadDir %s failed with %v, unmounting stale mount to fix it", target, err)
			// mount link is invalid, now unmount and remount later
			if err := d.mounter.Unmount(target); err != nil {
				klog.Errorf("Unmount directory %s failed with %v", target, err)
				return !notMnt, err
			}
			notMnt = true
			return !notMnt, err
		}
		// Do not unmount here even if the mount is stale or broken (e.g., ESTALE on NFS).
		// Unmounting during a periodic NodePublishVolume (requiresRepublish) creates a race
		// condition: if the application container restarts at the same time, it may bind to
		// the unmounted target path and write to the container's local filesystem instead of
		// the persistent volume, causing silent data loss.
		//
		// Per the Kubernetes CSI spec, subsequent NodePublishVolume calls (republish) should
		// only update the contents of the volume, not remount or alter mount state.
		// The actual cleanup is deferred to NodeUnpublishVolume, which is the proper
		// teardown path.
		klog.Warningf("ReadDir %s failed with %v, skip unmount to avoid race condition", target, err)
		return !notMnt, err
	}
	if err := makeDir(target, perm); err != nil {
		klog.Errorf("MakeDir failed on target: %s (%v)", target, err)
		return !notMnt, err
	}
	return !notMnt, nil
}

// validateMountWithOAuthToken validates that the volume context is compatible
// with mountWithOAuthToken. Shared by NodeStageVolume and NodePublishVolume.
func validateMountWithOAuthToken(protocol, fsType string, volumeContext map[string]string) error {
	if runtime.GOOS == "windows" {
		return status.Error(codes.InvalidArgument, "mountWithOAuthToken is not supported on Windows")
	}
	if protocol == nfs || fsType == nfs {
		return status.Error(codes.InvalidArgument, "mountWithOAuthToken is not supported with NFS protocol")
	}
	if strings.TrimSpace(getValueInMap(volumeContext, secretNameField)) == "" {
		return status.Error(codes.InvalidArgument, "secretName is required when mountWithOAuthToken is true")
	}
	if strings.EqualFold(getValueInMap(volumeContext, createFolderIfNotExistField), trueValue) {
		return status.Error(codes.InvalidArgument, "createFolderIfNotExist is not supported with mountWithOAuthToken")
	}
	return nil
}

// getKerberosHost strips the ".privatelink" label from an Azure Files FQDN so
// the Kerberos SPN matches the canonical <account>.file.<suffix> that Azure AD
// (Entra) issues tickets for.
//
// For static volumes or user-provided server values we preserve the original
// server in the volume context and CIFS mount source, and only canonicalize the
// hostname for Kerberos operations (setCredentialCache, SPN lookups). For
// dynamically provisioned private-endpoint SMB volumes that use Kerberos-based
// auth, the controller now publishes the canonical <account>.file.<suffix>
// directly in volume context, so both Kerberos operations and the CIFS mount
// source already use the canonical hostname. In both cases, private DNS still
// routes the canonical name to the private endpoint IP.
func getKerberosHost(server string) string {
	return strings.Replace(server, ".privatelink.file.", ".file.", 1)
}

func (d *Driver) setCredentialCacheWithOAuthToken(ctx context.Context, volumeID string, volumeContext map[string]string) (string, error) {
	secretName := getValueInMap(volumeContext, secretNameField)
	if secretName == "" {
		return "", status.Errorf(codes.InvalidArgument, "secretName is required when %s is true", mountWithOAuthTokenField)
	}

	// Fetch the secret once upfront to avoid duplicate API calls
	secretNamespace := getSecretNamespace(volumeContext)
	secretAccountName, _, oauthToken, err := d.GetStorageAccountFromSecret(ctx, secretName, secretNamespace)
	if err != nil {
		return "", status.Errorf(codes.Internal, "failed to get secret %s/%s: %v", secretNamespace, secretName, err)
	}

	// Resolve server name
	server := getValueInMap(volumeContext, serverNameField)
	if server == "" {
		accountName := getValueInMap(volumeContext, storageAccountField)
		if accountName == "" {
			_, parsedAccountName, _, _, _, _, parseErr := GetFileShareInfo(volumeID)
			if parseErr == nil && parsedAccountName != "" {
				accountName = parsedAccountName
			}
		}
		if accountName == "" {
			accountName = secretAccountName
		}
		storageEndpointSuffix := getValueInMap(volumeContext, storageEndpointSuffixField)
		if storageEndpointSuffix == "" {
			storageEndpointSuffix = d.getStorageEndPointSuffix()
		}
		if accountName != "" {
			server = fmt.Sprintf("%s.file.%s", accountName, storageEndpointSuffix)
		}
	}
	if server == "" {
		return "", status.Errorf(codes.InvalidArgument, "server is empty for volume(%s) with %s: set %q or %q in volume context, or provide account name in secret %q", volumeID, mountWithOAuthTokenField, serverNameField, storageAccountField, secretNameField)
	}

	if oauthToken == "" {
		return "", status.Errorf(codes.InvalidArgument, "%s not found in secret %s/%s", defaultSecretOAuthToken, secretNamespace, secretName)
	}

	// check if token has changed by comparing SHA256 hash
	tokenSHA := fmt.Sprintf("%x", sha256.Sum256([]byte(oauthToken)))
	if cachedSHA, ok := d.oauthTokenSHAMap.Load(server); ok && cachedSHA.(string) == tokenSHA {
		klog.V(4).Infof("setCredentialCacheWithOAuthToken: OAuth token unchanged for server %s, skipping refresh", server)
		return server, nil
	}

	krbHost := getKerberosHost(server)
	if output, err := setCredentialCache(krbHost, "", "", "", oauthToken, "", ""); err != nil {
		klog.Errorf("setCredentialCache failed for %s with output: %s, error: %v", krbHost, strings.ReplaceAll(string(output), oauthToken, "<redacted>"), err)
		return "", status.Errorf(codes.Internal, "setCredentialCache failed for %s: %v", krbHost, err)
	}

	d.oauthTokenSHAMap.Store(server, tokenSHA)
	klog.V(2).Infof("setCredentialCacheWithOAuthToken: refreshed credential cache for server %s (SPN host %s) using secret %s/%s", server, krbHost, secretNamespace, secretName)
	return server, nil
}

func (d *Driver) mountWithProxy(ctx context.Context, source, target, fsType string, options, sensitiveMountOptions []string) error {
	conn, err := grpc.NewClient(d.azurefileProxyEndpoint, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		klog.Error("failed to connect to azurefile proxy:", err)
		return err
	}
	defer func() {
		if err := conn.Close(); err != nil {
			klog.Error("failed to close connection to azurefile proxy:", err)
		}
	}()

	mountClient := NewMountClient(conn)
	mountreq := mount_azurefile.MountAzureFileRequest{
		Source:           source,
		Target:           target,
		Fstype:           fsType,
		MountOptions:     options,
		SensitiveOptions: sensitiveMountOptions,
	}
	klog.V(2).Infof("begin to mount with azurefile proxy, source: %s, target: %s, fstype: %s, mountOptions: %v", source, target, fsType, options)
	newCtx, cancel := context.WithTimeout(ctx, MountTimeoutInSec*time.Second)
	defer cancel()
	execFunc := func() error {
		_, err := mountClient.service.MountAzureFile(newCtx, &mountreq)
		return err
	}
	timeoutFunc := func() error {
		return fmt.Errorf("mount with azurefile proxy timed out after %d seconds: source=%s, target=%s", MountTimeoutInSec, source, target)
	}

	if err = volumehelper.WaitUntilTimeout(MountTimeoutInSec*time.Second, execFunc, timeoutFunc); err != nil {
		klog.Error("GRPC call returned with an error:", err)
	}
	klog.V(2).Infof("mount %s on %s with azurefile proxy completed with error: %v", source, target, err)
	return err
}

func makeDir(pathname string, perm os.FileMode) error {
	err := os.MkdirAll(pathname, perm)
	if err != nil {
		if !os.IsExist(err) {
			return err
		}
	}
	return nil
}

func checkGidPresentInMountFlags(mountFlags []string) bool {
	for _, mountFlag := range mountFlags {
		if strings.HasPrefix(mountFlag, "gid") {
			return true
		}
	}
	return false
}

// authorizeInlineVolumeSecret uses SubjectAccessReview to ensure the mounting pod's
// ServiceAccount is authorized to "get" the referenced Secret before mounting on its behalf.
// d.inlineVolumeSecretAuthz selects the mode: off (default, no check), warn (log only) or
// enforce (deny unauthorized mounts).
func (d *Driver) authorizeInlineVolumeSecret(ctx context.Context, volumeContext map[string]string) error {
	var enforce bool
	switch strings.ToLower(d.inlineVolumeSecretAuthz) {
	case "", inlineVolumeSecretAuthzOff:
		return nil
	case inlineVolumeSecretAuthzWarn:
	case inlineVolumeSecretAuthzEnforce:
		enforce = true
	default:
		return status.Errorf(codes.InvalidArgument, "invalid inline-volume-secret-authz mode %q", d.inlineVolumeSecretAuthz)
	}

	// Resolve the Secret the mount will read. Use the same resolution as the
	// read path (getSecretNamespace).
	secretNamespace := getSecretNamespace(volumeContext)
	secretName := getValueInMap(volumeContext, secretNameField)
	if secretName == "" {
		if accountName := getValueInMap(volumeContext, storageAccountField); accountName != "" {
			secretName = fmt.Sprintf(secretNameTemplate, accountName)
		}
	}

	if secretName == "" || secretNamespace == "" {
		return nil
	}

	deny := func(reason string) error {
		msg := fmt.Sprintf("inline volume Secret %s/%s: %s", secretNamespace, secretName, reason)
		if enforce {
			return status.Error(codes.PermissionDenied, msg)
		}
		klog.Warningf("inline-volume-secret-authz(warn): %s", msg)
		return nil
	}

	podName := volumeContext[podNameField]
	podNamespace := volumeContext[podNamespaceField]
	if d.kubeClient == nil || podName == "" || podNamespace == "" {
		return deny("kube client or pod identity (podInfoOnMount) unavailable")
	}
	pod, err := d.kubeClient.CoreV1().Pods(podNamespace).Get(ctx, podName, metav1.GetOptions{})
	if err != nil {
		return deny(fmt.Sprintf("failed to get pod %s/%s: %v", podNamespace, podName, err))
	}
	serviceAccountName := pod.Spec.ServiceAccountName
	if serviceAccountName == "" {
		serviceAccountName = "default"
	}
	// Mirror the identity the API server assigns to a ServiceAccount token (username plus
	// the implicit groups) and do a SubjectAccessReview.
	serviceAccountUser := serviceaccount.MakeUsername(podNamespace, serviceAccountName)
	sar := &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{
		User:               serviceAccountUser,
		Groups:             append(serviceaccount.MakeGroupNames(podNamespace), user.AllAuthenticated),
		ResourceAttributes: &authorizationv1.ResourceAttributes{Namespace: secretNamespace, Verb: "get", Resource: "secrets", Name: secretName},
	}}
	result, err := d.kubeClient.AuthorizationV1().SubjectAccessReviews().Create(ctx, sar, metav1.CreateOptions{})
	if err != nil {
		return deny(fmt.Sprintf("SubjectAccessReview for %s failed: %v", serviceAccountUser, err))
	}
	if !result.Status.Allowed {
		return deny(fmt.Sprintf("service account %s is not authorized to get it", serviceAccountUser))
	}
	return nil
}

// shouldUseServiceAccountToken determines whether a service account token should be used for authentication based on the volume context attributes.
func shouldUseServiceAccountToken(attrib map[string]string) bool {
	if getValueInMap(attrib, mountWithWITokenField) == trueValue {
		return true
	}
	if getValueInMap(attrib, clientIDField) != "" && !strings.EqualFold(getValueInMap(attrib, mountWithManagedIdentityField), trueValue) {
		return true
	}
	return false
}

// canSkipRepublishNodeStage reports whether a NodePublishVolume call is a kubelet
// requiresRepublish retry (target already mounted) whose auth mode has no time-bound
// credential to refresh. When true, callers should return success without re-invoking
// NodeStageVolume, avoiding wasteful ARM ListKeys calls (clientID-only mounts) or
// kube-apiserver Secret.Get calls (secret-based ephemeral mounts) whose result would
// be discarded because NodeStageVolume's ensureMountPoint short-circuits on an
// existing mount. The WI-token path is excluded so setCredentialCache continues to
// rotate the Kerberos ticket on every republish.
func (d *Driver) canSkipRepublishNodeStage(context map[string]string, target string) bool {
	if strings.EqualFold(getValueInMap(context, mountWithWITokenField), trueValue) {
		return false
	}
	notMnt, err := d.mounter.IsLikelyNotMountPoint(target)
	return err == nil && !notMnt
}

// deniedInlineSMBMountOptions is a set of mount options that are not allowed for ephemeral volumes with inline SMB mounts
var deniedInlineSMBMountOptions = map[string]struct{}{
	"bind":          {},
	"rbind":         {},
	"cred":          {},
	"credentials":   {},
	"addr":          {},
	"ip":            {},
	"unc":           {},
	"target":        {},
	"path":          {},
	"sec":           {},
	"cruid":         {},
	"upcall_target": {},
	"cifsacl":       {},
	"modefromsid":   {},
}

func validateInlineSMBMountOptions(mountOptions []string) error {
	for _, options := range mountOptions {
		for _, option := range strings.Split(options, ",") {
			key, _, _ := strings.Cut(strings.TrimSpace(option), "=")
			key = strings.TrimSpace(key)
			if key == "" {
				continue
			}
			if nonASCIIKey.MatchString(key) {
				return fmt.Errorf("non-ASCII mount option key %q is not supported for ephemeral volumes", key)
			}
			if _, denied := deniedInlineSMBMountOptions[strings.ToLower(key)]; denied {
				return fmt.Errorf("mount option %q is not supported for ephemeral volumes", key)
			}
		}
	}
	return nil
}

// GetStorageAccountProperties retrieves the storage account used to validate custom servers.
func (d *Driver) GetStorageAccountProperties(
	ctx context.Context, subsID, resourceGroup, accountName string,
) (*armstorage.Account, error) {
	if d.cloud == nil || d.cloud.ComputeClientFactory == nil {
		return nil, fmt.Errorf("cloud provider is not initialized")
	}

	client, err := d.cloud.ComputeClientFactory.GetAccountClientForSub(subsID)
	if err != nil {
		return nil, fmt.Errorf("get account client: %w", err)
	}

	account, err := client.GetProperties(ctx, resourceGroup, accountName, nil)
	if err != nil {
		return nil, fmt.Errorf("get storage account properties: %w", err)
	}
	if account == nil {
		return nil, fmt.Errorf("storage account properties response is nil")
	}
	return account, nil
}

// validateServerAddress will check if the given server address is valid for the specified storage account and endpoint suffix.
func (d *Driver) validateServerAddress(ctx context.Context, subsID, resourceGroup, server, accountName, storageEndPointSuffix string) error {
	account := strings.ToLower(strings.TrimSpace(accountName))
	suffix := strings.ToLower(strings.Trim(strings.TrimSpace(storageEndPointSuffix), "."))
	host, err := parseInlineVolumeServer(server)
	if err != nil {
		return err
	}
	if account == "" || suffix == "" {
		return fmt.Errorf("invalid server configuration: account name or storage endpoint suffix is empty")
	}
	secondaryAccount := account + "-secondary"
	// Allowed server formats:
	allowedHosts := map[string]struct{}{
		fmt.Sprintf("%s.file.%s", account, suffix):                      {},
		fmt.Sprintf("%s.afs.%s", account, suffix):                       {},
		fmt.Sprintf("%s.privatelink.file.%s", account, suffix):          {},
		fmt.Sprintf("%s.privatelink.afs.%s", account, suffix):           {},
		fmt.Sprintf("%s.file.%s", secondaryAccount, suffix):             {},
		fmt.Sprintf("%s.afs.%s", secondaryAccount, suffix):              {},
		fmt.Sprintf("%s.privatelink.file.%s", secondaryAccount, suffix): {},
		fmt.Sprintf("%s.privatelink.afs.%s", secondaryAccount, suffix):  {},
	}
	if _, ok := allowedHosts[host]; ok {
		return nil
	}
	if suffix == defaultStorageEndPointSuffix && isAzureDNSZoneStorageHost(host, account) {
		return nil
	}
	accountInfo, err := d.GetStorageAccountProperties(ctx, subsID, resourceGroup, account)
	if err != nil {
		return fmt.Errorf("get storage account details to validate server %q: %w", server, err)
	}
	if accountInfo.Properties == nil {
		return fmt.Errorf("storage account %q has no properties to validate server %q", account, server)
	}

	serverIPs := []net.IPAddr{{IP: net.ParseIP(host)}}
	if serverIPs[0].IP == nil {
		serverIPs, err = d.resolver.LookupIPAddr(ctx, host)
		if err != nil {
			return fmt.Errorf("resolve server %q: %w", server, err)
		}
	}
	if len(serverIPs) == 0 {
		return fmt.Errorf("server %q resolved to no IP addresses", server)
	}
	var endpointIPs []net.IPAddr
	var validationErrors []error
	if endpoints := accountInfo.Properties.PrimaryEndpoints; endpoints != nil && endpoints.File != nil {
		endpoint, parseErr := url.Parse(*endpoints.File)
		if parseErr != nil || endpoint.Hostname() == "" {
			validationErrors = append(validationErrors, fmt.Errorf("invalid primary file endpoint %q", *endpoints.File))
		} else {
			ips, lookupErr := d.resolver.LookupIPAddr(ctx, endpoint.Hostname())
			if lookupErr != nil {
				validationErrors = append(validationErrors, fmt.Errorf("resolve primary file endpoint: %w", lookupErr))
			}
			endpointIPs = append(endpointIPs, ips...)
		}
	}
	if serverIPsMatchEndpoints(serverIPs, endpointIPs) {
		return nil
	}
	for _, connection := range accountInfo.Properties.PrivateEndpointConnections {
		if connection == nil || connection.Properties == nil {
			continue
		}
		properties := connection.Properties
		if properties.PrivateLinkServiceConnectionState == nil ||
			properties.PrivateLinkServiceConnectionState.Status == nil ||
			*properties.PrivateLinkServiceConnectionState.Status != armstorage.PrivateEndpointServiceConnectionStatusApproved ||
			properties.PrivateEndpoint == nil || properties.PrivateEndpoint.ID == nil {
			continue
		}
		id, parseErr := arm.ParseResourceID(*properties.PrivateEndpoint.ID)
		if parseErr != nil || !strings.EqualFold(id.ResourceType.String(), "Microsoft.Network/privateEndpoints") {
			validationErrors = append(validationErrors, fmt.Errorf("invalid private endpoint ID %q", *properties.PrivateEndpoint.ID))
			continue
		}
		networkSub := d.cloud.NetworkResourceSubscriptionID
		if networkSub == "" {
			networkSub = d.cloud.SubscriptionID
		}
		if !strings.EqualFold(id.SubscriptionID, networkSub) {
			validationErrors = append(validationErrors, fmt.Errorf("private endpoint %q is outside configured network subscription %q", id, networkSub))
			continue
		}
		if d.cloud.NetworkClientFactory == nil {
			validationErrors = append(validationErrors, fmt.Errorf("network client factory is not initialized"))
			continue
		}
		endpoint, getErr := d.cloud.NetworkClientFactory.GetPrivateEndpointClient().Get(ctx, id.ResourceGroupName, id.Name, nil)
		if getErr != nil {
			validationErrors = append(validationErrors, fmt.Errorf("get private endpoint %q: %w", id, getErr))
			continue
		}
		if endpoint == nil || endpoint.Properties == nil {
			validationErrors = append(validationErrors, fmt.Errorf("private endpoint %q has no properties", id))
			continue
		}
		for _, config := range endpoint.Properties.CustomDNSConfigs {
			if config == nil || config.Fqdn == nil {
				continue
			}
			dnsHost, parseErr := parseInlineVolumeServer(*config.Fqdn)
			if parseErr != nil {
				continue
			}
			if _, allowed := allowedHosts[dnsHost]; !allowed && !(suffix == defaultStorageEndPointSuffix && isAzureDNSZoneStorageHost(dnsHost, account)) {
				continue
			}
			for _, address := range config.IPAddresses {
				if address != nil && net.ParseIP(*address) != nil {
					endpointIPs = append(endpointIPs, net.IPAddr{IP: net.ParseIP(*address)})
				}
			}
		}
		for _, config := range endpoint.Properties.IPConfigurations {
			if config != nil && config.Properties != nil && config.Properties.GroupID != nil &&
				*config.Properties.GroupID == "file" && config.Properties.PrivateIPAddress != nil {
				if ip := net.ParseIP(*config.Properties.PrivateIPAddress); ip != nil {
					endpointIPs = append(endpointIPs, net.IPAddr{IP: ip})
				}
			}
		}
		if serverIPsMatchEndpoints(serverIPs, endpointIPs) {
			return nil
		}
		// Dynamically allocated addresses may only be returned on the endpoint NIC.
		for _, nic := range endpoint.Properties.NetworkInterfaces {
			if nic == nil || nic.ID == nil {
				continue
			}
			nicID, parseErr := arm.ParseResourceID(*nic.ID)
			if parseErr != nil || !strings.EqualFold(nicID.ResourceType.String(), "Microsoft.Network/networkInterfaces") ||
				!strings.EqualFold(nicID.SubscriptionID, networkSub) {
				validationErrors = append(validationErrors, fmt.Errorf("invalid private endpoint network interface ID %q", *nic.ID))
				continue
			}
			iface, getErr := d.cloud.NetworkClientFactory.GetInterfaceClient().Get(ctx, nicID.ResourceGroupName, nicID.Name, nil)
			if getErr != nil {
				validationErrors = append(validationErrors, fmt.Errorf("get private endpoint network interface %q: %w", nicID, getErr))
				continue
			}
			if iface == nil || iface.Properties == nil {
				validationErrors = append(validationErrors, fmt.Errorf("private endpoint network interface %q has no properties", nicID))
				continue
			}
			for _, config := range iface.Properties.IPConfigurations {
				if config == nil || config.Properties == nil {
					continue
				}
				properties := config.Properties
				if link := properties.PrivateLinkConnectionProperties; link != nil && link.GroupID != nil &&
					*link.GroupID == "file" && properties.PrivateIPAddress != nil {
					if ip := net.ParseIP(*properties.PrivateIPAddress); ip != nil {
						endpointIPs = append(endpointIPs, net.IPAddr{IP: ip})
					}
				}
			}
		}
		if serverIPsMatchEndpoints(serverIPs, endpointIPs) {
			return nil
		}
	}
	mismatch := fmt.Errorf("invalid server %q: address must match a file endpoint of storage account %q", server, accountName)
	return errors.Join(append([]error{mismatch}, validationErrors...)...)
}

func serverIPsMatchEndpoints(serverIPs, endpointIPs []net.IPAddr) bool {
	for _, serverIP := range serverIPs {
		matched := false
		for _, endpointIP := range endpointIPs {
			if serverIP.IP.Equal(endpointIP.IP) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return len(serverIPs) > 0
}

// parseInlineVolumeServer extracts a normalized hostname from a server value
// and rejects URL components that are unsafe for inline volumes.
func parseInlineVolumeServer(server string) (string, error) {
	if server == "" {
		return "", fmt.Errorf("server must not be empty")
	}
	if strings.TrimSpace(server) != server {
		return "", fmt.Errorf("server %q must not contain leading or trailing whitespace", server)
	}
	if ip := net.ParseIP(server); ip != nil {
		return ip.String(), nil
	}

	serverURL := "https://" + server
	// Always use HTTPS scheme for inline volume server

	parsed, err := url.Parse(serverURL)
	if err != nil {
		return "", fmt.Errorf("invalid server %q: %w", server, err)
	}
	if !strings.EqualFold(parsed.Scheme, "https") {
		return "", fmt.Errorf("invalid server %q: only HTTPS endpoints are allowed", server)
	}
	if parsed.User != nil {
		return "", fmt.Errorf("invalid server %q: user information is not allowed", server)
	}
	if parsed.Port() != "" {
		return "", fmt.Errorf("invalid server %q: explicit ports are not allowed", server)
	}
	if parsed.Path != "" {
		return "", fmt.Errorf("invalid server %q: paths are not allowed", server)
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", fmt.Errorf("invalid server %q: query strings and fragments are not allowed", server)
	}

	host := strings.ToLower(strings.TrimSuffix(parsed.Hostname(), "."))
	if host == "" {
		return "", fmt.Errorf("invalid server %q: hostname is required", server)
	}
	return host, nil
}

// isAzureDNSZoneStorageHost validates the public Azure DNS-zone endpoint
// format without requiring a storage management-plane lookup from the node.
func isAzureDNSZoneStorageHost(host, account string) bool {
	parts := strings.Split(host, ".")
	if len(parts) != 6 && len(parts) != 7 {
		return false
	}
	if parts[0] != account && parts[0] != account+"-secondary" {
		return false
	}
	zone := parts[1]
	zoneID, hasZonePrefix := strings.CutPrefix(zone, "z")
	if !hasZonePrefix {
		return false
	}
	if len(zoneID) == 1 &&
		(zoneID[0] < '1' || zoneID[0] > '9') {
		return false
	}
	if len(zoneID) == 2 &&
		(zoneID[0] < '1' || zoneID[0] > '9' ||
			zoneID[1] < '0' || zoneID[1] > '9') {
		return false
	}
	if len(zoneID) < 1 || len(zoneID) > 2 {
		return false
	}

	serviceIndex := 2
	if len(parts) == 7 {
		if parts[serviceIndex] != "privatelink" {
			return false
		}
		serviceIndex++
	}
	if parts[serviceIndex] != "file" && parts[serviceIndex] != "afs" {
		return false
	}
	return strings.Join(parts[serviceIndex+1:], ".") == "storage.azure.net"
}
