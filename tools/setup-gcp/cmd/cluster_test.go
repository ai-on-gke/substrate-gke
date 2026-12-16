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
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/container/apiv1/containerpb"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestBuildCreateClusterRequest_FilestoreDisabled(t *testing.T) {
	cfg := &Config{
		ProjectID:       "test-project",
		ClusterName:     "test-cluster",
		ClusterLocation: "us-west1-c",
		MachineType:     "c3-standard-4",
	}
	parent := "projects/test-project/locations/us-west1-c"

	req := buildCreateClusterRequest(parent, cfg)
	if req.Cluster == nil {
		t.Fatal("expected req.Cluster to be non-nil")
	}

	addonsConfig := req.Cluster.AddonsConfig
	if addonsConfig == nil {
		t.Fatal("expected req.Cluster.AddonsConfig to be non-nil")
	}

	filestoreConfig := addonsConfig.GcpFilestoreCsiDriverConfig
	if filestoreConfig == nil {
		t.Fatal("expected GcpFilestoreCsiDriverConfig to be non-nil")
	}

	if filestoreConfig.Enabled {
		t.Errorf("expected GcpFilestoreCsiDriverConfig.Enabled to be false, got true")
	}
}

func TestBuildCreateClusterRequest_DNSEndpointOnly(t *testing.T) {
	cfg := &Config{
		ProjectID:       "test-project",
		ClusterName:     "test-cluster",
		ClusterLocation: "us-west1-c",
		MachineType:     "c3-standard-4",
	}
	req := buildCreateClusterRequest("projects/test-project/locations/us-west1-c", cfg)

	ep := req.GetCluster().GetControlPlaneEndpointsConfig()
	if !ep.GetDnsEndpointConfig().GetAllowExternalTraffic() {
		t.Errorf("DNS endpoint does not allow external traffic: %v", ep.GetDnsEndpointConfig())
	}
	if ip := ep.GetIpEndpointsConfig(); ip == nil || ip.Enabled == nil || ip.GetEnabled() {
		t.Errorf("IP endpoints are not explicitly disabled: %v", ip)
	}
}

func TestBuildCreateClusterRequest_NodeConfig(t *testing.T) {
	tests := []struct {
		name         string
		cfg          *Config
		wantDiskSize int32
		wantDiskType string
		wantBootDisk *containerpb.BootDisk
	}{
		{
			name: "custom disk size and type without IOPS/throughput",
			cfg: &Config{
				ProjectID:       "test-project",
				ClusterName:     "test-cluster",
				ClusterLocation: "us-west1-c",
				MachineType:     "c3-standard-8",
				BootDiskSizeGB:  500,
				BootDiskType:    "hyperdisk-balanced",
			},
			wantDiskSize: 500,
			wantDiskType: "hyperdisk-balanced",
			wantBootDisk: nil,
		},
		{
			name: "custom hyperdisk with provisioned IOPS and throughput",
			cfg: &Config{
				ProjectID:                         "test-project",
				ClusterName:                       "test-cluster",
				ClusterLocation:                   "us-central1-a",
				MachineType:                       "c3-highmem-192-metal",
				BootDiskSizeGB:                    500,
				BootDiskType:                      "hyperdisk-balanced",
				BootDiskProvisionedIOPS:           12000,
				BootDiskProvisionedThroughputMBps: 1200,
			},
			wantDiskSize: 500,
			wantDiskType: "hyperdisk-balanced",
			wantBootDisk: &containerpb.BootDisk{
				DiskType:              "hyperdisk-balanced",
				SizeGb:                500,
				ProvisionedIops:       12000,
				ProvisionedThroughput: 1200,
			},
		},
		{
			name: "provisioned IOPS and throughput default empty disk type to hyperdisk-balanced",
			cfg: &Config{
				ProjectID:                         "test-project",
				ClusterName:                       "test-cluster",
				ClusterLocation:                   "us-central1-a",
				MachineType:                       "c3-highmem-192-metal",
				BootDiskSizeGB:                    500,
				BootDiskProvisionedIOPS:           12000,
				BootDiskProvisionedThroughputMBps: 1200,
			},
			wantDiskSize: 500,
			wantDiskType: "hyperdisk-balanced",
			wantBootDisk: &containerpb.BootDisk{
				DiskType:              "hyperdisk-balanced",
				SizeGb:                500,
				ProvisionedIops:       12000,
				ProvisionedThroughput: 1200,
			},
		},
		{
			name: "provisioned IOPS and throughput without disk size",
			cfg: &Config{
				ProjectID:                         "test-project",
				ClusterName:                       "test-cluster",
				ClusterLocation:                   "us-west1-c",
				MachineType:                       "c3-standard-4",
				BootDiskProvisionedIOPS:           4000,
				BootDiskProvisionedThroughputMBps: 300,
			},
			wantDiskSize: 0,
			wantDiskType: "hyperdisk-balanced",
			wantBootDisk: &containerpb.BootDisk{
				DiskType:              "hyperdisk-balanced",
				ProvisionedIops:       4000,
				ProvisionedThroughput: 300,
			},
		},
		{
			name: "unset disk size and type",
			cfg: &Config{
				ProjectID:       "test-project",
				ClusterName:     "test-cluster",
				ClusterLocation: "us-west1-c",
				MachineType:     "c3-standard-4",
			},
			wantDiskSize: 0,
			wantDiskType: "",
			wantBootDisk: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			parent := "projects/test-project/locations/us-west1-c"
			req := buildCreateClusterRequest(parent, tt.cfg)
			if req.Cluster == nil || len(req.Cluster.NodePools) == 0 {
				t.Fatal("expected non-empty node pools in request")
			}

			nodeConfig := req.Cluster.NodePools[0].Config
			if nodeConfig == nil {
				t.Fatal("expected non-nil node config")
			}

			if nodeConfig.MachineType != tt.cfg.MachineType {
				t.Errorf("MachineType = %q, want %q", nodeConfig.MachineType, tt.cfg.MachineType)
			}
			if nodeConfig.DiskSizeGb != tt.wantDiskSize {
				t.Errorf("DiskSizeGb = %d, want %d", nodeConfig.DiskSizeGb, tt.wantDiskSize)
			}
			if nodeConfig.DiskType != tt.wantDiskType {
				t.Errorf("DiskType = %q, want %q", nodeConfig.DiskType, tt.wantDiskType)
			}

			sysctls := nodeConfig.GetLinuxNodeConfig().GetSysctls()
			wantKeys := []string{
				"net.ipv4.neigh.default.gc_thresh1",
				"net.ipv4.neigh.default.gc_thresh2",
				"net.ipv4.neigh.default.gc_thresh3",
				"fs.inotify.max_user_instances",
				"fs.inotify.max_user_watches",
			}
			parsed := make(map[string]int, len(wantKeys))
			for _, k := range wantKeys {
				raw, ok := sysctls[k]
				if !ok {
					t.Fatalf("missing required sysctl key %q", k)
				}
				v, err := strconv.Atoi(raw)
				if err != nil || v <= 0 {
					t.Fatalf("sysctl %q = %q, want positive integer: %v", k, raw, err)
				}
				parsed[k] = v
			}
			t1 := parsed["net.ipv4.neigh.default.gc_thresh1"]
			t2 := parsed["net.ipv4.neigh.default.gc_thresh2"]
			t3 := parsed["net.ipv4.neigh.default.gc_thresh3"]
			if !(1024 < t1 && t1 < t2 && t2 < t3) {
				t.Errorf("expected 1024 < gc_thresh1 (%d) < gc_thresh2 (%d) < gc_thresh3 (%d)", t1, t2, t3)
			}
			if watches := parsed["fs.inotify.max_user_watches"]; watches > 1048576 {
				t.Errorf("fs.inotify.max_user_watches = %d, exceeds GKE cap of 1048576", watches)
			}
			if !proto.Equal(nodeConfig.BootDisk, tt.wantBootDisk) {
				t.Errorf("BootDisk = %+v, want %+v", nodeConfig.BootDisk, tt.wantBootDisk)
			}
		})
	}
}

