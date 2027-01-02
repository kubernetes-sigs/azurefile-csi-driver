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

# Same base image and mount tools as pkg/azurefileplugin/Dockerfile.
FROM registry.k8s.io/build-image/debian-base:bookworm-v1.0.8
RUN clean-install cifs-utils mount util-linux
ENTRYPOINT ["sleep", "infinity"]
