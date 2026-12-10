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
	"context"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/container/apiv1/containerpb"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// bootstrapConfig returns the Config `setup-gcp bootstrap` runs with when
// invoked with no flags, as the installer does, plus the environment values
// the installer passes for a cluster named substrate-test in us-west1-c.
// Network and Subnetwork are "default" because the wizard sends those unless
// the user changes them; it never reads them from an existing cluster.
func bootstrapConfig(t *testing.T) Config {
	t.Helper()
	if _, set := os.LookupEnv("ENABLE_DATAPLANE_V2"); set {
		t.Skip("ENABLE_DATAPLANE_V2 is set in the environment; the flag defaults under test depend on it")
	}
	if _, set := os.LookupEnv("ALLOW_NODE_AUTO_UPGRADE"); set {
		t.Skip("ALLOW_NODE_AUTO_UPGRADE is set in the environment; the flag defaults under test depend on it")
	}
	if err := bootstrapCmd.ParseFlags(nil); err != nil {
		t.Fatal(err)
	}
	c := cfg
	c.ProjectID = "acme"
	c.ProjectNumber = "42"
	c.Region = "us-west1"
	c.ClusterLocation = "us-west1-c"
	c.ClusterName = "substrate-test"
	c.Network = "default"
	c.Subnetwork = "default"
	return c
}

