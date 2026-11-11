#!/usr/bin/env bash
# Regenerates the checked-in Go code for proto/baremetal/v1/fleet.proto.
# Requires protoc, protoc-gen-go and protoc-gen-go-grpc on PATH, e.g.:
#   go install google.golang.org/protobuf/cmd/protoc-gen-go@v1.36.12
#   go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@v1.6.2
set -euo pipefail
cd "$(dirname "$0")/.."
protoc -I proto \
  --go_out=. --go_opt=module=github.com/euskadi31/baremetal \
  --go-grpc_out=. --go-grpc_opt=module=github.com/euskadi31/baremetal \
  proto/baremetal/v1/fleet.proto
