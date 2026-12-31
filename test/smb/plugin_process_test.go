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
	"context"
	"os"
	"os/exec"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

const pluginAddress = "127.0.0.1:10000"

// pluginProcess is a running node plugin and the connection to its CSI API.
type pluginProcess struct {
	command    *exec.Cmd
	connection *grpc.ClientConn
	nodeClient csi.NodeClient
}

// startPluginProcess starts the plugin binary and waits until it answers.
func startPluginProcess() (*pluginProcess, error) {
	// The plugin inherits the log file, so this process can close its handle.
	logFile, err := os.OpenFile(os.Getenv("PLUGIN_LOG"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return nil, err
	}
	defer logFile.Close()

	connection, err := grpc.NewClient(pluginAddress, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return nil, err
	}

	pluginArgs := append([]string{
		"--v=5",
		"--endpoint=tcp://" + pluginAddress,
		"--nodeid=smb-test",
		"--kubeconfig=no-need-kubeconfig",
	}, platformPluginArgs()...)
	command := exec.Command(os.Getenv("PLUGIN_EXE"), pluginArgs...)
	command.Stdout, command.Stderr = logFile, logFile
	if err := command.Start(); err != nil {
		connection.Close()
		return nil, err
	}
	started := &pluginProcess{command: command, connection: connection, nodeClient: csi.NewNodeClient(connection)}

	probeContext, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := csi.NewIdentityClient(connection).Probe(probeContext, &csi.ProbeRequest{}, grpc.WaitForReady(true)); err != nil {
		started.kill()
		return nil, err
	}
	return started, nil
}

// kill ends the plugin without a graceful shutdown, as a crash would.
func (p *pluginProcess) kill() {
	p.connection.Close()
	_ = p.command.Process.Kill()
	_ = p.command.Wait()
}
