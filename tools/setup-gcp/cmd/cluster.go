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
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	container "cloud.google.com/go/container/apiv1"
	"cloud.google.com/go/container/apiv1/containerpb"
	"github.com/spf13/cobra"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
	"k8s.io/apimachinery/pkg/util/wait"
)

// noNodeUpgradesExclusionName is the cluster maintenance exclusion added to
// release-channel clusters by default so GKE does not automatically upgrade
// worker nodes and crash awake actors (#174).
const noNodeUpgradesExclusionName = "substrate-no-node-upgrades"

// exclusionClockSkew is the clock-skew tolerance applied when checking whether
// an existing maintenance exclusion is already active, so re-running from a
// host whose clock lags behind the creating machine does not emit a false
// warning.
const exclusionClockSkew = 5 * time.Minute

// nowUTC returns the current UTC time; overridden in tests for determinism.
var nowUTC = func() time.Time { return time.Now().UTC() }

func clusterHasNoReleaseChannel(cluster *containerpb.Cluster) bool {
	return cluster.GetReleaseChannel() == nil || cluster.GetReleaseChannel().GetChannel() == containerpb.ReleaseChannel_UNSPECIFIED
}

func normalizedReleaseChannel(cfg *Config) string {
	return strings.ToLower(strings.TrimSpace(cfg.ReleaseChannel))
}

func disablesNodePoolAutoUpgrade(cfg *Config) bool {
	return !cfg.AllowNodeAutoUpgrade && normalizedReleaseChannel(cfg) == "none"
}

// noAutoUpgradeManagement disables automatic node upgrades on --release-channel=none
// pools while keeping AutoRepair: true to preserve GKE's create-time default
// (proto3 serializes an omitted bool as false whenever Management is non-nil).
func noAutoUpgradeManagement() *containerpb.NodeManagement {
	return &containerpb.NodeManagement{
		AutoUpgrade: false,
		AutoRepair:  true,
	}
}

var requiredBetaAPIs = []string{
	"certificates.k8s.io/v1beta1/podcertificaterequests",
	"certificates.k8s.io/v1beta1/clustertrustbundles",
}

var requiredNodeSysctls = map[string]string{
	"net.ipv4.neigh.default.gc_thresh1": "4096",
	"net.ipv4.neigh.default.gc_thresh2": "16384",
	"net.ipv4.neigh.default.gc_thresh3": "32768",
	"fs.inotify.max_user_instances":     "65536",
	"fs.inotify.max_user_watches":       "1048576",
}

// releaseChannels maps the --release-channel values to the API enum. "none" is
// spelled out rather than being the empty string, because the two mean
// different things to GKE: an unset ReleaseChannel leaves the cluster on GKE's
// default (Regular today), while an explicit UNSPECIFIED opts out of release
// channels altogether. Only a caller who asks for "none" gets the second.
var releaseChannels = map[string]containerpb.ReleaseChannel_Channel{
	"none":     containerpb.ReleaseChannel_UNSPECIFIED,
	"rapid":    containerpb.ReleaseChannel_RAPID,
	"regular":  containerpb.ReleaseChannel_REGULAR,
	"stable":   containerpb.ReleaseChannel_STABLE,
	"extended": containerpb.ReleaseChannel_EXTENDED,
}

// validateReleaseChannel normalizes ReleaseChannel and rejects what GKE would.
func validateReleaseChannel(cfg *Config) error {
	cfg.ReleaseChannel = strings.ToLower(strings.TrimSpace(cfg.ReleaseChannel))
	if cfg.ReleaseChannel == "" {
		return nil
	}
	if _, ok := releaseChannels[cfg.ReleaseChannel]; !ok {
		names := make([]string, 0, len(releaseChannels))
		for name := range releaseChannels {
			names = append(names, name)
		}
		slices.Sort(names)
		return fmt.Errorf("release channel %q is invalid: must be one of %s", cfg.ReleaseChannel, strings.Join(names, ", "))
	}
	// Caught here rather than left to GKE because this tool asks for the beta
	// PodCertificate APIs on every cluster it creates, and the extended
	// channel refuses them: "enabling Beta APIs is not supported in the
	// extended release channel". The create cannot succeed, so say so first.
	if cfg.ReleaseChannel == "extended" {
		return errors.New(`release channel "extended" cannot be used: it does not allow the Kubernetes beta APIs this tool enables on every cluster`)
	}
	return nil
}