// syncedCluster is an existing cluster that already matches bootstrapConfig
// in every attribute createClusterIdempotent checks.
func syncedCluster() *containerpb.Cluster {
	return &containerpb.Cluster{
		Name: "substrate-test",
		NetworkConfig: &containerpb.NetworkConfig{
			Network:          "projects/acme/global/networks/default",
			Subnetwork:       "projects/acme/regions/us-west1/subnetworks/default",
			DatapathProvider: containerpb.DatapathProvider_ADVANCED_DATAPATH,
		},
		WorkloadIdentityConfig:     &containerpb.WorkloadIdentityConfig{WorkloadPool: "acme.svc.id.goog"},
		EnableK8SBetaApis:          &containerpb.K8SBetaAPIConfig{EnabledApis: requiredBetaAPIs},
		ManagedOpentelemetryConfig: &containerpb.ManagedOpenTelemetryConfig{Scope: containerpb.ManagedOpenTelemetryConfig_COLLECTION_AND_INSTRUMENTATION_COMPONENTS.Enum()},
		ReleaseChannel:             &containerpb.ReleaseChannel{Channel: containerpb.ReleaseChannel_RAPID},
		MaintenancePolicy: &containerpb.MaintenancePolicy{
			Window: &containerpb.MaintenanceWindow{
				MaintenanceExclusions: map[string]*containerpb.TimeWindow{
					noNodeUpgradesExclusionName: {
						StartTime: timestamppb.New(nowUTC()),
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
		NodePools: []*containerpb.NodePool{{
			Name: "substrate-node-pool",
			Config: &containerpb.NodeConfig{
				AdvancedMachineFeatures: &containerpb.AdvancedMachineFeatures{EnableNestedVirtualization: proto.Bool(true)},
				LinuxNodeConfig: &containerpb.LinuxNodeConfig{
					Sysctls: maps.Clone(requiredNodeSysctls),
				},
			},
		}},
	}
}

// Review question: bootstrap never registers --enable-dataplane-v2, so is
// cfg.EnableDataplaneV2 always false under bootstrap? `create cluster`
// registers that flag on the same package-level cfg, and pflag writes a
// flag's default into its variable when the flag is defined, so bootstrap
// inherits the same default (true).
func TestBootstrapEnablesDataplaneV2ByDefault(t *testing.T) {
	c := bootstrapConfig(t)
	if !c.EnableDataplaneV2 {
		t.Errorf("bootstrap runs with EnableDataplaneV2=false; it would create clusters without Dataplane V2 and treat existing Dataplane V2 clusters as a mismatch")
	}
	req := buildCreateClusterRequest("projects/acme/locations/us-west1-c", &c)
	if got := req.GetCluster().GetNetworkConfig().GetDatapathProvider(); got != containerpb.DatapathProvider_ADVANCED_DATAPATH {
		t.Errorf("bootstrap would create a cluster with datapath %v, want ADVANCED_DATAPATH", got)
	}
}

// An existing cluster that already matches needs no changes at all. This also
// checks the fake: a synced cluster must produce no mutating calls.
func TestBootstrapLeavesASyncedClusterAlone(t *testing.T) {
	f := newFakeGCP(t)
	f.cluster = syncedCluster()
	c := bootstrapConfig(t)
	if err := createClusterIdempotent(context.Background(), &c); err != nil {
		t.Fatal(err)
	}
	if calls := f.calls(); len(calls) != 0 {
		t.Errorf("synced cluster got mutating calls %v, want none", calls)
	}
}

// Review question: does bootstrap delete and recreate an existing cluster
// whose network, subnetwork, or Dataplane V2 setting differs from its
// configuration? The installer's provision step promises an existing cluster
// is only filled in (bucket, IAM, dashboards), and the wizard sends
// NETWORK=default and SUBNETWORK=default for any cluster the user picks.
// Deleting the cluster destroys the user's workloads, so none of these
// differences may lead to DeleteCluster or CreateCluster.
func TestBootstrapNeverRecreatesAnExistingCluster(t *testing.T) {
	tests := []struct {
		name  string
		drift func(*containerpb.Cluster)
	}{
		{"custom VPC network", func(c *containerpb.Cluster) {
			c.NetworkConfig.Network = "projects/acme/global/networks/team-vpc"
		}},
		{"custom subnetwork", func(c *containerpb.Cluster) {
			c.NetworkConfig.Subnetwork = "projects/acme/regions/us-west1/subnetworks/team-subnet"
		}},
		{"Dataplane V2 off", func(c *containerpb.Cluster) {
			c.NetworkConfig.DatapathProvider = containerpb.DatapathProvider_LEGACY_DATAPATH
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeGCP(t)
			f.cluster = syncedCluster()
			tt.drift(f.cluster)
			c := bootstrapConfig(t)
			if err := createClusterIdempotent(context.Background(), &c); err != nil {
				t.Fatal(err)
			}
			calls := f.calls()
			if slices.Contains(calls, "DeleteCluster") || slices.Contains(calls, "CreateCluster") {
				t.Errorf("bootstrap recreated an existing cluster over a %s: calls %v", tt.name, calls)
			}
		})
	}
}

// The boot disk is set only when the tool creates the cluster. Re-running
// with the same --boot-disk-* settings changes nothing and does not warn;
// re-running with different ones warns with the wanted values and a remedy,
// and still changes nothing.
func TestBootstrapLeavesAnExistingBootDiskAlone(t *testing.T) {
	const bootDiskWarning = "no node pool with the requested boot disk"
	f := newFakeGCP(t)
	c := bootstrapConfig(t)
	c.BootDiskSizeGB = 500
	c.BootDiskType = ""
	c.BootDiskProvisionedIOPS = 12000
	c.BootDiskProvisionedThroughputMBps = 1200
	logs := captureLogs(t)

	if err := createClusterIdempotent(context.Background(), &c); err != nil {
		t.Fatal(err)
	}
	if calls := f.calls(); !slices.Equal(calls, []string{"CreateCluster"}) {
		t.Fatalf("first run made calls %v, want [CreateCluster]", calls)
	}

	logs.Reset()
	if err := createClusterIdempotent(context.Background(), &c); err != nil {
		t.Fatal(err)
	}
	if calls := f.calls(); len(calls) != 1 {
		t.Errorf("re-run with the same boot disk made calls %v, want none", calls[1:])
	}
	if out := logs.String(); strings.Contains(out, bootDiskWarning) {
		t.Errorf("re-run with the same boot disk warned:\n%s", out)
	}

	logs.Reset()
	c.BootDiskProvisionedIOPS = 8000
	if err := createClusterIdempotent(context.Background(), &c); err != nil {
		t.Fatal(err)
	}
	if calls := f.calls(); len(calls) != 1 {
		t.Errorf("re-run with a different boot disk made calls %v, want none", calls[1:])
	}
	out := logs.String()
	for _, want := range []string{
		bootDiskWarning,
		"want_size_gb=500",
		"want_type=hyperdisk-balanced",
		"want_provisioned_iops=8000",
		"want_provisioned_throughput_mibps=1200",
		"gcloud container node-pools update",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("boot disk warning lacks %q:\n%s", want, out)
		}
	}
}

func TestBootstrapLeavesExistingNodeAutoUpgradeAlone(t *testing.T) {
	const autoUpgradeWarning = "Existing cluster allows automatic node upgrades"

	t.Run("create then rerun emits no warning and makes no updates", func(t *testing.T) {
		f := newFakeGCP(t)
		c := bootstrapConfig(t)
		logs := captureLogs(t)
		if err := createClusterIdempotent(context.Background(), &c); err != nil {
			t.Fatal(err)
		}
		logs.Reset()
		if err := createClusterIdempotent(context.Background(), &c); err != nil {
			t.Fatal(err)
		}
		if calls := f.calls(); len(calls) != 1 {
			t.Errorf("re-run made calls %v, want only initial create", calls)
		}
		if out := logs.String(); strings.Contains(out, autoUpgradeWarning) {
			t.Errorf("re-run warned unexpectedly:\n%s", out)
		}
	})

	t.Run("existing release-channel cluster warns with exclusion command", func(t *testing.T) {
		f := newFakeGCP(t)
		cl := syncedCluster()
		cl.MaintenancePolicy = nil
		cl.ReleaseChannel = &containerpb.ReleaseChannel{Channel: containerpb.ReleaseChannel_RAPID}
		f.cluster = cl
		c := bootstrapConfig(t)
		logs := captureLogs(t)

		if err := createClusterIdempotent(context.Background(), &c); err != nil {
			t.Fatal(err)
		}
		if calls := f.calls(); len(calls) != 0 {
			t.Errorf("existing cluster got mutating calls %v, want none", calls)
		}
		out := logs.String()
		for _, want := range []string{
			autoUpgradeWarning,
			"--allow-node-auto-upgrade",
			"gcloud container clusters update substrate-test",
			"--add-maintenance-exclusion-scope=no_minor_or_node_upgrades",
			"--add-maintenance-exclusion-until-end-of-support",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("warning lacks %q:\n%s", want, out)
			}
		}
	})

	t.Run("existing no-channel cluster names offending pools in remedy", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			rc   *containerpb.ReleaseChannel
		}{
			{"nil release channel", nil},
			{"unspecified release channel", &containerpb.ReleaseChannel{Channel: containerpb.ReleaseChannel_UNSPECIFIED}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := newFakeGCP(t)
				cl := syncedCluster()
				cl.MaintenancePolicy = nil
				cl.ReleaseChannel = tc.rc
				cl.NodePools = append(cl.NodePools, &containerpb.NodePool{Name: "extra-workers"})
				f.cluster = cl
				c := bootstrapConfig(t)
				logs := captureLogs(t)

				if err := createClusterIdempotent(context.Background(), &c); err != nil {
					t.Fatal(err)
				}
				if calls := f.calls(); len(calls) != 0 {
					t.Errorf("existing cluster got mutating calls %v, want none", calls)
				}
				out := logs.String()
				for _, want := range []string{
					autoUpgradeWarning,
					"gcloud container node-pools update substrate-node-pool",
					"gcloud container node-pools update extra-workers",
					"--no-enable-autoupgrade",
				} {
					if !strings.Contains(out, want) {
						t.Errorf("warning lacks %q:\n%s", want, out)
					}
				}
				if strings.Contains(out, "<NODE_POOL>") {
					t.Errorf("warning should name actual pools, not <NODE_POOL>:\n%s", out)
				}
			})
		}
	})

	t.Run("AllowNodeAutoUpgrade suppresses warning", func(t *testing.T) {
		f := newFakeGCP(t)
		cl := syncedCluster()
		cl.MaintenancePolicy = nil
		cl.ReleaseChannel = &containerpb.ReleaseChannel{Channel: containerpb.ReleaseChannel_RAPID}
		f.cluster = cl
		c := bootstrapConfig(t)
		c.AllowNodeAutoUpgrade = true
		logs := captureLogs(t)

		if err := createClusterIdempotent(context.Background(), &c); err != nil {
			t.Fatal(err)
		}
		if out := logs.String(); strings.Contains(out, autoUpgradeWarning) {
			t.Errorf("AllowNodeAutoUpgrade=true still warned:\n%s", out)
		}
	})

	t.Run("existing cluster with temporary freeze warns with expiry", func(t *testing.T) {
		f := newFakeGCP(t)
		cl := syncedCluster()
		cl.ReleaseChannel = &containerpb.ReleaseChannel{Channel: containerpb.ReleaseChannel_RAPID}
		cl.MaintenancePolicy = &containerpb.MaintenancePolicy{
			Window: &containerpb.MaintenanceWindow{
				MaintenanceExclusions: map[string]*containerpb.TimeWindow{
					"temp-freeze": {
						StartTime: timestamppb.New(nowUTC().Add(-time.Hour)),
						EndTime:   timestamppb.New(nowUTC().Add(48 * time.Hour)),
						Options: &containerpb.TimeWindow_MaintenanceExclusionOptions{
							MaintenanceExclusionOptions: &containerpb.MaintenanceExclusionOptions{
								Scope: containerpb.MaintenanceExclusionOptions_NO_UPGRADES,
							},
						},
					},
				},
			},
		}
		f.cluster = cl
		c := bootstrapConfig(t)
		logs := captureLogs(t)

		if err := createClusterIdempotent(context.Background(), &c); err != nil {
			t.Fatal(err)
		}
		out := logs.String()
		for _, want := range []string{autoUpgradeWarning, "temporary_exclusion_ends="} {
			if !strings.Contains(out, want) {
				t.Errorf("warning lacks %q:\n%s", want, out)
			}
		}
	})

	t.Run("existing cluster with future exclusion using same name removes it first in remedy", func(t *testing.T) {
		f := newFakeGCP(t)
		cl := syncedCluster()
		cl.ReleaseChannel = &containerpb.ReleaseChannel{Channel: containerpb.ReleaseChannel_RAPID}
		cl.MaintenancePolicy = &containerpb.MaintenancePolicy{
			Window: &containerpb.MaintenanceWindow{
				MaintenanceExclusions: map[string]*containerpb.TimeWindow{
					noNodeUpgradesExclusionName: {
						StartTime: timestamppb.New(nowUTC().Add(24 * time.Hour)),
						Options: &containerpb.TimeWindow_MaintenanceExclusionOptions{
							MaintenanceExclusionOptions: &containerpb.MaintenanceExclusionOptions{
								Scope:           containerpb.MaintenanceExclusionOptions_NO_MINOR_OR_NODE_UPGRADES,
								EndTimeBehavior: containerpb.MaintenanceExclusionOptions_UNTIL_END_OF_SUPPORT,
							},
						},
					},
				},
			},
		}
		f.cluster = cl
		c := bootstrapConfig(t)
		logs := captureLogs(t)

		if err := createClusterIdempotent(context.Background(), &c); err != nil {
			t.Fatal(err)
		}
		out := logs.String()
		for _, want := range []string{
			"--remove-maintenance-exclusion=" + noNodeUpgradesExclusionName,
			"--add-maintenance-exclusion-name=" + noNodeUpgradesExclusionName,
		} {
			if !strings.Contains(out, want) {
				t.Errorf("warning lacks %q:\n%s", want, out)
			}
		}
	})

	t.Run("existing cluster with expired UNTIL_END_OF_SUPPORT includes runnable command and EoS upgrade note", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			wantRemove bool
		}{
			{noNodeUpgradesExclusionName, true},
			{"custom-eos-exclusion", false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := newFakeGCP(t)
				cl := syncedCluster()
				cl.ReleaseChannel = &containerpb.ReleaseChannel{Channel: containerpb.ReleaseChannel_RAPID}
				cl.MaintenancePolicy = &containerpb.MaintenancePolicy{
					Window: &containerpb.MaintenanceWindow{
						MaintenanceExclusions: map[string]*containerpb.TimeWindow{
							tc.name: {
								StartTime: timestamppb.New(nowUTC().Add(-48 * time.Hour)),
								EndTime:   timestamppb.New(nowUTC().Add(-time.Hour)),
								Options: &containerpb.TimeWindow_MaintenanceExclusionOptions{
									MaintenanceExclusionOptions: &containerpb.MaintenanceExclusionOptions{
										Scope:           containerpb.MaintenanceExclusionOptions_NO_MINOR_OR_NODE_UPGRADES,
										EndTimeBehavior: containerpb.MaintenanceExclusionOptions_UNTIL_END_OF_SUPPORT,
									},
								},
							},
						},
					},
				}
				f.cluster = cl
				c := bootstrapConfig(t)
				logs := captureLogs(t)

				if err := createClusterIdempotent(context.Background(), &c); err != nil {
					t.Fatal(err)
				}
				out := logs.String()
				for _, want := range []string{
					"--add-maintenance-exclusion-name=" + noNodeUpgradesExclusionName,
					"note=",
					tc.name,
					"upgrade the minor version first",
				} {
					if !strings.Contains(out, want) {
						t.Errorf("expired EoS remedy missing %q:\n%s", want, out)
					}
				}
				if strings.Contains(out, "(note:") {
					t.Errorf("expired EoS note should be a separate log attribute, not appended inside remedy:\n%s", out)
				}
				hasRemove := strings.Contains(out, "--remove-maintenance-exclusion="+noNodeUpgradesExclusionName)
				if hasRemove != tc.wantRemove {
					t.Errorf("expired EoS remedy hasRemove = %v, want %v:\n%s", hasRemove, tc.wantRemove, out)
				}
			})
		}
	})

	t.Run("active UNTIL_END_OF_SUPPORT exclusion expiring soon warns with exclusion_ends", func(t *testing.T) {
		soonEnd := nowUTC().Add(24 * time.Hour).Truncate(time.Second)
		for _, tc := range []struct {
			name     string
			end      time.Time
			allow    bool
			wantWarn bool
		}{
			{"expiring tomorrow warns", soonEnd, false, true},
			{"expiring tomorrow silenced by flag", soonEnd, true, false},
			{"expiring in 60 days does not warn", nowUTC().Add(60 * 24 * time.Hour), false, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := newFakeGCP(t)
				cl := syncedCluster()
				cl.ReleaseChannel = &containerpb.ReleaseChannel{Channel: containerpb.ReleaseChannel_RAPID}
				cl.MaintenancePolicy.Window.MaintenanceExclusions[noNodeUpgradesExclusionName].EndTime = timestamppb.New(tc.end)
				f.cluster = cl
				c := bootstrapConfig(t)
				c.AllowNodeAutoUpgrade = tc.allow
				logs := captureLogs(t)

				if err := createClusterIdempotent(context.Background(), &c); err != nil {
					t.Fatal(err)
				}
				out := logs.String()
				hasWarn := strings.Contains(out, "end-of-support maintenance exclusion expires soon")
				if hasWarn != tc.wantWarn {
					t.Errorf("expiring EoS warning = %v, want %v:\n%s", hasWarn, tc.wantWarn, out)
				}
				if tc.wantWarn && !strings.Contains(out, "exclusion_ends="+soonEnd.UTC().Format(time.RFC3339)) {
					t.Errorf("expiring EoS warning missing exclusion_ends:\n%s", out)
				}
				if tc.wantWarn && strings.Contains(out, "refresh") {
					t.Errorf("expiring EoS warning should not suggest refreshing an UNTIL_END_OF_SUPPORT exclusion:\n%s", out)
				}
			})
		}
	})

	t.Run("temporary exclusion starting within clock skew still reports temporary_exclusion_ends", func(t *testing.T) {
		f := newFakeGCP(t)
		cl := syncedCluster()
		cl.ReleaseChannel = &containerpb.ReleaseChannel{Channel: containerpb.ReleaseChannel_RAPID}
		freezeEnd := nowUTC().Add(7 * 24 * time.Hour).Truncate(time.Second)
		cl.MaintenancePolicy = &containerpb.MaintenancePolicy{
			Window: &containerpb.MaintenanceWindow{
				MaintenanceExclusions: map[string]*containerpb.TimeWindow{
					"recent-freeze": {
						StartTime: timestamppb.New(nowUTC().Add(2 * time.Minute)),
						EndTime:   timestamppb.New(freezeEnd),
						Options: &containerpb.TimeWindow_MaintenanceExclusionOptions{
							MaintenanceExclusionOptions: &containerpb.MaintenanceExclusionOptions{
								Scope: containerpb.MaintenanceExclusionOptions_NO_UPGRADES,
							},
						},
					},
				},
			},
		}
		f.cluster = cl
		c := bootstrapConfig(t)
		logs := captureLogs(t)

		if err := createClusterIdempotent(context.Background(), &c); err != nil {
			t.Fatal(err)
		}
		out := logs.String()
		if !strings.Contains(out, "temporary_exclusion_ends="+freezeEnd.UTC().Format(time.RFC3339)) {
			t.Errorf("expected temporary_exclusion_ends within clock skew:\n%s", out)
		}
	})

	t.Run("existing no-channel cluster with auto-upgrade disabled on all pools stays quiet", func(t *testing.T) {
		f := newFakeGCP(t)
		cl := syncedCluster()
		cl.ReleaseChannel = nil
		cl.MaintenancePolicy = nil
		for _, pool := range cl.NodePools {
			pool.Management = noAutoUpgradeManagement()
		}
		f.cluster = cl
		c := bootstrapConfig(t)
		logs := captureLogs(t)

		if err := createClusterIdempotent(context.Background(), &c); err != nil {
			t.Fatal(err)
		}
		if calls := f.calls(); len(calls) != 0 {
			t.Errorf("existing no-channel cluster got mutating calls %v, want none", calls)
		}
		if out := logs.String(); strings.Contains(out, autoUpgradeWarning) {
			t.Errorf("no-channel cluster with auto-upgrade disabled warned unexpectedly:\n%s", out)
		}
	})

	t.Run("regional no-channel cluster disables auto-upgrade on system pools created via CreateNodePool", func(t *testing.T) {
		f := newFakeGCP(t)
		f.zones = []string{"us-west1-c", "us-west1-a", "us-west1-b"}
		c := bootstrapConfig(t)
		c.ClusterLocation = "us-west1"
		c.ReleaseChannel = "none"
		c.SeparateSystemNodes = true
		c.SystemInfraMachineType = "e2-standard-4"
		c.PostgresMachineType = "e2-standard-4"

		if err := createClusterIdempotent(context.Background(), &c); err != nil {
			t.Fatal(err)
		}
		if len(f.nodePoolRequests) != 2 {
			t.Fatalf("got %d regional system CreateNodePool requests, want 2", len(f.nodePoolRequests))
		}
		for _, req := range f.nodePoolRequests {
			mgmt := req.GetNodePool().GetManagement()
			if mgmt == nil || mgmt.GetAutoUpgrade() || !mgmt.GetAutoRepair() {
				t.Errorf("regional system pool %q management = %+v, want {AutoUpgrade:false, AutoRepair:true}", req.GetNodePool().GetName(), mgmt)
			}
		}
	})
}
