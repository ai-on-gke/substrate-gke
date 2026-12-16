// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package cmd

import (
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"sync"

	"github.com/spf13/cobra"
	"google.golang.org/api/option"
)

// clientOptions are passed to the gRPC clients (GKE, Resource Manager, Cloud
// Monitoring dashboards).
// restClientOptions are passed to the JSON API clients (Cloud Storage, IAM).
// Both are empty in production; tests point them at in-process fake servers.
var (
	clientOptions     []option.ClientOption
	restClientOptions []option.ClientOption
)

// grantAttempts bounds the IAM grant loops that wait for a freshly created
// service account to propagate.
const grantAttempts = 6

type Config struct {
	ProjectID     string
	ProjectNumber string
	Region        string

	ClusterName     string
	ClusterLocation string
	ClusterVersion  string
	ReleaseChannel  string
	// AllowNodeAutoUpgrade opts out of blocking automatic node upgrades on a
	// newly created cluster (#174). By default, setup-gcp adds a
	// NO_MINOR_OR_NODE_UPGRADES / UNTIL_END_OF_SUPPORT maintenance exclusion
	// on release-channel clusters (or sets management.autoUpgrade=false on
	// --release-channel=none) so GKE auto-upgrades do not drain worker nodes
	// and crash awake actors.
	AllowNodeAutoUpgrade bool

	Network           string
	Subnetwork        string
	EnableDataplaneV2 bool

	NodePoolName                      string
	NodePoolVersion                   string
	MachineType                       string
	EnableNestedVirtualization        bool
	BootDiskSizeGB                    int32
	BootDiskType                      string
	BootDiskProvisionedIOPS           int64
	BootDiskProvisionedThroughputMBps int64
	// NodeGSAName is the name of the service account the nodes of a new
	// cluster run as (NODE_GSA_NAME).
	NodeGSAName string
	// SeparateSystemNodes adds the system node pools to a new cluster (see
	// systemNodePools).
	SeparateSystemNodes    bool
	SystemInfraMachineType string
	PostgresMachineType    string

	BucketName string
	// TransferGSAName is the name of the snapshot transfer service account
	// (SNAPSHOT_TRANSFER_GSA_NAME), the variable ate-setup also reads.
	TransferGSAName            string
	ArtifactRegistryRepository string
	CreateArtifactRepository   bool

	CloudSQLInstance  string
	CloudSQLTier      string
	CloudSQLEdition   string
	CloudSQLStorageGB int64
	CloudSQLGSAName   string

	DashboardDir string
}

func machineTypeFromEnv() (machineType string, deprecated bool) {
	if v := os.Getenv("NODE_MACHINE_TYPE"); v != "" {
		return v, false
	}
	if v := os.Getenv("GVISOR_NODE_MACHINE_TYPE"); v != "" {
		return v, true
	}
	return "c3-standard-4", false
}

func resolveMachineTypeDefault() string {
	machineType, _ := machineTypeFromEnv()
	return machineType
}

func warnDeprecatedMachineTypeEnv(cmd *cobra.Command) {
	if cmd.Flags().Changed("machine-type") {
		return
	}
	if _, deprecated := machineTypeFromEnv(); deprecated {
		slog.Warn("GVISOR_NODE_MACHINE_TYPE is deprecated; use NODE_MACHINE_TYPE instead")
	}
}

type getEnvType interface {
	string | bool | int64 | int32
}

var warnedEnvKeys sync.Map

// getEnv retrieves an environment variable by key and parses it into the specified type.
func getEnv[T getEnvType](key string, fallback T) T {
	val, ok := os.LookupEnv(key)
	if !ok {
		return fallback
	}

	var ret any
	var err error

	switch any(fallback).(type) {
	case string:
		ret = val
	case bool:
		ret, err = strconv.ParseBool(val)
	case int64:
		ret, err = strconv.ParseInt(val, 10, 64)
	case int32:
		var v int64
		v, err = strconv.ParseInt(val, 10, 32)
		ret = int32(v)
	}

	if err != nil {
		if _, warned := warnedEnvKeys.LoadOrStore(key, struct{}{}); !warned {
			slog.Warn("Ignoring unparsable environment variable", "key", key, "value", val, "using", fallback, "error", err)
		}
		return fallback
	}

	return ret.(T)
}

// assetBucketName is the bucket for micro-VM sandbox assets. ate-setup in
// agent-substrate/substrate (cmd/ate-setup/internal/steps/microvm.go, from
// v1.0.0-rc.2; hack/install-microvm-deps.sh before) derives the same name.
func (c *Config) assetBucketName() string {
	return c.BucketName + "-assets"
}

// ateletSnapshotAccessRemoved explains why ATELET_SNAPSHOT_ACCESS no longer
// does anything. The --atelet-snapshot-access flag is gone, so a script that
// passes it fails with "unknown flag" rather than appearing to be honoured.
const ateletSnapshotAccessRemoved = "atelet no longer gets storage roles on the project or the snapshot bucket; Substrate v0.6.0 and later move snapshots on per-actor credentials and do not need them"

// warnRemovedAteletSnapshotAccessEnv warns when ATELET_SNAPSHOT_ACCESS is set,
// since setup-gcp now ignores it.
func warnRemovedAteletSnapshotAccessEnv() {
	if _, ok := os.LookupEnv("ATELET_SNAPSHOT_ACCESS"); ok {
		slog.Warn("Ignoring ATELET_SNAPSHOT_ACCESS: " + ateletSnapshotAccessRemoved)
	}
}

// workloadIdentityPrincipal is the IAM member for the ate-system Kubernetes
// service account ksa under GKE Workload Identity Federation.
func workloadIdentityPrincipal(cfg *Config, ksa string) string {
	return fmt.Sprintf("principal://iam.googleapis.com/projects/%s/locations/global/workloadIdentityPools/%s.svc.id.goog/subject/ns/ate-system/sa/%s", cfg.ProjectNumber, cfg.ProjectID, ksa)
}