func TestBuildCreateClusterRequest_NestedVirtualization(t *testing.T) {
	tests := []struct {
		name string
		cfg  *Config
		want bool
	}{
		{
			name: "enabled",
			cfg: &Config{
				ProjectID:                  "test-project",
				ClusterName:                "test-cluster",
				ClusterLocation:            "us-west1-c",
				MachineType:                "n2-standard-8",
				EnableNestedVirtualization: true,
			},
			want: true,
		},
		{
			name: "disabled",
			cfg: &Config{
				ProjectID:       "test-project",
				ClusterName:     "test-cluster",
				ClusterLocation: "us-west1-c",
				MachineType:     "c3-standard-4",
			},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			parent := "projects/test-project/locations/us-west1-c"
			req := buildCreateClusterRequest(parent, tt.cfg)
			if req.Cluster == nil || len(req.Cluster.NodePools) == 0 {
				t.Fatal("expected non-empty node pools in request")
			}

			got := req.Cluster.NodePools[0].Config.GetAdvancedMachineFeatures().GetEnableNestedVirtualization()
			if got != tt.want {
				t.Errorf("EnableNestedVirtualization = %v, want %v", got, tt.want)
			}

			// A disabled knob must leave the field unset rather than send
			// false, so GKE applies its own default.
			if !tt.want && req.Cluster.NodePools[0].Config.GetAdvancedMachineFeatures() != nil {
				t.Errorf("expected AdvancedMachineFeatures to be nil when the knob is off")
			}
		})
	}
}

