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
	"os"
	"testing"
)

// rotatedAccount is a second user of the SMB servers. run.ps1 changes its
// password during the outage, as a rotation of the storage account key does.
const rotatedAccount = "rotated"

// credentialsBeforeRotation returns the credentials that stop working in the outage.
func credentialsBeforeRotation() storageCredentials {
	return storageCredentials{rotatedAccount, os.Getenv("SMB_PASSWORD")}
}

// credentialsAfterRotation returns the credentials that work from the outage on.
func credentialsAfterRotation() storageCredentials {
	return storageCredentials{rotatedAccount, os.Getenv("SMB_NEW_PASSWORD")}
}

// Wrong credentials must fail, and correcting them must be enough to recover.
func TestBeforeWrongCredentials(t *testing.T) {
	volume := newTestVolume("wrongcredentials", "dira")
	mustRejectStage(t, volume.withCredentials(storageCredentials{volume.credentials.accountName, "wrong"}))
	mustStageAndRead(t, volume)
}

// The key is rotated while a volume is in use. The volume must work with the
// new key once it is unstaged and staged again, and so must new volumes.
func TestBeforeRotatedKey(t *testing.T) {
	mustStageAndRead(t, newTestVolume("rotatedkey", "dira").withCredentials(credentialsBeforeRotation()))
}

func TestRecoveryRotatedKey(t *testing.T) {
	existingVolume := newTestVolume("rotatedkey", "dira").withCredentials(credentialsAfterRotation())
	newVolume := newTestVolume("rotatedkey", "dirb").withCredentials(credentialsAfterRotation())
	mustUnstage(t, existingVolume)
	mustStageAndReadWithRetries(t, existingVolume)
	mustStageAndReadWithRetries(t, newVolume)
}

func TestAfterRotatedKey(t *testing.T) {
	requireRebootedNode(t, "rotatedkey")
	mustStageAndRead(t, newTestVolume("rotatedkey", "dira").withCredentials(credentialsAfterRotation()))
	mustStageAndRead(t, newTestVolume("rotatedkey", "dirb").withCredentials(credentialsAfterRotation()))
}

// Staging a volume with the new key should repair it without unstaging it first.
func TestBeforeRotatedKeyInPlace(t *testing.T) {
	mustStageAndRead(t, newTestVolume("rotatedkeyinplace", "dira").withCredentials(credentialsBeforeRotation()))
}

func TestRecoveryRotatedKeyInPlace(t *testing.T) {
	skipKnownIssueOn(t, "linux", "NodeStageVolume fails to create the staging directory before it checks the broken mount")
	mustStageAndReadWithRetries(t, newTestVolume("rotatedkeyinplace", "dira").withCredentials(credentialsAfterRotation()))
}
