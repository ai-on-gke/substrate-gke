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
	"errors"
	"fmt"
	"log/slog"
	"slices"

	"github.com/spf13/cobra"
)

var bootstrapCmd = &cobra.Command{
	Use:   "bootstrap",
	Short: "Fully bootstrap the GCP environment",
	Long:  `Enables APIs, creates the node service account and the cluster, the snapshot and asset buckets, and the snapshot transfer service account, grants IAM permissions, and creates dashboards. Use --create-repository to also create an image repository for source builds.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx := cmd.Context()
		warnDeprecatedMachineTypeEnv(cmd)
		warnRemovedAteletSnapshotAccessEnv()
		if err := resolveProjectID(ctx, &cfg); err != nil {
			return err
		}
		if cfg.CreateArtifactRepository {
			if err := validateRepositoryFlags(ctx, &cfg); err != nil {
				return err
			}
		}
		if cfg.BucketName == "" {
			return errors.New("--bucket-name is required")
		}
		if err := checkAssetBucketName(&cfg); err != nil {
			return err
		}

		slog.Info("Starting full bootstrap...")
		total := 9
		if cfg.CreateArtifactRepository {
			total++
		}
		step := 0
		logStep := func(message string) {
			step++
			slog.Info(fmt.Sprintf("Step %d/%d: %s", step, total, message))
		}

		logStep("Enabling required APIs...")
		if err := enableRequiredAPIs(ctx, &cfg); err != nil {
			return err
		}

		if cfg.CreateArtifactRepository {
			logStep("Creating Artifact Registry repository...")
			if err := createArtifactRepository(ctx, &cfg); err != nil {
				return err
			}
		}

		logStep("Creating the GKE node service account...")
		if err := ensureNodeServiceAccount(ctx, &cfg); err != nil {
			return err
		}

		logStep("Creating GKE Cluster...")
		if err := createClusterIdempotent(ctx, &cfg); err != nil {
			return err
		}

		logStep("Creating GCS buckets for snapshots and micro-VM assets...")
		if err := createBuckets(ctx, &cfg); err != nil {
			return err
		}

		logStep("Granting GKE Node permissions...")
		// The cluster's own node pools, so a cluster the user brought can
		// pull too, whatever its nodes run as.
		nodeAccounts, err := readClusterNodeServiceAccounts(ctx, &cfg)
		if err != nil {
			return err
		}
		// And the node service account, which the system pools that
		// warnMissingSystemPools suggests for an existing cluster run as.
		if !slices.Contains(nodeAccounts, nodeGSAEmail(&cfg)) {
			nodeAccounts = append(nodeAccounts, nodeGSAEmail(&cfg))
		}
		if err := grantNodeImagePull(ctx, &cfg, nodeAccounts); err != nil {
			return err
		}

		logStep("Granting Atelet permissions...")
		if err := grantAteletPermissions(ctx, &cfg); err != nil {
			return err
		}

		logStep("Creating the snapshot transfer service account...")
		if err := setupTransferServiceAccount(ctx, &cfg, workloadIdentityPrincipal(&cfg, "ate-api-server")); err != nil {
			return err
		}

		logStep("Creating IAM policy bindings for the buckets...")
		if err := createIamPolicyBindings(ctx, &cfg); err != nil {
			return err
		}

		logStep("Creating Monitoring Dashboards...")
		if err := createMonitoringDashboards(ctx, &cfg); err != nil {
			return err
		}

		slog.Info("Bootstrap completed successfully.")
		return nil
	},
}

func init() {
	rootCmd.AddCommand(bootstrapCmd)

	bootstrapCmd.Flags().StringVar(&cfg.ClusterName, "cluster-name", getEnv("CLUSTER_NAME", "substrate-poc"), "Name of the GKE cluster [env: CLUSTER_NAME]")
	bootstrapCmd.Flags().StringVar(&cfg.ClusterLocation, "cluster-location", getEnv("CLUSTER_LOCATION", "us-west1-c"), "Zone or region for the cluster [env: CLUSTER_LOCATION]")
	bootstrapCmd.Flags().StringVar(&cfg.ClusterVersion, "cluster-version", getEnv("CLUSTER_VERSION", ""), "Kubernetes version [env: CLUSTER_VERSION]")
	bootstrapCmd.Flags().StringVar(&cfg.ReleaseChannel, "release-channel", getEnv("RELEASE_CHANNEL", ""), "Release channel for a new cluster: rapid, regular, stable, or none to unenroll; empty = GKE's default channel [env: RELEASE_CHANNEL]")
	addNodeAutoUpgradeFlag(bootstrapCmd)
	bootstrapCmd.Flags().StringVar(&cfg.Network, "network", getEnv("NETWORK", "default"), "VPC network name [env: NETWORK]")
	bootstrapCmd.Flags().StringVar(&cfg.Subnetwork, "subnetwork", getEnv("SUBNETWORK", "default"), "VPC subnetwork name [env: SUBNETWORK]")
	bootstrapCmd.Flags().StringVar(&cfg.MachineType, "machine-type", resolveMachineTypeDefault(), "Machine type for the node pool [env: NODE_MACHINE_TYPE]")
	addNodeGSANameFlag(bootstrapCmd)
	addSystemNodeFlags(bootstrapCmd)
	bootstrapCmd.Flags().BoolVar(&cfg.EnableNestedVirtualization, "enable-nested-virtualization", getEnv("ENABLE_NESTED_VIRTUALIZATION", true), "Create the node pool with nested virtualization, exposing /dev/kvm for micro-VM workers; needs a machine type that supports it. Turn off with --enable-nested-virtualization=false [env: ENABLE_NESTED_VIRTUALIZATION]")
	bootstrapCmd.Flags().Int32Var(&cfg.BootDiskSizeGB, "boot-disk-size", getEnv("BOOT_DISK_SIZE_GB", int32(0)), "Boot disk size in GB for the node pool; 0 = GKE default (100 GB) [env: BOOT_DISK_SIZE_GB]")
	bootstrapCmd.Flags().StringVar(&cfg.BootDiskType, "boot-disk-type", getEnv("BOOT_DISK_TYPE", ""), "Boot disk type for the node pool; empty = GKE default, or hyperdisk-balanced when provisioned IOPS/throughput are set [env: BOOT_DISK_TYPE]")
	bootstrapCmd.Flags().Int64Var(&cfg.BootDiskProvisionedIOPS, "boot-disk-provisioned-iops", getEnv("BOOT_DISK_PROVISIONED_IOPS", int64(0)), "Provisioned IOPS for the node pool boot disk (hyperdisk-balanced only; set together with --boot-disk-provisioned-throughput; 0 = GKE default) [env: BOOT_DISK_PROVISIONED_IOPS]")
	bootstrapCmd.Flags().Int64Var(&cfg.BootDiskProvisionedThroughputMBps, "boot-disk-provisioned-throughput", getEnv("BOOT_DISK_PROVISIONED_THROUGHPUT_MBPS", int64(0)), "Provisioned throughput in MiB/s for the node pool boot disk (hyperdisk-balanced only; set together with --boot-disk-provisioned-iops; 0 = GKE default) [env: BOOT_DISK_PROVISIONED_THROUGHPUT_MBPS]")
	bootstrapCmd.Flags().StringVar(&cfg.BucketName, "bucket-name", getEnv("BUCKET_NAME", ""), "Name of the GCS bucket for snapshots. The micro-VM asset bucket is named BUCKET_NAME-assets [env: BUCKET_NAME]")
	addTransferGSANameFlag(bootstrapCmd)
	bootstrapCmd.Flags().BoolVar(&cfg.CreateArtifactRepository, "create-repository", getEnv("CREATE_ARTIFACT_REPOSITORY", false), "Create an Artifact Registry repository for source builds [env: CREATE_ARTIFACT_REPOSITORY]")
	bootstrapCmd.Flags().StringVar(&cfg.ArtifactRegistryRepository, "repository-name", getEnv("ARTIFACT_REGISTRY_REPOSITORY", "ate-images"), "Name of the Artifact Registry Docker repository [env: ARTIFACT_REGISTRY_REPOSITORY]")
	bootstrapCmd.Flags().StringVar(&cfg.DashboardDir, "dashboard-dir", getEnv("DASHBOARD_DIR", ""), "Directory containing dashboard JSON files; empty = the definitions built into this binary [env: DASHBOARD_DIR]")
}