func buildCreateClusterRequest(parent string, cfg *Config) *containerpb.CreateClusterRequest {
	var networkConfig *containerpb.NetworkConfig
	if cfg.EnableDataplaneV2 {
		networkConfig = &containerpb.NetworkConfig{
			DatapathProvider: containerpb.DatapathProvider_ADVANCED_DATAPATH,
		}
	}
	// Raise host ARP neighbor cache and inotify limits so high-density
	// nodes (>1,000 concurrent sandboxes/node across multi-actor worker
	// pods) do not hit COS defaults (gc_thresh3=1024, max_user_instances=128,
	// max_user_watches=8192).
	nodeConfig := &containerpb.NodeConfig{
		MachineType: cfg.MachineType,
		LinuxNodeConfig: &containerpb.LinuxNodeConfig{
			Sysctls: maps.Clone(requiredNodeSysctls),
		},
	}
	hardenNodeConfig(cfg, nodeConfig)
	if cfg.EnableNestedVirtualization {
		nodeConfig.AdvancedMachineFeatures = &containerpb.AdvancedMachineFeatures{
			EnableNestedVirtualization: proto.Bool(true),
		}
	}
	if cfg.BootDiskSizeGB > 0 {
		nodeConfig.DiskSizeGb = cfg.BootDiskSizeGB
	}
	nodeConfig.DiskType = effectiveBootDiskType(cfg)
	if cfg.BootDiskProvisionedIOPS > 0 || cfg.BootDiskProvisionedThroughputMBps > 0 {
		// Provisioned IOPS and throughput exist only in BootDisk. GKE rejects a
		// BootDisk whose type or size disagrees with the legacy DiskType and
		// DiskSizeGb fields, so both copies carry the same values.
		nodeConfig.BootDisk = &containerpb.BootDisk{
			DiskType:              nodeConfig.DiskType,
			SizeGb:                int64(nodeConfig.DiskSizeGb),
			ProvisionedIops:       cfg.BootDiskProvisionedIOPS,
			ProvisionedThroughput: cfg.BootDiskProvisionedThroughputMBps,
		}
	}
	workerPool := &containerpb.NodePool{
		Name:             "substrate-node-pool",
		InitialNodeCount: 2,
		Config:           nodeConfig,
	}
	// Block automatic node upgrades by default so GKE does not drain worker
	// nodes on its maintenance schedule and crash awake actors (#174).
	// Release-channel clusters cannot set management.autoUpgrade=false, so
	// they get a NO_MINOR_OR_NODE_UPGRADES / UNTIL_END_OF_SUPPORT maintenance
	// exclusion (which still allows control-plane patches). No-channel
	// clusters reject UNTIL_END_OF_SUPPORT, so they set autoUpgrade=false on
	// the worker pool directly.
	channel := normalizedReleaseChannel(cfg)
	var maintenancePolicy *containerpb.MaintenancePolicy
	if !cfg.AllowNodeAutoUpgrade {
		if disablesNodePoolAutoUpgrade(cfg) {
			workerPool.Management = noAutoUpgradeManagement()
		} else {
			maintenancePolicy = &containerpb.MaintenancePolicy{
				Window: &containerpb.MaintenanceWindow{
					MaintenanceExclusions: map[string]*containerpb.TimeWindow{
						noNodeUpgradesExclusionName: {
							StartTime: timestamppb.New(nowUTC().Truncate(time.Second)),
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
		}
	}
	pools := []*containerpb.NodePool{workerPool}
	// A regional cluster gets its system pools afterwards, in one zone (see
	// addRegionalSystemPools).
	if !regional(cfg) {
		pools = append(pools, systemNodePools(cfg)...)
	}
	req := &containerpb.CreateClusterRequest{
		Parent: parent,
		Cluster: &containerpb.Cluster{
			Name:                  cfg.ClusterName,
			InitialClusterVersion: cfg.ClusterVersion,
			NodePools:             pools,
			EnableK8SBetaApis: &containerpb.K8SBetaAPIConfig{
				EnabledApis: requiredBetaAPIs,
			},
			WorkloadIdentityConfig: &containerpb.WorkloadIdentityConfig{
				WorkloadPool: fmt.Sprintf("%s.svc.id.goog", cfg.ProjectID),
			},
			Network:                    cfg.Network,
			Subnetwork:                 cfg.Subnetwork,
			NetworkConfig:              networkConfig,
			ManagedOpentelemetryConfig: &containerpb.ManagedOpenTelemetryConfig{Scope: containerpb.ManagedOpenTelemetryConfig_COLLECTION_AND_INSTRUMENTATION_COMPONENTS.Enum()},
			// Reach the control plane only through its DNS endpoint, where IAM
			// (container.clusters.connect) authorizes every request before it
			// reaches the API server. IP endpoints are turned off entirely.
			ControlPlaneEndpointsConfig: &containerpb.ControlPlaneEndpointsConfig{
				DnsEndpointConfig: &containerpb.ControlPlaneEndpointsConfig_DNSEndpointConfig{
					AllowExternalTraffic: proto.Bool(true),
				},
				IpEndpointsConfig: &containerpb.ControlPlaneEndpointsConfig_IPEndpointsConfig{
					Enabled: proto.Bool(false),
				},
			},
			// Only new clusters; an existing cluster's add-on is left alone.
			AddonsConfig: &containerpb.AddonsConfig{
				GcpFilestoreCsiDriverConfig: &containerpb.GcpFilestoreCsiDriverConfig{
					Enabled: false,
				},
			},
			MaintenancePolicy: maintenancePolicy,
		},
	}
	// Only set when asked for. Leaving the field nil is not the same as
	// sending UNSPECIFIED: nil means "GKE decides", which lands the cluster on
	// the default channel, while UNSPECIFIED unenrolls it from channels
	// altogether. Callers who pass nothing keep the behavior they had before
	// this flag existed.
	if channel != "" {
		req.Cluster.ReleaseChannel = &containerpb.ReleaseChannel{
			Channel: releaseChannels[channel],
		}
	}
	return req
}

// nestedVirtualizationEnabled reports whether any node pool exposes /dev/kvm,
// which micro-VM workers need. Any pool, not every pool: a cluster that keeps
// its KVM nodes in a second pool added by hand is a normal arrangement.
func nestedVirtualizationEnabled(cluster *containerpb.Cluster) bool {
	for _, pool := range cluster.GetNodePools() {
		if pool.GetConfig().GetAdvancedMachineFeatures().GetEnableNestedVirtualization() {
			return true
		}
	}
	return false
}

// poolsAllowingAutoUpgrade returns the names of node pools on cluster that
// GKE can automatically upgrade, either now or once a temporary fixed-end
// exclusion expires. It returns nil only if an active UNTIL_END_OF_SUPPORT
// exclusion blocks node upgrades or if every node pool has
// management.autoUpgrade disabled.
func poolsAllowingAutoUpgrade(cluster *containerpb.Cluster) []string {
	now := nowUTC()
	for _, w := range cluster.GetMaintenancePolicy().GetWindow().GetMaintenanceExclusions() {
		opts := w.GetMaintenanceExclusionOptions()
		if opts.GetScope() != containerpb.MaintenanceExclusionOptions_NO_MINOR_OR_NODE_UPGRADES {
			continue
		}
		// Only UNTIL_END_OF_SUPPORT exclusions durably block node upgrades;
		// fixed-end freezes (such as a 30-day NO_UPGRADES window) lapse and
		// allow auto-upgrades to resume.
		if opts.GetEndTimeBehavior() != containerpb.MaintenanceExclusionOptions_UNTIL_END_OF_SUPPORT {
			continue
		}
		// A scheduled future exclusion does not prevent upgrades today,
		// allowing small clock skew between the creating and checking hosts.
		if start := w.GetStartTime(); start != nil && start.AsTime().After(now.Add(exclusionClockSkew)) {
			continue
		}
		// On real GKE clusters, GetCluster populates EndTime even for
		// UNTIL_END_OF_SUPPORT exclusions; once EndTime has passed, GKE
		// resumes forced upgrades.
		if end := w.GetEndTime(); end != nil && !end.AsTime().After(now) {
			continue
		}
		return nil
	}
	var offending []string
	for _, pool := range cluster.GetNodePools() {
		if pool.GetManagement() == nil || pool.GetManagement().GetAutoUpgrade() {
			offending = append(offending, pool.GetName())
		}
	}
	return offending
}

// expiredEndOfSupportExclusion returns the name of an expired
// NO_MINOR_OR_NODE_UPGRADES / UNTIL_END_OF_SUPPORT exclusion on cluster, if
// any. Once a minor version reaches end of support, adding another
// UNTIL_END_OF_SUPPORT exclusion cannot extend protection until the cluster is
// upgraded to a newer minor version.
func expiredEndOfSupportExclusion(cluster *containerpb.Cluster) (string, bool) {
	now := nowUTC()
	exclusions := cluster.GetMaintenancePolicy().GetWindow().GetMaintenanceExclusions()
	names := make([]string, 0, len(exclusions))
	for name := range exclusions {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		w := exclusions[name]
		opts := w.GetMaintenanceExclusionOptions()
		if opts.GetScope() != containerpb.MaintenanceExclusionOptions_NO_MINOR_OR_NODE_UPGRADES ||
			opts.GetEndTimeBehavior() != containerpb.MaintenanceExclusionOptions_UNTIL_END_OF_SUPPORT {
			continue
		}
		if end := w.GetEndTime(); end != nil && !end.AsTime().After(now) {
			return name, true
		}
	}
	return "", false
}

// endOfSupportWarningWindow is how far in advance setup-gcp warns when an
// active UNTIL_END_OF_SUPPORT exclusion's GKE-populated EndTime is approaching.
const endOfSupportWarningWindow = 30 * 24 * time.Hour

// expiringEndOfSupportExclusion returns the soonest active
// NO_MINOR_OR_NODE_UPGRADES / UNTIL_END_OF_SUPPORT exclusion whose
// GKE-populated EndTime falls within endOfSupportWarningWindow.
func expiringEndOfSupportExclusion(cluster *containerpb.Cluster) (string, time.Time, bool) {
	now := nowUTC()
	cutoff := now.Add(endOfSupportWarningWindow)
	exclusions := cluster.GetMaintenancePolicy().GetWindow().GetMaintenanceExclusions()
	names := make([]string, 0, len(exclusions))
	for name := range exclusions {
		names = append(names, name)
	}
	slices.Sort(names)
	var bestName string
	var bestEnd time.Time
	for _, name := range names {
		w := exclusions[name]
		opts := w.GetMaintenanceExclusionOptions()
		if opts.GetScope() != containerpb.MaintenanceExclusionOptions_NO_MINOR_OR_NODE_UPGRADES ||
			opts.GetEndTimeBehavior() != containerpb.MaintenanceExclusionOptions_UNTIL_END_OF_SUPPORT {
			continue
		}
		if start := w.GetStartTime(); start != nil && start.AsTime().After(now.Add(exclusionClockSkew)) {
			continue
		}
		end := w.GetEndTime()
		if end == nil {
			continue
		}
		endTime := end.AsTime()
		if !endTime.After(now) || endTime.After(cutoff) {
			continue
		}
		if bestEnd.IsZero() || endTime.Before(bestEnd) {
			bestName = name
			bestEnd = endTime
		}
	}
	return bestName, bestEnd, !bestEnd.IsZero()
}

// temporaryNodeExclusionEnd returns the latest end time of any active
// fixed-end exclusion covering node upgrades, so the warning can mention when
// the temporary freeze lapses.
func temporaryNodeExclusionEnd(cluster *containerpb.Cluster) (time.Time, bool) {
	now := nowUTC()
	var latest time.Time
	for _, w := range cluster.GetMaintenancePolicy().GetWindow().GetMaintenanceExclusions() {
		opts := w.GetMaintenanceExclusionOptions()
		scope := opts.GetScope()
		if scope != containerpb.MaintenanceExclusionOptions_NO_MINOR_OR_NODE_UPGRADES &&
			scope != containerpb.MaintenanceExclusionOptions_NO_UPGRADES {
			continue
		}
		if opts.GetEndTimeBehavior() == containerpb.MaintenanceExclusionOptions_UNTIL_END_OF_SUPPORT {
			continue
		}
		if start := w.GetStartTime(); start != nil && start.AsTime().After(now.Add(exclusionClockSkew)) {
			continue
		}
		if end := w.GetEndTime(); end != nil && end.AsTime().After(now) && end.AsTime().After(latest) {
			latest = end.AsTime()
		}
	}
	return latest, !latest.IsZero()
}

// nodeSysctlsConfigured reports whether any node pool carries all
// requiredNodeSysctls keys in its LinuxNodeConfig.
func nodeSysctlsConfigured(cluster *containerpb.Cluster) bool {
	for _, pool := range cluster.GetNodePools() {
		sysctls := pool.GetConfig().GetLinuxNodeConfig().GetSysctls()
		if len(sysctls) == 0 {
			continue
		}
		allPresent := true
		for k := range requiredNodeSysctls {
			if _, ok := sysctls[k]; !ok {
				allPresent = false
				break
			}
		}
		if allPresent {
			return true
		}
	}
	return false
}

// minSupportedMinor is the oldest Kubernetes 1.x minor Agent Substrate is
// supported on, for the control plane and for every node pool. Node pools are
// checked because GKE lets them trail the control plane, and a kubelet below
// 1.37 serves pod certificate projection only behind the beta gate: pods with
// a pod certificate volume on such a node fail with "MountVolume.SetUp failed:
// unimplemented".
const minSupportedMinor = 37

// validateClusterVersion rejects a requested version below minSupportedMinor
// and fills in 1.<minSupportedMinor> when none was requested: left empty, GKE
// would use the channel's default version, which can be below the floor
// (Regular's is). An unparseable value is left for GKE to judge.
func validateClusterVersion(cfg *Config) error {
	if cfg.ClusterVersion == "" {
		cfg.ClusterVersion = fmt.Sprintf("1.%d", minSupportedMinor)
		slog.Info("No cluster version given; using the oldest release Agent Substrate supports", slog.String("version", cfg.ClusterVersion))
		return nil
	}
	if minor, ok := kubernetesMinor(cfg.ClusterVersion); ok && minor < minSupportedMinor {
		return fmt.Errorf("cluster version %q is below 1.%d, the oldest release Agent Substrate supports", cfg.ClusterVersion, minSupportedMinor)
	}
	return nil
}

// checkExistingClusterVersions returns an error if an existing cluster's
// control plane or any of its node pools runs below minSupportedMinor. It runs
// before any update, so a rejected cluster is left untouched. A version that
// cannot be parsed is not reported.
func checkExistingClusterVersions(cfg *Config, cluster *containerpb.Cluster) error {
	if minor, ok := kubernetesMinor(cluster.GetCurrentMasterVersion()); ok && minor < minSupportedMinor {
		return fmt.Errorf("cluster %s control plane runs %s, below 1.%d, the oldest release Agent Substrate supports; upgrade the control plane, then every node pool below 1.%d: gcloud container clusters upgrade %s --master --cluster-version=1.%d --project=%s --location=%s",
			cfg.ClusterName, cluster.GetCurrentMasterVersion(), minSupportedMinor, minSupportedMinor,
			cfg.ClusterName, minSupportedMinor, cfg.ProjectID, cfg.ClusterLocation)
	}
	var old []string
	for _, pool := range cluster.GetNodePools() {
		if minor, ok := kubernetesMinor(pool.GetVersion()); ok && minor < minSupportedMinor {
			old = append(old, fmt.Sprintf("%s (%s)", pool.GetName(), pool.GetVersion()))
			slog.Error("Node pool is below the oldest release Agent Substrate supports; upgrade it to the control plane's version",
				slog.String("node_pool", pool.GetName()),
				slog.String("version", pool.GetVersion()),
				slog.String("upgrade", fmt.Sprintf("gcloud container clusters upgrade %s --node-pool=%s --project=%s --location=%s",
					cfg.ClusterName, pool.GetName(), cfg.ProjectID, cfg.ClusterLocation)))
		}
	}
	if len(old) > 0 {
		return fmt.Errorf("cluster %s has node pools below 1.%d, the oldest release Agent Substrate supports: %s",
			cfg.ClusterName, minSupportedMinor, strings.Join(old, ", "))
	}
	return nil
}

// kubernetesMinor extracts the minor from a GKE version such as
// "1.37.1-gke.1000000". It only understands Kubernetes 1.x.
func kubernetesMinor(version string) (int, bool) {
	major, rest, ok := strings.Cut(version, ".")
	if !ok || major != "1" {
		return 0, false
	}
	minor, _, _ := strings.Cut(rest, ".")
	n, err := strconv.Atoi(minor)
	if err != nil {
		return 0, false
	}
	return n, true
}

func createClusterInternal(ctx context.Context, cfg *Config, client *container.ClusterManagerClient, parent, clusterName string) error {
	slog.Info("Cluster does not exist. Creating...", slog.String("cluster", cfg.ClusterName))
	req := buildCreateClusterRequest(parent, cfg)
	op, err := client.CreateCluster(ctx, req)
	if err != nil {
		return fmt.Errorf("create cluster: %w", err)
	}
	if err := waitContainerOperation(ctx, client, op.Name, cfg); err != nil {
		return err
	}
	if regional(cfg) {
		return addRegionalSystemPools(ctx, cfg, client, clusterName)
	}
	return nil
}

func createClusterIdempotent(ctx context.Context, cfg *Config) error {
	if err := validateClusterName(cfg); err != nil {
		return err
	}
	if err := validateClusterLocation(cfg); err != nil {
		return err
	}
	if err := validateBootDisk(cfg); err != nil {
		return err
	}
	if err := validateReleaseChannel(cfg); err != nil {
		return err
	}
	client, err := container.NewClusterManagerClient(ctx, clientOptions...)
	if err != nil {
		return err
	}
	defer client.Close()

	parent := fmt.Sprintf("projects/%s/locations/%s", cfg.ProjectID, cfg.ClusterLocation)
	clusterName := fmt.Sprintf("projects/%s/locations/%s/clusters/%s", cfg.ProjectID, cfg.ClusterLocation, cfg.ClusterName)

	slog.Info("Checking if cluster exists", slog.String("cluster", cfg.ClusterName), slog.String("location", cfg.ClusterLocation))
	cluster, err := client.GetCluster(ctx, &containerpb.GetClusterRequest{Name: clusterName})
	if err != nil {
		if status.Code(err) != codes.NotFound {
			return fmt.Errorf("getting cluster: %w", err)
		}

		// Only on the creation path: the version is ignored for an existing
		// cluster, which checkExistingClusterVersions covers instead.
		if err := validateClusterVersion(cfg); err != nil {
			return err
		}
		return createClusterInternal(ctx, cfg, client, parent, clusterName)
	}

	slog.Info("Cluster exists. Checking attributes...", slog.String("cluster", cfg.ClusterName))
	if err := checkExistingClusterVersions(cfg, cluster); err != nil {
		return err
	}

	// Network, subnetwork, and Dataplane V2 are fixed at cluster creation.
	// Changing them means deleting the cluster and everything running on it,
	// so an existing cluster is never recreated over a difference: the drift
	// is reported and the cluster is used as it is. The installer passes
	// NETWORK=default and SUBNETWORK=default for any cluster the user picks,
	// so a difference here is normal for a cluster on a custom VPC.
	expectedNetwork := fmt.Sprintf("projects/%s/global/networks/%s", cfg.ProjectID, cfg.Network)
	if cluster.NetworkConfig != nil && cluster.NetworkConfig.Network != "" && !strings.HasSuffix(cluster.NetworkConfig.Network, expectedNetwork) {
		slog.Warn("Cluster is on a different network than configured; keeping the existing cluster",
			slog.String("current", cluster.NetworkConfig.Network), slog.String("configured", expectedNetwork))
	}

	expectedSubnetwork := fmt.Sprintf("projects/%s/regions/%s/subnetworks/%s", cfg.ProjectID, cfg.Region, cfg.Subnetwork)
	if cluster.NetworkConfig != nil && cluster.NetworkConfig.Subnetwork != "" && !strings.HasSuffix(cluster.NetworkConfig.Subnetwork, expectedSubnetwork) {
		slog.Warn("Cluster is on a different subnetwork than configured; keeping the existing cluster",
			slog.String("current", cluster.NetworkConfig.Subnetwork), slog.String("configured", expectedSubnetwork))
	}

	currentIsV2 := cluster.NetworkConfig != nil && cluster.NetworkConfig.DatapathProvider == containerpb.DatapathProvider_ADVANCED_DATAPATH
	if currentIsV2 != cfg.EnableDataplaneV2 {
		slog.Warn("Cluster Dataplane V2 setting differs from the configured one; keeping the existing cluster",
			slog.Bool("current", currentIsV2), slog.Bool("configured", cfg.EnableDataplaneV2),
			slog.String("remedy", "Dataplane V2 can only be set at creation; recreate the cluster yourself if you need it"))
	}

	expectedWorkloadPool := fmt.Sprintf("%s.svc.id.goog", cfg.ProjectID)
	currentWorkloadPool := ""
	if cluster.WorkloadIdentityConfig != nil {
		currentWorkloadPool = cluster.WorkloadIdentityConfig.WorkloadPool
	}
	if currentWorkloadPool != expectedWorkloadPool {
		slog.Info("Mismatch in workload pool", slog.String("current", currentWorkloadPool), slog.String("expected", expectedWorkloadPool))
		slog.Info("Updating cluster WorkloadIdentityConfig...")
		op, err := client.UpdateCluster(ctx, &containerpb.UpdateClusterRequest{
			Name: clusterName,
			Update: &containerpb.ClusterUpdate{
				DesiredWorkloadIdentityConfig: &containerpb.WorkloadIdentityConfig{
					WorkloadPool: expectedWorkloadPool,
				},
			},
		})
		if err != nil {
			return fmt.Errorf("update cluster workload identity: %w", err)
		}
		if err := waitContainerOperation(ctx, client, op.Name, cfg); err != nil {
			return err
		}
	} else {
		slog.Info("Cluster WorkloadIdentityConfig match perfectly.", slog.String("cluster", cfg.ClusterName))
	}

	if cluster.EnableK8SBetaApis == nil ||
		len(cluster.EnableK8SBetaApis.EnabledApis) == 0 ||
		!containsAll(cluster.EnableK8SBetaApis.EnabledApis, requiredBetaAPIs) {

		clusterEnabledAPIs := []string{}
		if cluster.EnableK8SBetaApis != nil && len(cluster.EnableK8SBetaApis.EnabledApis) > 0 {
			clusterEnabledAPIs = cluster.EnableK8SBetaApis.EnabledApis
		}
		slog.Info("Mismatch in EnableK8SBetaApis", slog.String("current", strings.Join(clusterEnabledAPIs, ",")), slog.String("expected", strings.Join(requiredBetaAPIs, ",")))

		var combinedAPIs []string
		for _, api := range append(requiredBetaAPIs, clusterEnabledAPIs...) {
			if !slices.Contains(combinedAPIs, api) {
				combinedAPIs = append(combinedAPIs, api)
			}
		}

		op, err := client.UpdateCluster(ctx, &containerpb.UpdateClusterRequest{
			Name: clusterName,
			Update: &containerpb.ClusterUpdate{
				DesiredK8SBetaApis: &containerpb.K8SBetaAPIConfig{
					EnabledApis: combinedAPIs,
				},
			},
		})
		if err != nil {
			return fmt.Errorf("update cluster beta apis: %w", err)
		}
		if err := waitContainerOperation(ctx, client, op.Name, cfg); err != nil {
			return err
		}
	} else {
		slog.Info("Cluster EnableK8SBetaApis match perfectly.", slog.String("cluster", cfg.ClusterName))
	}

	desiredOTelScope := containerpb.ManagedOpenTelemetryConfig_COLLECTION_AND_INSTRUMENTATION_COMPONENTS
	if cluster.GetManagedOpentelemetryConfig().GetScope() != desiredOTelScope {
		slog.Info("Mismatch in Managed OpenTelemetry config",
			slog.String("current", cluster.GetManagedOpentelemetryConfig().GetScope().String()),
			slog.String("expected", desiredOTelScope.String()))
		slog.Info("Updating cluster ManagedOpentelemetryConfig...")
		op, err := client.UpdateCluster(ctx, &containerpb.UpdateClusterRequest{
			Name: clusterName,
			Update: &containerpb.ClusterUpdate{
				DesiredManagedOpentelemetryConfig: &containerpb.ManagedOpenTelemetryConfig{Scope: desiredOTelScope.Enum()},
			},
		})
		if err != nil {
			return fmt.Errorf("update cluster managed opentelemetry: %w", err)
		}
		if err := waitContainerOperation(ctx, client, op.Name, cfg); err != nil {
			return err
		}
	} else {
		slog.Info("Cluster ManagedOpentelemetryConfig match perfectly.", slog.String("cluster", cfg.ClusterName))
	}

	// Nested virtualization is fixed at node creation, so an existing cluster
	// cannot be updated into it: the pool has to be recreated. Report the drift
	// rather than let the flag look applied when it was not.
	if cfg.EnableNestedVirtualization && !nestedVirtualizationEnabled(cluster) {
		slog.Warn("Cluster has no node pool with nested virtualization; --enable-nested-virtualization only applies to a cluster this tool creates",
			slog.String("cluster", cfg.ClusterName),
			slog.String("remedy", "recreate the cluster, or add a node pool with nested virtualization"))
	}

	// A pool's service account is also fixed at creation. Bootstrap still
	// creates the node service account and its grant for an existing cluster,
	// but its pools keep running as whatever they ran as before.
	if pools := poolsNotOnNodeServiceAccount(cluster, cfg); len(pools) > 0 {
		slog.Warn("Node pools don't run as the node service account; it only applies to node pools this tool creates",
			slog.String("cluster", cfg.ClusterName),
			slog.String("node_pools", strings.Join(pools, ",")),
			slog.String("node_service_account", nodeGSAEmail(cfg)),
			slog.String("remedy", "add a node pool with --service-account="+nodeGSAEmail(cfg)+" --shielded-secure-boot --shielded-integrity-monitoring, move workloads to it, and delete the old pool"))
	}

	if offending := poolsAllowingAutoUpgrade(cluster); !cfg.AllowNodeAutoUpgrade && len(offending) > 0 {
		var remedy string
		var eosNote string
		if clusterHasNoReleaseChannel(cluster) {
			cmds := make([]string, 0, len(offending))
			for _, pool := range offending {
				cmds = append(cmds, fmt.Sprintf(
					"gcloud container node-pools update %s --cluster=%s --location=%s --project=%s --no-enable-autoupgrade",
					pool, cfg.ClusterName, cfg.ClusterLocation, cfg.ProjectID,
				))
			}
			remedy = strings.Join(cmds, " && ")
		} else {
			addCmd := fmt.Sprintf(
				"gcloud container clusters update %s --location=%s --project=%s --add-maintenance-exclusion-name=%s --add-maintenance-exclusion-scope=no_minor_or_node_upgrades --add-maintenance-exclusion-until-end-of-support",
				cfg.ClusterName, cfg.ClusterLocation, cfg.ProjectID, noNodeUpgradesExclusionName,
			)
			existing := cluster.GetMaintenancePolicy().GetWindow().GetMaintenanceExclusions()[noNodeUpgradesExclusionName]
			if existing != nil {
				remedy = fmt.Sprintf(
					"gcloud container clusters update %s --location=%s --project=%s --remove-maintenance-exclusion=%s && %s",
					cfg.ClusterName, cfg.ClusterLocation, cfg.ProjectID, noNodeUpgradesExclusionName, addCmd,
				)
			} else {
				remedy = addCmd
			}
			if expiredName, expired := expiredEndOfSupportExclusion(cluster); expired {
				eosNote = fmt.Sprintf(
					"exclusion %s expired; if the cluster's current minor version has reached end of support, upgrade the minor version first",
					expiredName,
				)
			}
		}
		attrs := []any{
			slog.String("cluster", cfg.ClusterName),
			slog.String("node_pools", strings.Join(offending, ",")),
			slog.String("remedy", remedy),
		}
		if eosNote != "" {
			attrs = append(attrs, slog.String("note", eosNote))
		}
		if end, ok := temporaryNodeExclusionEnd(cluster); ok {
			attrs = append(attrs, slog.String("temporary_exclusion_ends", end.UTC().Format(time.RFC3339)))
		}
		slog.Warn("Existing cluster allows automatic node upgrades, which can drain worker nodes and crash awake actors; keeping existing maintenance settings (pass --allow-node-auto-upgrade to silence)", attrs...)
	} else if !cfg.AllowNodeAutoUpgrade {
		if name, end, ok := expiringEndOfSupportExclusion(cluster); ok {
			slog.Warn("Existing cluster's end-of-support maintenance exclusion expires soon; once the minor version reaches end of support, GKE will automatically upgrade nodes unless the cluster is upgraded to a newer minor version (pass --allow-node-auto-upgrade to silence)",
				slog.String("cluster", cfg.ClusterName),
				slog.String("exclusion", name),
				slog.String("exclusion_ends", end.UTC().Format(time.RFC3339)),
				slog.String("remedy", fmt.Sprintf("upgrade cluster %s to a newer supported minor version (exclusion %s extends automatically after a minor upgrade)", cfg.ClusterName, name)),
			)
		}
	}

	warnMissingSystemPools(cfg, cluster)

	if !nodeSysctlsConfigured(cluster) {
		slog.Warn("Cluster has no node pool with high-density node sysctls; create cluster only sets them on a cluster it creates",
			slog.String("cluster", cfg.ClusterName),
			slog.String("remedy", "run gcloud container node-pools update --system-config-from-file (see tools/setup-gcp/README.md; this warning is expected to remain if using the in-place DaemonSet)"))
	}

	// The boot disk is likewise set when GKE creates the nodes, and this tool
	// never changes an existing pool's boot disk.
	if bootDiskRequested(cfg) && !bootDiskMatches(cluster, cfg) {
		slog.Warn("Cluster has no node pool with the requested boot disk; --boot-disk-* flags only apply to a cluster this tool creates",
			slog.String("cluster", cfg.ClusterName),
			slog.Int("want_size_gb", int(cfg.BootDiskSizeGB)),
			slog.String("want_type", effectiveBootDiskType(cfg)),
			slog.Int64("want_provisioned_iops", cfg.BootDiskProvisionedIOPS),
			slog.Int64("want_provisioned_throughput_mibps", cfg.BootDiskProvisionedThroughputMBps),
			slog.String("remedy", "recreate the cluster, or change the pool's boot disk with gcloud container node-pools update, which moves the pool's nodes onto the new boot disk"))
	}

	return nil
}

func waitContainerOperation(ctx context.Context, client *container.ClusterManagerClient, opName string, cfg *Config) error {
	slog.Info("Waiting for operation to complete...", slog.String("operation", opName))

	fullName := opName
	if !strings.HasPrefix(opName, "projects/") {
		fullName = fmt.Sprintf("projects/%s/locations/%s/operations/%s", cfg.ProjectID, cfg.ClusterLocation, opName)
	}

	err := wait.PollUntilContextTimeout(ctx, 10*time.Second, 30*time.Minute, true, func(pollCtx context.Context) (bool, error) {
		op, err := client.GetOperation(pollCtx, &containerpb.GetOperationRequest{
			Name: fullName,
		})
		if err != nil {
			return false, fmt.Errorf("failed to get operation status: %w", err)
		}
		if op.Status == containerpb.Operation_DONE {
			if op.Error != nil {
				return true, fmt.Errorf("operation failed: %v", op.Error)
			}
			slog.Info("Operation completed successfully.", slog.String("operation", opName))
			return true, nil
		}
		if op.Status == containerpb.Operation_ABORTING {
			return true, fmt.Errorf("operation %s is aborting", opName)
		}
		return false, nil
	})

	if err != nil {
		return fmt.Errorf("wait for operation %s: %w", opName, err)
	}

	return nil
}

func containsAll(clusterAPIs []string, requiredAPIs []string) bool {
	for _, s := range requiredAPIs {
		if !slices.Contains(clusterAPIs, s) {
			return false
		}
	}
	return true
}

// hyperdiskBalanced is the only boot disk type that accepts provisioned IOPS
// and throughput.
const hyperdiskBalanced = "hyperdisk-balanced"

// effectiveBootDiskType is the boot disk type to request: --boot-disk-type
// when set; hyperdisk-balanced when only provisioned IOPS/throughput are set,
// since GKE would otherwise pick the machine's default type (pd-balanced on
// most shapes), which rejects them; and empty to let GKE choose.
func effectiveBootDiskType(cfg *Config) string {
	if cfg.BootDiskType != "" {
		return cfg.BootDiskType
	}
	if cfg.BootDiskProvisionedIOPS > 0 || cfg.BootDiskProvisionedThroughputMBps > 0 {
		return hyperdiskBalanced
	}
	return ""
}

// bootDiskRequested reports whether any --boot-disk-* setting is set.
func bootDiskRequested(cfg *Config) bool {
	return cfg.BootDiskSizeGB > 0 || cfg.BootDiskType != "" ||
		cfg.BootDiskProvisionedIOPS > 0 || cfg.BootDiskProvisionedThroughputMBps > 0
}

// bootDiskMatches reports whether any node pool's boot disk already has every
// boot disk setting cfg asks for. Settings cfg leaves unset are not compared,
// except that provisioned IOPS/throughput imply hyperdisk-balanced.
func bootDiskMatches(cluster *containerpb.Cluster, cfg *Config) bool {
	diskType := effectiveBootDiskType(cfg)
	for _, np := range cluster.GetNodePools() {
		nc := np.GetConfig()
		if cfg.BootDiskSizeGB > 0 && nc.GetDiskSizeGb() != cfg.BootDiskSizeGB {
			continue
		}
		if diskType != "" && nc.GetDiskType() != diskType {
			continue
		}
		if cfg.BootDiskProvisionedIOPS > 0 && nc.GetBootDisk().GetProvisionedIops() != cfg.BootDiskProvisionedIOPS {
			continue
		}
		if cfg.BootDiskProvisionedThroughputMBps > 0 && nc.GetBootDisk().GetProvisionedThroughput() != cfg.BootDiskProvisionedThroughputMBps {
			continue
		}
		return true
	}
	return false
}

// validateBootDisk ensures boot disk size, IOPS, and throughput parameters are valid.
func validateBootDisk(cfg *Config) error {
	if cfg.BootDiskSizeGB < 0 {
		return fmt.Errorf("boot disk size %d is invalid: must be greater than or equal to 0", cfg.BootDiskSizeGB)
	}
	if cfg.BootDiskProvisionedIOPS < 0 {
		return fmt.Errorf("boot disk provisioned IOPS %d is invalid: must be greater than or equal to 0", cfg.BootDiskProvisionedIOPS)
	}
	if cfg.BootDiskProvisionedThroughputMBps < 0 {
		return fmt.Errorf("boot disk provisioned throughput %d is invalid: must be greater than or equal to 0", cfg.BootDiskProvisionedThroughputMBps)
	}
	if cfg.BootDiskProvisionedIOPS > 0 || cfg.BootDiskProvisionedThroughputMBps > 0 {
		if cfg.BootDiskType != "" && cfg.BootDiskType != hyperdiskBalanced {
			return fmt.Errorf("boot disk provisioned IOPS/throughput requires --boot-disk-type=%s, got %q", hyperdiskBalanced, cfg.BootDiskType)
		}
		// GKE rejects a hyperdisk-balanced boot disk that sets only one of
		// them; fail before creating the cluster.
		if cfg.BootDiskProvisionedIOPS == 0 || cfg.BootDiskProvisionedThroughputMBps == 0 {
			return errors.New("--boot-disk-provisioned-iops and --boot-disk-provisioned-throughput must be set together")
		}
	}
	return nil
}

// clusterNameRE is GKE's rule for a cluster name, as its rejection quotes
// it: a lowercase letter, then lowercase letters, digits and hyphens, not
// ending with a hyphen, and at most maxClusterNameLength characters. The
// installer's internal/gcp has the same pair, so its form and this tool
// agree; a change to one is a change to both.
var clusterNameRE = regexp.MustCompile(`^[a-z]([-a-z0-9]*[a-z0-9])?$`)

const maxClusterNameLength = 40

// validateClusterName rejects a cluster name GKE would, before the create
// is sent: GKE's own rejection arrives after the API round trip and names
// the regex, not the character. Each message names the one rule broken.
func validateClusterName(cfg *Config) error {
	cfg.ClusterName = strings.TrimSpace(cfg.ClusterName)
	name := cfg.ClusterName
	switch {
	case name == "":
		return errors.New("a cluster name is required")
	case len(name) > maxClusterNameLength:
		return fmt.Errorf("cluster name %q is %d characters; GKE allows at most %d", name, len(name), maxClusterNameLength)
	case clusterNameRE.MatchString(name):
		return nil
	case name[0] < 'a' || name[0] > 'z':
		return fmt.Errorf("cluster name %q must start with a lowercase letter", name)
	case strings.HasSuffix(name, "-"):
		return fmt.Errorf("cluster name %q must not end with a hyphen", name)
	}
	for _, r := range name {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-') {
			return fmt.Errorf("cluster name %q contains %q: only lowercase letters, digits and hyphens are allowed", name, r)
		}
	}
	return fmt.Errorf("cluster name %q is not a valid GKE cluster name", name)
}

// validateClusterLocation ensures ClusterLocation is set and compatible with Region.
func validateClusterLocation(cfg *Config) error {
	cfg.Region = strings.TrimSpace(cfg.Region)
	if cfg.Region == "" {
		return errors.New("--region is required")
	}

	cfg.ClusterLocation = strings.TrimSpace(cfg.ClusterLocation)
	if cfg.ClusterLocation == "" {
		return errors.New("--cluster-location is required")
	}

	if cfg.ClusterLocation != cfg.Region && !strings.HasPrefix(cfg.ClusterLocation, cfg.Region+"-") {
		return fmt.Errorf("cluster location %q is not compatible with region %q: cluster location must be the region itself (for regional clusters) or a zone within that region (e.g. %s-c)", cfg.ClusterLocation, cfg.Region, cfg.Region)
	}

	return nil
}

var clusterCmd = &cobra.Command{
	Use:   "cluster",
	Short: "Create GKE cluster",
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx := cmd.Context()
		warnDeprecatedMachineTypeEnv(cmd)
		if err := resolveProjectID(ctx, &cfg); err != nil {
			return err
		}
		// A new cluster's nodes run as this account, so it has to exist
		// first. `create iam` grants it image pull access.
		if err := ensureNodeServiceAccount(ctx, &cfg); err != nil {
			return err
		}
		return createClusterIdempotent(ctx, &cfg)
	},
}

func addNodeAutoUpgradeFlag(cmd *cobra.Command) {
	cmd.Flags().BoolVar(&cfg.AllowNodeAutoUpgrade, "allow-node-auto-upgrade", getEnv("ALLOW_NODE_AUTO_UPGRADE", false), "Allow GKE automatic node upgrades on a new cluster, silence existing-cluster auto-upgrade warnings, and omit --no-enable-autoupgrade from suggested system pool commands (by default, node auto-upgrades are blocked to prevent draining worker nodes and crashing awake actors) [env: ALLOW_NODE_AUTO_UPGRADE]")
}

func init() {
	createCmd.AddCommand(clusterCmd)
	clusterCmd.Flags().StringVar(&cfg.ClusterName, "name", getEnv("CLUSTER_NAME", "substrate-poc"), "Name of the GKE cluster [env: CLUSTER_NAME]")
	clusterCmd.Flags().StringVar(&cfg.ClusterLocation, "location", getEnv("CLUSTER_LOCATION", "us-west1-c"), "Zone or region for the cluster [env: CLUSTER_LOCATION]")
	clusterCmd.Flags().StringVar(&cfg.ClusterVersion, "version", getEnv("CLUSTER_VERSION", ""), "Kubernetes version [env: CLUSTER_VERSION]")
	clusterCmd.Flags().StringVar(&cfg.ReleaseChannel, "release-channel", getEnv("RELEASE_CHANNEL", ""), "Release channel for a new cluster: rapid, regular, stable, or none to unenroll; empty = GKE's default channel [env: RELEASE_CHANNEL]")
	addNodeAutoUpgradeFlag(clusterCmd)
	clusterCmd.Flags().StringVar(&cfg.Network, "network", getEnv("NETWORK", "default"), "VPC network name [env: NETWORK]")
	clusterCmd.Flags().StringVar(&cfg.Subnetwork, "subnetwork", getEnv("SUBNETWORK", "default"), "VPC subnetwork name [env: SUBNETWORK]")
	clusterCmd.Flags().StringVar(&cfg.MachineType, "machine-type", resolveMachineTypeDefault(), "Machine type for the node pool [env: NODE_MACHINE_TYPE]")
	addNodeGSANameFlag(clusterCmd)
	addSystemNodeFlags(clusterCmd)
	clusterCmd.Flags().BoolVar(&cfg.EnableDataplaneV2, "enable-dataplane-v2", getEnv("ENABLE_DATAPLANE_V2", true), "Enable Dataplane V2 [env: ENABLE_DATAPLANE_V2]")
	clusterCmd.Flags().BoolVar(&cfg.EnableNestedVirtualization, "enable-nested-virtualization", getEnv("ENABLE_NESTED_VIRTUALIZATION", true), "Create the node pool with nested virtualization, exposing /dev/kvm for micro-VM workers; needs a machine type that supports it. Turn off with --enable-nested-virtualization=false [env: ENABLE_NESTED_VIRTUALIZATION]")
	clusterCmd.Flags().Int32Var(&cfg.BootDiskSizeGB, "boot-disk-size", getEnv("BOOT_DISK_SIZE_GB", int32(0)), "Boot disk size in GB for the node pool; 0 = GKE default (100 GB) [env: BOOT_DISK_SIZE_GB]")
	clusterCmd.Flags().StringVar(&cfg.BootDiskType, "boot-disk-type", getEnv("BOOT_DISK_TYPE", ""), "Boot disk type for the node pool; empty = GKE default, or hyperdisk-balanced when provisioned IOPS/throughput are set [env: BOOT_DISK_TYPE]")
	clusterCmd.Flags().Int64Var(&cfg.BootDiskProvisionedIOPS, "boot-disk-provisioned-iops", getEnv("BOOT_DISK_PROVISIONED_IOPS", int64(0)), "Provisioned IOPS for the node pool boot disk (hyperdisk-balanced only; set together with --boot-disk-provisioned-throughput; 0 = GKE default) [env: BOOT_DISK_PROVISIONED_IOPS]")
	clusterCmd.Flags().Int64Var(&cfg.BootDiskProvisionedThroughputMBps, "boot-disk-provisioned-throughput", getEnv("BOOT_DISK_PROVISIONED_THROUGHPUT_MBPS", int64(0)), "Provisioned throughput in MiB/s for the node pool boot disk (hyperdisk-balanced only; set together with --boot-disk-provisioned-iops; 0 = GKE default) [env: BOOT_DISK_PROVISIONED_THROUGHPUT_MBPS]")
}
