#!/bin/sh

# Copyright 2026 The Kubernetes Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Serves one share per test scenario, each with the same three folders.
set -eu

conf=/etc/samba/smb.conf
printf '[global]\n server min protocol = SMB3\n map to guest = Never\n log file = /dev/stdout\n' > "$conf"

for share in \
  wrongcredentials rotatedkey rotatedkeyinplace \
  newfolder twoservers shareroot missingfolder foldernames \
  unstage publish repeatedcalls concurrentcalls \
  restage pluginrestart serveroutage unstageduringoutage \
  mountoptions readonlypod \
  differentcase missingmapping; do
  printf '[%s]\n path = /data/%s\n read only = no\n valid users = %s rotated\n force user = root\n' \
    "$share" "$share" "$SMB_USER" >> "$conf"
  mkdir -p "/data/$share"
  printf '%s/%s/' "$SERVER_ID" "$share" > "/data/$share/id.txt"
  for folder in dira dirb dirc; do
    mkdir -p "/data/$share/$folder"
    printf '%s/%s/%s' "$SERVER_ID" "$share" "$folder" > "/data/$share/$folder/id.txt"
  done
done

# run.ps1 changes the password of the second user to simulate a key rotation.
for user in "$SMB_USER" rotated; do
  adduser -D -H "$user"
  printf '%s\n%s\n' "$SMB_PASSWORD" "$SMB_PASSWORD" | smbpasswd -s -a "$user"
done

# run.ps1 creates /tmp/down and kills smbd to simulate a server outage.
while true; do
  smbd --foreground --no-process-group --debug-stdout || true
  while [ -e /tmp/down ]; do sleep 0.2; done
done