func TestNestedVirtualizationEnabled(t *testing.T) {
	poolWith := func(enabled *bool) *containerpb.NodePool {
		return &containerpb.NodePool{
			Config: &containerpb.NodeConfig{
				AdvancedMachineFeatures: &containerpb.AdvancedMachineFeatures{
					EnableNestedVirtualization: enabled,
				},
			},
		}
	}

	tests := []struct {
		name    string
		cluster *containerpb.Cluster
		want    bool
	}{
		{
			name:    "nil cluster",
			cluster: nil,
			want:    false,
		},
		{
			name:    "no node pools",
			cluster: &containerpb.Cluster{},
			want:    false,
		},
		{
			name: "pool without advanced machine features",
			cluster: &containerpb.Cluster{
				NodePools: []*containerpb.NodePool{{Config: &containerpb.NodeConfig{}}},
			},
			want: false,
		},
		{
			name: "single pool with nested virtualization",
			cluster: &containerpb.Cluster{
				NodePools: []*containerpb.NodePool{poolWith(proto.Bool(true))},
			},
			want: true,
		},
		{
			name: "second pool carries the KVM nodes",
			cluster: &containerpb.Cluster{
				NodePools: []*containerpb.NodePool{
					poolWith(proto.Bool(false)),
					poolWith(proto.Bool(true)),
				},
			},
			want: true,
		},
		{
			name: "every pool disabled",
			cluster: &containerpb.Cluster{
				NodePools: []*containerpb.NodePool{
					poolWith(proto.Bool(false)),
					poolWith(nil),
				},
			},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := nestedVirtualizationEnabled(tt.cluster); got != tt.want {
				t.Errorf("nestedVirtualizationEnabled() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestNodeSysctlsConfigured(t *testing.T) {
	poolWith := func(sysctls map[string]string) *containerpb.NodePool {
		return &containerpb.NodePool{
			Config: &containerpb.NodeConfig{
				LinuxNodeConfig: &containerpb.LinuxNodeConfig{
					Sysctls: sysctls,
				},
			},
		}
	}

	partialSysctls := maps.Clone(requiredNodeSysctls)
	delete(partialSysctls, "fs.inotify.max_user_watches")

	tests := []struct {
		name    string
		cluster *containerpb.Cluster
		want    bool
	}{
		{
			name:    "nil cluster",
			cluster: nil,
			want:    false,
		},
		{
			name:    "no node pools",
			cluster: &containerpb.Cluster{},
			want:    false,
		},
		{
			name: "pool without linux node config",
			cluster: &containerpb.Cluster{
				NodePools: []*containerpb.NodePool{{Config: &containerpb.NodeConfig{}}},
			},
			want: false,
		},
		{
			name: "pool missing required sysctl",
			cluster: &containerpb.Cluster{
				NodePools: []*containerpb.NodePool{poolWith(partialSysctls)},
			},
			want: false,
		},
		{
			name: "single pool with required sysctls",
			cluster: &containerpb.Cluster{
				NodePools: []*containerpb.NodePool{poolWith(maps.Clone(requiredNodeSysctls))},
			},
			want: true,
		},
		{
			name: "second pool carries required sysctls",
			cluster: &containerpb.Cluster{
				NodePools: []*containerpb.NodePool{
					poolWith(nil),
					poolWith(maps.Clone(requiredNodeSysctls)),
				},
			},
			want: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := nodeSysctlsConfigured(tt.cluster); got != tt.want {
				t.Errorf("nodeSysctlsConfigured() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestValidateBootDisk(t *testing.T) {
	tests := []struct {
		name    string
		cfg     Config
		wantErr string
	}{
		{
			name: "valid positive boot disk size",
			cfg:  Config{BootDiskSizeGB: 500},
		},
		{
			name: "valid hyperdisk with IOPS and throughput",
			cfg: Config{
				BootDiskSizeGB:                    500,
				BootDiskType:                      "hyperdisk-balanced",
				BootDiskProvisionedIOPS:           12000,
				BootDiskProvisionedThroughputMBps: 1200,
			},
		},
		{
			name: "IOPS and throughput with empty type (defaults to hyperdisk-balanced)",
			cfg: Config{
				BootDiskProvisionedIOPS:           12000,
				BootDiskProvisionedThroughputMBps: 1200,
			},
		},
		{
			name: "zero boot disk size (unset/default)",
			cfg:  Config{BootDiskSizeGB: 0},
		},
		{
			name:    "negative boot disk size",
			cfg:     Config{BootDiskSizeGB: -1},
			wantErr: "boot disk size -1 is invalid: must be greater than or equal to 0",
		},
		{
			name:    "negative boot disk provisioned IOPS",
			cfg:     Config{BootDiskProvisionedIOPS: -100},
			wantErr: "boot disk provisioned IOPS -100 is invalid: must be greater than or equal to 0",
		},
		{
			name:    "negative boot disk provisioned throughput",
			cfg:     Config{BootDiskProvisionedThroughputMBps: -50},
			wantErr: "boot disk provisioned throughput -50 is invalid: must be greater than or equal to 0",
		},
		{
			name: "provisioned IOPS on non-hyperdisk type",
			cfg: Config{
				BootDiskType:            "pd-balanced",
				BootDiskProvisionedIOPS: 12000,
			},
			wantErr: `boot disk provisioned IOPS/throughput requires --boot-disk-type=hyperdisk-balanced, got "pd-balanced"`,
		},
		{
			name: "provisioned throughput on non-hyperdisk type",
			cfg: Config{
				BootDiskType:                      "pd-balanced",
				BootDiskProvisionedThroughputMBps: 1200,
			},
			wantErr: `boot disk provisioned IOPS/throughput requires --boot-disk-type=hyperdisk-balanced, got "pd-balanced"`,
		},
		{
			name: "provisioned IOPS on mixed-case hyperdisk type",
			cfg: Config{
				BootDiskType:                      "Hyperdisk-Balanced",
				BootDiskProvisionedIOPS:           12000,
				BootDiskProvisionedThroughputMBps: 1200,
			},
			wantErr: `boot disk provisioned IOPS/throughput requires --boot-disk-type=hyperdisk-balanced, got "Hyperdisk-Balanced"`,
		},
		{
			name: "provisioned IOPS without throughput",
			cfg: Config{
				BootDiskType:            "hyperdisk-balanced",
				BootDiskProvisionedIOPS: 12000,
			},
			wantErr: "--boot-disk-provisioned-iops and --boot-disk-provisioned-throughput must be set together",
		},
		{
			name: "provisioned throughput without IOPS",
			cfg: Config{
				BootDiskType:                      "hyperdisk-balanced",
				BootDiskProvisionedThroughputMBps: 1200,
			},
			wantErr: "--boot-disk-provisioned-iops and --boot-disk-provisioned-throughput must be set together",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfgCopy := tt.cfg
			err := validateBootDisk(&cfgCopy)
			if tt.wantErr != "" {
				if err == nil {
					t.Fatalf("expected error %q, got nil", tt.wantErr)
				}
				if err.Error() != tt.wantErr {
					t.Errorf("got error %q, want %q", err.Error(), tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestBootDiskMatches(t *testing.T) {
	pool := func(diskType string, sizeGb int32, bootDisk *containerpb.BootDisk) *containerpb.NodePool {
		return &containerpb.NodePool{Config: &containerpb.NodeConfig{
			DiskType:   diskType,
			DiskSizeGb: sizeGb,
			BootDisk:   bootDisk,
		}}
	}
	defaultPool := pool("hyperdisk-balanced", 100, &containerpb.BootDisk{DiskType: "hyperdisk-balanced", SizeGb: 100})
	provisionedPool := pool("hyperdisk-balanced", 500, &containerpb.BootDisk{
		DiskType:              "hyperdisk-balanced",
		SizeGb:                500,
		ProvisionedIops:       12000,
		ProvisionedThroughput: 1200,
	})
	// Type left empty: provisioned IOPS/throughput imply hyperdisk-balanced.
	provisioned := &Config{BootDiskSizeGB: 500, BootDiskProvisionedIOPS: 12000, BootDiskProvisionedThroughputMBps: 1200}

	tests := []struct {
		name    string
		cluster *containerpb.Cluster
		cfg     *Config
		want    bool
	}{
		{
			name:    "no node pools",
			cluster: &containerpb.Cluster{},
			cfg:     provisioned,
			want:    false,
		},
		{
			name:    "pool at GKE default size and performance",
			cluster: &containerpb.Cluster{NodePools: []*containerpb.NodePool{defaultPool}},
			cfg:     provisioned,
			want:    false,
		},
		// Each of the next four differs from the request in one setting only.
		{
			name: "right size at GKE default performance",
			cluster: &containerpb.Cluster{NodePools: []*containerpb.NodePool{
				pool("hyperdisk-balanced", 500, &containerpb.BootDisk{DiskType: "hyperdisk-balanced", SizeGb: 500}),
			}},
			cfg:  provisioned,
			want: false,
		},
		{
			name: "IOPS differs",
			cluster: &containerpb.Cluster{NodePools: []*containerpb.NodePool{
				pool("hyperdisk-balanced", 500, &containerpb.BootDisk{
					DiskType:              "hyperdisk-balanced",
					SizeGb:                500,
					ProvisionedIops:       6000,
					ProvisionedThroughput: 1200,
				}),
			}},
			cfg:  provisioned,
			want: false,
		},
		{
			name: "throughput differs",
			cluster: &containerpb.Cluster{NodePools: []*containerpb.NodePool{
				pool("hyperdisk-balanced", 500, &containerpb.BootDisk{
					DiskType:              "hyperdisk-balanced",
					SizeGb:                500,
					ProvisionedIops:       12000,
					ProvisionedThroughput: 600,
				}),
			}},
			cfg:  provisioned,
			want: false,
		},
		{
			name: "size differs",
			cluster: &containerpb.Cluster{NodePools: []*containerpb.NodePool{
				pool("hyperdisk-balanced", 100, &containerpb.BootDisk{
					DiskType:              "hyperdisk-balanced",
					SizeGb:                100,
					ProvisionedIops:       12000,
					ProvisionedThroughput: 1200,
				}),
			}},
			cfg:  provisioned,
			want: false,
		},
		{
			name:    "pool already provisioned",
			cluster: &containerpb.Cluster{NodePools: []*containerpb.NodePool{provisionedPool}},
			cfg:     provisioned,
			want:    true,
		},
		{
			name:    "second pool provisioned",
			cluster: &containerpb.Cluster{NodePools: []*containerpb.NodePool{defaultPool, provisionedPool}},
			cfg:     provisioned,
			want:    true,
		},
		{
			name:    "only size requested and matching",
			cluster: &containerpb.Cluster{NodePools: []*containerpb.NodePool{pool("pd-balanced", 200, nil)}},
			cfg:     &Config{BootDiskSizeGB: 200},
			want:    true,
		},
		{
			name:    "type differs",
			cluster: &containerpb.Cluster{NodePools: []*containerpb.NodePool{pool("pd-balanced", 100, nil)}},
			cfg:     &Config{BootDiskType: "pd-ssd"},
			want:    false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := bootDiskMatches(tt.cluster, tt.cfg); got != tt.want {
				t.Errorf("bootDiskMatches() = %v, want %v", got, tt.want)
			}
		})
	}
}

// validateClusterName is GKE's rule — [a-z]([-a-z0-9]*[a-z0-9])?, at most 40
// characters — applied before the create is sent, each rejection naming the
// one rule the name broke. The installer's gcp.ValidClusterName is the same
// rule with the same wording.
func TestValidateClusterName(t *testing.T) {
	tests := []struct {
		name    string
		cluster string
		wantErr string
	}{
		{name: "default", cluster: "substrate-poc"},
		{name: "one letter", cluster: "a"},
		{name: "digits and hyphens", cluster: "c3-standard-4"},
		{name: "forty characters", cluster: strings.Repeat("a", 40)},
		{name: "surrounding space is trimmed", cluster: " substrate-poc "},
		{name: "empty", cluster: "", wantErr: "a cluster name is required"},
		{name: "only spaces", cluster: "  ", wantErr: "a cluster name is required"},
		{name: "forty-one characters", cluster: strings.Repeat("a", 41), wantErr: "is 41 characters; GKE allows at most 40"},
		{name: "leading digit", cluster: "1cluster", wantErr: "must start with a lowercase letter"},
		{name: "leading hyphen", cluster: "-cluster", wantErr: "must start with a lowercase letter"},
		{name: "leading capital", cluster: "Cluster", wantErr: "must start with a lowercase letter"},
		{name: "trailing hyphen", cluster: "cluster-", wantErr: "must not end with a hyphen"},
		{name: "underscore", cluster: "my_cluster", wantErr: `contains '_': only lowercase letters, digits and hyphens are allowed`},
		{name: "capital inside", cluster: "myCluster", wantErr: `contains 'C': only lowercase letters, digits and hyphens are allowed`},
		{name: "dot", cluster: "my.cluster", wantErr: `contains '.': only lowercase letters, digits and hyphens are allowed`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Config{ClusterName: tt.cluster}
			err := validateClusterName(&cfg)
			if tt.wantErr != "" {
				if err == nil {
					t.Fatalf("expected error containing %q, got nil", tt.wantErr)
				}
				if !strings.Contains(err.Error(), tt.wantErr) {
					t.Errorf("got error %q, want containing %q", err.Error(), tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if cfg.ClusterName != strings.TrimSpace(tt.cluster) {
				t.Errorf("ClusterName = %q, want trimmed %q", cfg.ClusterName, strings.TrimSpace(tt.cluster))
			}
		})
	}
}

func TestValidateClusterLocation(t *testing.T) {
	tests := []struct {
		name    string
		cfg     Config
		wantErr string
	}{
		{
			name: "compatible default us-west1 and us-west1-c",
			cfg:  Config{Region: "us-west1", ClusterLocation: "us-west1-c"},
		},
		{
			name: "compatible zone in region",
			cfg:  Config{Region: "us-central1", ClusterLocation: "us-central1-a"},
		},
		{
			name: "compatible regional cluster location",
			cfg:  Config{Region: "us-central1", ClusterLocation: "us-central1"},
		},
		{
			name:    "incompatible zone and region",
			cfg:     Config{Region: "us-central1", ClusterLocation: "us-west1-c"},
			wantErr: `cluster location "us-west1-c" is not compatible with region "us-central1"`,
		},
		{
			name:    "incompatible regions",
			cfg:     Config{Region: "us-central1", ClusterLocation: "us-west1"},
			wantErr: `cluster location "us-west1" is not compatible with region "us-central1"`,
		},
		{
			name:    "similar prefix but different region number",
			cfg:     Config{Region: "us-central1", ClusterLocation: "us-central2-c"},
			wantErr: `cluster location "us-central2-c" is not compatible with region "us-central1"`,
		},
		{
			name:    "missing region",
			cfg:     Config{Region: "", ClusterLocation: "us-central1-c"},
			wantErr: "--region is required",
		},
		{
			name:    "missing cluster location",
			cfg:     Config{Region: "us-central1", ClusterLocation: ""},
			wantErr: "--cluster-location is required",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfgCopy := tt.cfg
			err := validateClusterLocation(&cfgCopy)
			if tt.wantErr != "" {
				if err == nil {
					t.Fatalf("expected error containing %q, got nil", tt.wantErr)
				}
				if !strings.Contains(err.Error(), tt.wantErr) {
					t.Errorf("got error %q, want containing %q", err.Error(), tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestValidateReleaseChannel(t *testing.T) {
	tests := []struct {
		name    string
		cfg     Config
		want    string
		wantErr string
	}{
		{
			name: "unset leaves the cluster on GKE's default channel",
			cfg:  Config{ReleaseChannel: ""},
		},
		{
			name: "rapid",
			cfg:  Config{ReleaseChannel: "rapid"},
			want: "rapid",
		},
		{
			name: "none is a real choice, not the same as unset",
			cfg:  Config{ReleaseChannel: "none"},
			want: "none",
		},
		{
			name: "case and surrounding space are normalized",
			cfg:  Config{ReleaseChannel: "  Regular "},
			want: "regular",
		},
		{
			name:    "unknown channel",
			cfg:     Config{ReleaseChannel: "nightly"},
			wantErr: `release channel "nightly" is invalid: must be one of extended, none, rapid, regular, stable`,
		},
		{
			name:    "extended cannot carry the beta APIs this tool enables",
			cfg:     Config{ReleaseChannel: "extended"},
			wantErr: "does not allow the Kubernetes beta APIs",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfgCopy := tt.cfg
			err := validateReleaseChannel(&cfgCopy)
			if tt.wantErr != "" {
				if err == nil {
					t.Fatalf("expected error containing %q, got nil", tt.wantErr)
				}
				if !strings.Contains(err.Error(), tt.wantErr) {
					t.Errorf("got error %q, want containing %q", err.Error(), tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if cfgCopy.ReleaseChannel != tt.want {
				t.Errorf("got normalized channel %q, want %q", cfgCopy.ReleaseChannel, tt.want)
			}
		})
	}
}

func TestBuildCreateClusterRequest_ReleaseChannel(t *testing.T) {
	tests := []struct {
		name        string
		channel     string
		wantSet     bool
		wantChannel containerpb.ReleaseChannel_Channel
	}{
		{
			// The important case: no channel field at all, so GKE applies its
			// own default. Sending UNSPECIFIED here instead would unenroll the
			// cluster from release channels, which is a different cluster.
			name:    "unset sends no channel",
			channel: "",
			wantSet: false,
		},
		{
			name:        "rapid",
			channel:     "rapid",
			wantSet:     true,
			wantChannel: containerpb.ReleaseChannel_RAPID,
		},
		{
			name:        "regular",
			channel:     "regular",
			wantSet:     true,
			wantChannel: containerpb.ReleaseChannel_REGULAR,
		},
		{
			name:        "stable",
			channel:     "stable",
			wantSet:     true,
			wantChannel: containerpb.ReleaseChannel_STABLE,
		},
		{
			name:        "none unenrolls the cluster explicitly",
			channel:     "none",
			wantSet:     true,
			wantChannel: containerpb.ReleaseChannel_UNSPECIFIED,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &Config{
				ProjectID:       "test-project",
				ClusterName:     "test-cluster",
				ClusterLocation: "us-west1-c",
				MachineType:     "c3-standard-4",
				ReleaseChannel:  tt.channel,
			}
			req := buildCreateClusterRequest("projects/test-project/locations/us-west1-c", cfg)
			got := req.Cluster.ReleaseChannel
			if !tt.wantSet {
				if got != nil {
					t.Fatalf("expected no ReleaseChannel, got %v", got)
				}
				return
			}
			if got == nil {
				t.Fatal("expected ReleaseChannel to be set, got nil")
			}
			if got.Channel != tt.wantChannel {
				t.Errorf("got channel %v, want %v", got.Channel, tt.wantChannel)
			}
		})
	}
}

// An empty version would let GKE pick the channel's default, which can be
// below 1.37, so it becomes 1.37; anything else is kept as given.
func TestValidateClusterVersion(t *testing.T) {
	for _, tt := range []struct {
		version string
		want    string
		wantErr bool
	}{
		{version: "", want: "1.37"},
		{version: "latest", want: "latest"},
		{version: "1.37", want: "1.37"},
		{version: "1.37.1-gke.1000000", want: "1.37.1-gke.1000000"},
		{version: "1.38", want: "1.38"},
		{version: "1.36", wantErr: true},
		{version: "1.35.8-gke.1225000", wantErr: true},
	} {
		t.Run(tt.version, func(t *testing.T) {
			cfg := &Config{ClusterVersion: tt.version}
			err := validateClusterVersion(cfg)
			if (err != nil) != tt.wantErr {
				t.Errorf("validateClusterVersion(%q) = %v, wantErr %v", tt.version, err, tt.wantErr)
			}
			if !tt.wantErr && cfg.ClusterVersion != tt.want {
				t.Errorf("validateClusterVersion(%q) left version %q, want %q", tt.version, cfg.ClusterVersion, tt.want)
			}
		})
	}
}

// The control plane and every node pool are held to 1.37: GKE lets pools
// trail the control plane, and a kubelet below 1.37 cannot mount pod
// certificates without the beta gate.
func TestCheckExistingClusterVersions(t *testing.T) {
	cfg := &Config{ProjectID: "my-project", ClusterName: "substrate-poc", ClusterLocation: "us-west1-c"}
	pool := func(name, version string) *containerpb.NodePool {
		return &containerpb.NodePool{Name: name, Version: version}
	}
	tests := []struct {
		name    string
		cluster *containerpb.Cluster
		wantErr string
	}{
		{
			name: "1.37 throughout",
			cluster: &containerpb.Cluster{CurrentMasterVersion: "1.37.1-gke.1000000",
				NodePools: []*containerpb.NodePool{pool("default-pool", "1.37.1-gke.1000000")}},
		},
		{
			name:    "1.36 control plane",
			cluster: &containerpb.Cluster{CurrentMasterVersion: "1.36.4-gke.1247000"},
			wantErr: "control plane runs 1.36.4-gke.1247000",
		},
		{
			name: "1.37 control plane, one 1.36 pool",
			cluster: &containerpb.Cluster{CurrentMasterVersion: "1.37.1-gke.1000000",
				NodePools: []*containerpb.NodePool{pool("old", "1.36.4-gke.1247000"), pool("new", "1.37.1-gke.1000000")}},
			wantErr: "node pools below 1.37, the oldest release Agent Substrate supports: old (1.36.4-gke.1247000)",
		},
		{
			name: "unreadable versions are left alone",
			cluster: &containerpb.Cluster{CurrentMasterVersion: "",
				NodePools: []*containerpb.NodePool{pool("mystery", "")}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkExistingClusterVersions(cfg, tt.cluster)
			switch {
			case tt.wantErr == "" && err != nil:
				t.Errorf("got %v, want no error", err)
			case tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)):
				t.Errorf("got %v, want an error containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestKubernetesMinor(t *testing.T) {
	tests := []struct {
		version string
		want    int
		wantOK  bool
	}{
		{version: "1.36.4-gke.1247000", want: 36, wantOK: true},
		{version: "1.37", want: 37, wantOK: true},
		{version: "1.100.0", want: 100, wantOK: true},
		{version: ""},
		{version: "latest"},
		{version: "2.0.0"},
		{version: "1.x.0"},
	}

	for _, tt := range tests {
		t.Run(tt.version, func(t *testing.T) {
			got, ok := kubernetesMinor(tt.version)
			if ok != tt.wantOK || got != tt.want {
				t.Errorf("kubernetesMinor(%q) = %d, %v; want %d, %v", tt.version, got, ok, tt.want, tt.wantOK)
			}
		})
	}
}

func TestBuildCreateClusterRequest_NodeAutoUpgrade(t *testing.T) {
	fixedNow := time.Date(2026, 12, 9, 18, 0, 0, 500_000_000, time.UTC)
	prevNow := nowUTC
	nowUTC = func() time.Time { return fixedNow }
	t.Cleanup(func() { nowUTC = prevNow })

	for _, tc := range []struct {
		name            string
		channel         string
		allowAuto       bool
		wantExclusion   bool
		wantPoolDisable bool
	}{
		{"default channel blocks via maintenance exclusion", "", false, true, false},
		{"rapid channel blocks via maintenance exclusion", "rapid", false, true, false},
		{"uppercase RAPID channel blocks via maintenance exclusion", "RAPID", false, true, false},
		{"regular channel blocks via maintenance exclusion", "regular", false, true, false},
		{"stable channel blocks via maintenance exclusion", "stable", false, true, false},
		{"no channel disables pool auto-upgrade directly", "none", false, false, true},
		{"mixed-case None channel disables pool auto-upgrade directly", "None", false, false, true},
		{"opt out on rapid channel leaves defaults", "rapid", true, false, false},
		{"opt out on no channel leaves defaults", "none", true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &Config{
				ProjectID:              "test-project",
				ClusterName:            "test-cluster",
				ClusterLocation:        "us-west1-c",
				MachineType:            "c3-standard-4",
				ReleaseChannel:         tc.channel,
				AllowNodeAutoUpgrade:   tc.allowAuto,
				SeparateSystemNodes:    true,
				SystemInfraMachineType: "e2-standard-4",
				PostgresMachineType:    "e2-standard-4",
			}
			req := buildCreateClusterRequest("projects/test-project/locations/us-west1-c", cfg)
			exclusions := req.GetCluster().GetMaintenancePolicy().GetWindow().GetMaintenanceExclusions()
			if tc.wantExclusion {
				w, ok := exclusions[noNodeUpgradesExclusionName]
				if !ok {
					t.Fatalf("missing maintenance exclusion %q: %+v", noNodeUpgradesExclusionName, exclusions)
				}
				wantStart := fixedNow.Truncate(time.Second)
				if got := w.GetStartTime().AsTime(); !got.Equal(wantStart) {
					t.Errorf("exclusion startTime = %v, want %v", got, wantStart)
				}
				if w.GetEndTime() != nil {
					t.Errorf("exclusion endTime = %v, want nil (computed by GKE for UNTIL_END_OF_SUPPORT)", w.GetEndTime())
				}
				opts := w.GetMaintenanceExclusionOptions()
				if opts.GetScope() != containerpb.MaintenanceExclusionOptions_NO_MINOR_OR_NODE_UPGRADES {
					t.Errorf("exclusion scope = %v, want NO_MINOR_OR_NODE_UPGRADES", opts.GetScope())
				}
				if opts.GetEndTimeBehavior() != containerpb.MaintenanceExclusionOptions_UNTIL_END_OF_SUPPORT {
					t.Errorf("exclusion endTimeBehavior = %v, want UNTIL_END_OF_SUPPORT", opts.GetEndTimeBehavior())
				}
			} else if len(exclusions) != 0 {
				t.Errorf("unexpected maintenance exclusions: %+v", exclusions)
			}

			for _, pool := range req.GetCluster().GetNodePools() {
				mgmt := pool.GetManagement()
				if tc.wantPoolDisable {
					if mgmt == nil || mgmt.GetAutoUpgrade() || !mgmt.GetAutoRepair() {
						t.Errorf("pool %q management = %+v, want {AutoUpgrade:false, AutoRepair:true}", pool.GetName(), mgmt)
					}
				} else if mgmt != nil {
					t.Errorf("pool %q management = %+v, want nil", pool.GetName(), mgmt)
				}
			}
		})
	}
}

func TestPoolsAllowingAutoUpgrade(t *testing.T) {
	fixedNow := time.Date(2026, 12, 9, 18, 0, 0, 0, time.UTC)
	prevNow := nowUTC
	nowUTC = func() time.Time { return fixedNow }
	t.Cleanup(func() { nowUTC = prevNow })

	workerDefault := &containerpb.NodePool{Name: "substrate-node-pool"}
	workerExtra := &containerpb.NodePool{
		Name:       "gpu-workers",
		Management: &containerpb.NodeManagement{AutoUpgrade: true, AutoRepair: true},
	}
	workerDisabled := &containerpb.NodePool{
		Name:       "substrate-node-pool",
		Management: &containerpb.NodeManagement{AutoUpgrade: false, AutoRepair: true},
	}
	sysEnabled := &containerpb.NodePool{
		Name:       systemInfraPoolName,
		Management: &containerpb.NodeManagement{AutoUpgrade: true, AutoRepair: true},
	}
	sysByLabel := &containerpb.NodePool{
		Name: "custom-infra-pool",
		Config: &containerpb.NodeConfig{
			Labels: map[string]string{workloadTypeLabel: systemInfraWorkloadType},
		},
		Management: &containerpb.NodeManagement{AutoUpgrade: true, AutoRepair: true},
	}

	for _, tc := range []struct {
		name    string
		cluster *containerpb.Cluster
		want    []string
	}{
		{
			name: "active UNTIL_END_OF_SUPPORT exclusion (nil EndTime)",
			cluster: &containerpb.Cluster{
				NodePools: []*containerpb.NodePool{workerDefault},
				MaintenancePolicy: &containerpb.MaintenancePolicy{
					Window: &containerpb.MaintenanceWindow{
						MaintenanceExclusions: map[string]*containerpb.TimeWindow{
							noNodeUpgradesExclusionName: {
								StartTime: timestamppb.New(fixedNow),
								Options: &containerpb.TimeWindow_MaintenanceExclusionOptions{
									MaintenanceExclusionOptions: &containerpb.MaintenanceExclusionOptions{
										Scope:           containerpb.MaintenanceExclusionOptions_NO_MINOR_OR_NODE_UPGRADES,
										EndTimeBehavior: containerpb.MaintenanceExclusionOptions_UNTIL_END_OF_SUPPORT,
									},
								},
							},
						},
					},
				},
			},
		},
		{
			name: "active UNTIL_END_OF_SUPPORT exclusion with GKE-populated future EndTime",
			cluster: &containerpb.Cluster{
				NodePools: []*containerpb.NodePool{workerDefault},
				MaintenancePolicy: &containerpb.MaintenancePolicy{
					Window: &containerpb.MaintenanceWindow{
						MaintenanceExclusions: map[string]*containerpb.TimeWindow{
							noNodeUpgradesExclusionName: {
								StartTime: timestamppb.New(fixedNow.Add(-time.Hour)),
								EndTime:   timestamppb.New(fixedNow.Add(24 * time.Hour)),
								Options: &containerpb.TimeWindow_MaintenanceExclusionOptions{
									MaintenanceExclusionOptions: &containerpb.MaintenanceExclusionOptions{
										Scope:           containerpb.MaintenanceExclusionOptions_NO_MINOR_OR_NODE_UPGRADES,
										EndTimeBehavior: containerpb.MaintenanceExclusionOptions_UNTIL_END_OF_SUPPORT,
									},
								},
							},
						},
					},
				},
			},
		},
		{
			name: "expired UNTIL_END_OF_SUPPORT exclusion (past EndTime)",
			cluster: &containerpb.Cluster{
				NodePools: []*containerpb.NodePool{workerDefault},
				MaintenancePolicy: &containerpb.MaintenancePolicy{
					Window: &containerpb.MaintenanceWindow{
						MaintenanceExclusions: map[string]*containerpb.TimeWindow{
							noNodeUpgradesExclusionName: {
								StartTime: timestamppb.New(fixedNow.Add(-48 * time.Hour)),
								EndTime:   timestamppb.New(fixedNow.Add(-time.Hour)),
								Options: &containerpb.TimeWindow_MaintenanceExclusionOptions{
									MaintenanceExclusionOptions: &containerpb.MaintenanceExclusionOptions{
										Scope:           containerpb.MaintenanceExclusionOptions_NO_MINOR_OR_NODE_UPGRADES,
										EndTimeBehavior: containerpb.MaintenanceExclusionOptions_UNTIL_END_OF_SUPPORT,
									},
								},
							},
						},
					},
				},
			},
			want: []string{"substrate-node-pool"},
		},
		{
			name: "active UNTIL_END_OF_SUPPORT exclusion within clock skew tolerance",
			cluster: &containerpb.Cluster{
				NodePools: []*containerpb.NodePool{workerDefault},
				MaintenancePolicy: &containerpb.MaintenancePolicy{
					Window: &containerpb.MaintenanceWindow{
						MaintenanceExclusions: map[string]*containerpb.TimeWindow{
							noNodeUpgradesExclusionName: {
								StartTime: timestamppb.New(fixedNow.Add(3 * time.Minute)),
								EndTime:   timestamppb.New(fixedNow.Add(24 * time.Hour)),
								Options: &containerpb.TimeWindow_MaintenanceExclusionOptions{
									MaintenanceExclusionOptions: &containerpb.MaintenanceExclusionOptions{
										Scope:           containerpb.MaintenanceExclusionOptions_NO_MINOR_OR_NODE_UPGRADES,
										EndTimeBehavior: containerpb.MaintenanceExclusionOptions_UNTIL_END_OF_SUPPORT,
									},
								},
							},
						},
					},
				},
			},
		},
		{
			name: "scheduled future exclusion does not block upgrades today",
			cluster: &containerpb.Cluster{
				NodePools: []*containerpb.NodePool{workerDefault},
				MaintenancePolicy: &containerpb.MaintenancePolicy{
					Window: &containerpb.MaintenanceWindow{
						MaintenanceExclusions: map[string]*containerpb.TimeWindow{
							"future-freeze": {
								StartTime: timestamppb.New(fixedNow.Add(time.Hour)),
								EndTime:   timestamppb.New(fixedNow.Add(24 * time.Hour)),
								Options: &containerpb.TimeWindow_MaintenanceExclusionOptions{
									MaintenanceExclusionOptions: &containerpb.MaintenanceExclusionOptions{
										Scope:           containerpb.MaintenanceExclusionOptions_NO_MINOR_OR_NODE_UPGRADES,
										EndTimeBehavior: containerpb.MaintenanceExclusionOptions_UNTIL_END_OF_SUPPORT,
									},
								},
							},
						},
					},
				},
			},
			want: []string{"substrate-node-pool"},
		},
		{
			name: "temporary fixed-end NO_UPGRADES exclusion still warns (auto-upgrades resume when it lapses)",
			cluster: &containerpb.Cluster{
				NodePools: []*containerpb.NodePool{workerDefault},
				MaintenancePolicy: &containerpb.MaintenancePolicy{
					Window: &containerpb.MaintenanceWindow{
						MaintenanceExclusions: map[string]*containerpb.TimeWindow{
							"freeze": {
								StartTime: timestamppb.New(fixedNow),
								EndTime:   timestamppb.New(fixedNow.Add(24 * time.Hour)),
								Options: &containerpb.TimeWindow_MaintenanceExclusionOptions{
									MaintenanceExclusionOptions: &containerpb.MaintenanceExclusionOptions{
										Scope: containerpb.MaintenanceExclusionOptions_NO_UPGRADES,
									},
								},
							},
						},
					},
				},
			},
			want: []string{"substrate-node-pool"},
		},
		{
			name: "expired exclusion",
			cluster: &containerpb.Cluster{
				NodePools: []*containerpb.NodePool{workerDefault},
				MaintenancePolicy: &containerpb.MaintenancePolicy{
					Window: &containerpb.MaintenanceWindow{
						MaintenanceExclusions: map[string]*containerpb.TimeWindow{
							"old": {
								StartTime: timestamppb.New(fixedNow.Add(-48 * time.Hour)),
								EndTime:   timestamppb.New(fixedNow.Add(-time.Hour)),
								Options: &containerpb.TimeWindow_MaintenanceExclusionOptions{
									MaintenanceExclusionOptions: &containerpb.MaintenanceExclusionOptions{
										Scope: containerpb.MaintenanceExclusionOptions_NO_MINOR_OR_NODE_UPGRADES,
									},
								},
							},
						},
					},
				},
			},
			want: []string{"substrate-node-pool"},
		},
		{
			name: "NO_MINOR_UPGRADES does not block node patch upgrades",
			cluster: &containerpb.Cluster{
				NodePools: []*containerpb.NodePool{workerDefault},
				MaintenancePolicy: &containerpb.MaintenancePolicy{
					Window: &containerpb.MaintenanceWindow{
						MaintenanceExclusions: map[string]*containerpb.TimeWindow{
							"minor-only": {
								StartTime: timestamppb.New(fixedNow),
								Options: &containerpb.TimeWindow_MaintenanceExclusionOptions{
									MaintenanceExclusionOptions: &containerpb.MaintenanceExclusionOptions{
										Scope:           containerpb.MaintenanceExclusionOptions_NO_MINOR_UPGRADES,
										EndTimeBehavior: containerpb.MaintenanceExclusionOptions_UNTIL_END_OF_SUPPORT,
									},
								},
							},
						},
					},
				},
			},
			want: []string{"substrate-node-pool"},
		},
		{
			name: "all pools auto-upgrade disabled",
			cluster: &containerpb.Cluster{
				NodePools: []*containerpb.NodePool{
					workerDisabled,
					{
						Name:       systemInfraPoolName,
						Management: &containerpb.NodeManagement{AutoUpgrade: false, AutoRepair: true},
					},
				},
			},
		},
		{
			name:    "cluster with no node pools",
			cluster: &containerpb.Cluster{},
		},
		{
			name: "system pools with auto-upgrade on are reported too",
			cluster: &containerpb.Cluster{
				NodePools: []*containerpb.NodePool{workerDisabled, sysEnabled, sysByLabel},
			},
			want: []string{systemInfraPoolName, "custom-infra-pool"},
		},
		{
			name: "multiple pools with auto-upgrade on",
			cluster: &containerpb.Cluster{
				NodePools: []*containerpb.NodePool{workerDefault, workerExtra, sysEnabled},
			},
			want: []string{"substrate-node-pool", "gpu-workers", systemInfraPoolName},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := poolsAllowingAutoUpgrade(tc.cluster); !slices.Equal(got, tc.want) {
				t.Errorf("poolsAllowingAutoUpgrade() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestAllowNodeAutoUpgradeFlagDefaults(t *testing.T) {
	if _, set := os.LookupEnv("ALLOW_NODE_AUTO_UPGRADE"); set {
		t.Skip("ALLOW_NODE_AUTO_UPGRADE is set in the environment; flag defaults depend on it")
	}
	for _, cmd := range []struct {
		name string
		flag string
	}{
		{"create cluster", clusterCmd.Flags().Lookup("allow-node-auto-upgrade").DefValue},
		{"bootstrap", bootstrapCmd.Flags().Lookup("allow-node-auto-upgrade").DefValue},
	} {
		if cmd.flag != "false" {
			t.Errorf("%s --allow-node-auto-upgrade default = %q, want %q", cmd.name, cmd.flag, "false")
		}
	}
}
