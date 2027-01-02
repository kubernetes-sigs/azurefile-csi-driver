# SMB node tests

These tests run the real node plugin against real SMB shares, on Linux and on Windows. They call the CSI node API as kubelet does, stop the SMB servers and reboot the node along the way. They only need Docker: no Kubernetes cluster and no Azure account.

Most scenarios are shared by both systems. The Linux tests run in GitHub Actions on every pull request. The Windows tests run only on a developer machine, because they need Linux and Hyper-V isolated Windows containers at the same time.

## Run

`run.ps1` runs on Linux and on Windows. It needs [PowerShell 7.4 or later](https://learn.microsoft.com/powershell/scripting/install/installing-powershell), Go and Docker.

```powershell
# test the node plugin for the system of this machine
./test/smb/run.ps1

# test the Linux node plugin from Windows
./test/smb/run.ps1 -OS linux
```

| Tests for | Can run on | Also needs |
|---|---|---|
| Linux | Linux, or Windows with Docker Desktop | A Docker host kernel with `cifs` support |
| Windows | Windows with Docker Desktop | Hyper-V, and both the `desktop-linux` and `desktop-windows` contexts available |

| Option | Effect |
|---|---|
| `-OS linux`, `-OS windows` | System of the node. Defaults to the system of this machine |
| `-DriverRepo DIR` | Test the plugin of another checkout |
| `-UpgradeFromRepo DIR` | Use the plugin of that checkout until the reboot |
| `-WindowsApi powershell` | Manage SMB mappings with PowerShell instead of the CIM API |
| `-KnownIssues` | Also run the scenarios that fail today |
| `-Keep` | Leave the containers running |

The script prints the directory with the plugin logs and exits with 1 if a test fails.

## Architecture

The tests and the plugin run together in one container, which acts as the node. The other containers only provide two SMB servers.

### Linux

```mermaid
flowchart LR
    run["run.ps1 -OS linux"]

    subgraph linux["Docker: Linux containers"]
        subgraph node["*-node: the node, restarts"]
            tests["smb.test<br/>Go tests"]
            plugin["azurefileplugin<br/>real node plugin"]
            os["Linux kernel<br/>cifs and bind mounts"]
            tests -- "CSI over gRPC" --> plugin
            plugin --> os
        end
        a["*-a-samba<br/>Samba"]
        b["*-b-samba<br/>Samba"]
    end

    run -- "docker exec" --> tests
    os -- "SMB" --> a
    os -- "SMB" --> b
```

The node container is privileged, because it mounts file systems. Restarting it drops every mount and keeps the directories, which is what the plugin finds after a node reboot. The kernel itself does not restart.

### Windows

```mermaid
flowchart LR
    run["run.ps1 -OS windows"]

    subgraph win["Docker: Windows containers"]
        subgraph node["*-node: the node, reboots"]
            tests["smb.test.exe<br/>Go tests"]
            plugin["azurefileplugin.exe<br/>real node plugin"]
            os["Windows SMB client<br/>mappings, symlinks"]
            tests -- "CSI over gRPC" --> plugin
            plugin --> os
        end
        a["*-a<br/>port 445"]
        b["*-b<br/>port 445"]
    end

    subgraph linux["Docker: Linux containers"]
        sa["*-a-samba<br/>Samba"]
        sb["*-b-samba<br/>Samba"]
    end

    run -- "docker exec" --> tests
    os -- "SMB" --> a
    os -- "SMB" --> b
    a --> sa
    b --> sb
```

- The node container uses Hyper-V isolation, so it has its own kernel. Restarting it boots Windows, which restores the persistent SMB global mappings as a node does.
- `*-a` and `*-b` forward port 445 to Samba. They are needed because the SMB server does not start in Windows containers, and Samba cannot publish port 445 on a Windows host that already uses it.

### Phases

`run.ps1` builds the plugin and the tests on the host, mounts them in the node container and starts the tests once per phase. The prefix of a test selects its phase.

| Phase | Tests | State |
|---|---|---|
| 1 | `TestBefore*` | Everything is up. Most scenarios run entirely here |
| 2 | `TestOutage*` | The SMB servers are down, and the password of one user has changed |
| 3 | `TestRecovery*` | The SMB servers are back |
| 4 | `TestAfter*` | The node has rebooted |

### What is real and what is not

| Real | Replaced |
|---|---|
| The plugin binary | kubelet, by CSI calls from the tests |
| The SMB client of Linux and Windows | Azure Files, by Samba |
| Mounts, mappings and symlinks | The plugin pod, by a process in a container (as SYSTEM on Windows) |

## Tests

| File | Runs on | Scenarios |
|---|---|---|
| `folders_test.go` | Both | Several folders of a share, the share root, folder names, two servers |
| `lifecycle_test.go` | Both | Publish, stats, unstage, repeated and concurrent calls |
| `credentials_test.go` | Both | Wrong credentials and key rotation |
| `recovery_test.go` | Both | Plugin restart, server outage, reboot |
| `mounts_linux_test.go` | Linux | Mount options, read-only pods |
| `mappings_windows_test.go` | Windows | Paths in different case, missing mappings |

| Support file | Job |
|---|---|
| `main_test.go`, `plugin_process_test.go` | Start and stop the plugin |
| `test_volume_test.go` | The volume that a test uses |
| `node_calls_test.go` | CSI calls, and checks of their results |
| `node_state_test.go` | SMB connections of the node, reboot check and known issues |
| `platform_*_test.go` | What differs between systems: paths, plugin flags and how to list connections |

To add a scenario:

1. Add a share with the name of the scenario to `samba/entrypoint.sh`. Each scenario uses its own, so that scenarios do not affect each other.
2. Write a test for each phase it needs, all in the same file. Prefer a shared file, and use a `_linux_test.go` or `_windows_test.go` file only for behavior that the other system does not have.
3. If it fails because of a driver bug, call `skipKnownIssueOn` with the system and the reason.

## Debug

Use `-Keep`, and then open a shell in the node container:

```bash
docker exec -it <name>-node bash
grep cifs /proc/mounts
```

```powershell
docker --context desktop-windows exec -it <name>-node powershell
Get-SmbGlobalMapping
```

Remove the containers afterwards. On Windows they are in both Docker contexts. On Linux there is also a network with the same name.

## Limitations

- Samba is not Azure Files: error codes and timing can differ.
- Inline volumes are not covered, because they read their credentials from a Kubernetes secret.
- NFS is not covered.
