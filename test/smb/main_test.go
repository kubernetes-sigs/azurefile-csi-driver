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

// Package smb drives the real node plugin against real SMB shares.
// The prefix of a test is the phase in which run.ps1 runs it:
//
//	TestBefore*    first
//	TestOutage*    while the SMB servers are down
//	TestRecovery*  after the SMB servers are back
//	TestAfter*     after the node has rebooted
//
// Each scenario owns the share with its name, so scenarios are independent.
package smb

import (
	"fmt"
	"os"
	"testing"
)

// runningPlugin is the plugin under test. Tests that restart it replace it.
var runningPlugin *pluginProcess

// TestMain runs the tests of a phase against one plugin process.
func TestMain(m *testing.M) {
	var err error
	if runningPlugin, err = startPluginProcess(); err != nil {
		fmt.Fprintln(os.Stderr, "failed to start the node plugin:", err)
		os.Exit(1)
	}
	exitCode := m.Run()
	runningPlugin.kill()
	os.Exit(exitCode)
}
