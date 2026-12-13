/*
Copyright © contributors to CloudNativePG, established as
CloudNativePG a Series of LF Projects, LLC.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.

SPDX-License-Identifier: Apache-2.0
*/

package instance

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"time"

	barmanCommand "github.com/cloudnative-pg/barman-cloud/pkg/command"
	barmanCredentials "github.com/cloudnative-pg/barman-cloud/pkg/credentials"
	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	"github.com/cloudnative-pg/machinery/pkg/log"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"

	barmancloudv1 "github.com/cloudnative-pg/plugin-barman-cloud/api/v1"
	"github.com/cloudnative-pg/plugin-barman-cloud/internal/cnpgi/common"
	"github.com/cloudnative-pg/plugin-barman-cloud/internal/cnpgi/metadata"
	"github.com/cloudnative-pg/plugin-barman-cloud/internal/cnpgi/operator/config"
)

// defaultRetentionPolicyInterval is the retention policy interval
// used when the current cluster or barman object store can't
// be read or when the enforcement process failed
const defaultRetentionPolicyInterval = time.Minute * 5

// CatalogMaintenanceRunnable executes all the barman catalog maintenance operations
type CatalogMaintenanceRunnable struct {
	Client         client.Client
	Recorder       record.EventRecorder
	ClusterKey     types.NamespacedName
	CurrentPodName string
}

// Start enforces the backup retention policies periodically, using the
// period specified in the BarmanObjectStore object
func (c *CatalogMaintenanceRunnable) Start(ctx context.Context) error {
	contextLogger := log.FromContext(ctx)
	contextLogger.Info("Starting retention policy runnable")

	for {
		// Enforce the retention policies
		period, err := c.cycle(ctx)
		if err != nil {
			contextLogger.Error(err, "Retention policy enforcement failed")
		}

		if period == 0 {
			period = defaultRetentionPolicyInterval
		}

		select {
		case <-time.After(period):
		case <-ctx.Done():
			return nil
		}
	}
}

// cycle enforces the retention policies. On success, it returns the amount
// of time to wait to the next check.
func (c *CatalogMaintenanceRunnable) cycle(ctx context.Context) (time.Duration, error) {
	contextLogger := log.FromContext(ctx)

	var cluster cnpgv1.Cluster
	var barmanObjectStore barmancloudv1.ObjectStore

	if err := c.Client.Get(ctx, c.ClusterKey, &cluster); err != nil {
		return 0, err
	}

	enabledPlugins := cnpgv1.GetPluginConfigurationEnabledPluginNames(cluster.Spec.Plugins)
	if !slices.Contains(enabledPlugins, metadata.PluginName) {
		contextLogger.Debug("Skipping maintenance cycle: plugin is not enabled for backups")
		return 0, nil
	}

	configuration := config.NewFromCluster(&cluster)
	if configuration == nil || len(configuration.BarmanObjectName) == 0 {
		return 0, fmt.Errorf("invalid configuration, missing barman object store reference")
	}

	if err := c.Client.Get(ctx, configuration.GetBarmanObjectKey(), &barmanObjectStore); err != nil {
		return 0, err
	}

	if err := c.maintenance(ctx, &cluster, &barmanObjectStore); err != nil {
		return 0, err
	}

	nextCheckInterval := time.Second * time.Duration(
		barmanObjectStore.Spec.InstanceSidecarConfiguration.RetentionPolicyIntervalSeconds)
	return nextCheckInterval, nil
}

// maintenance executes a collection of operations:
//
// - applies the retention policy to the object.
//
// - store and deletes the stale Kubernetes backup objects.
//
// - updates the first recoverability point.
func (c *CatalogMaintenanceRunnable) maintenance(
	ctx context.Context,
	cluster *cnpgv1.Cluster,
	objectStore *barmancloudv1.ObjectStore,
) error {
	contextLogger := log.FromContext(ctx)
	configuration := config.NewFromCluster(cluster)
	retentionPolicy := objectStore.Spec.RetentionPolicy

	if cluster.Status.CurrentPrimary != c.CurrentPodName {
		contextLogger.Info(
			"Skipping retention policy enforcement, not the current primary",
			"currentPrimary", cluster.Status.CurrentPrimary, "podName", c.CurrentPodName)
		return nil
	}

	env, err := barmanCredentials.EnvSetCloudCredentialsAndCertificates(
		ctx,
		c.Client,
		objectStore.Namespace,
		&objectStore.Spec.Configuration,
		os.Environ(),
		common.BuildCertificateFilePath(objectStore.Name),
	)
	if err != nil {
		contextLogger.Error(err, "while setting backup cloud credentials")
		return err
	}

	if len(retentionPolicy) == 0 {
		contextLogger.Info("Skipping retention policy enforcement, no retention policy specified")
	} else {
		contextLogger.Info("Applying backup retention policy",
			"retentionPolicy", retentionPolicy)

		if err := barmanCommand.DeleteBackupsByPolicy(
			ctx,
			&objectStore.Spec.Configuration,
			configuration.ServerName,
			env,
			retentionPolicy,
		); err != nil {
			contextLogger.Error(err, "while enforcing retention policies")
			c.Recorder.Event(cluster, "Warning", "RetentionPolicyFailed", "Retention policy failed")
			return err
		}
	}

	backupList, err := barmanCommand.GetBackupList(
		ctx,
		&objectStore.Spec.Configuration,
		configuration.ServerName,
		env,
	)
	if err != nil {
		contextLogger.Error(err, "while reading the backup list")
		return err
	}

	checkBackup := func(ctx context.Context, backupID string) (backupPresence, error) {
		_, err := barmanCommand.GetBackupByName(
			ctx,
			backupID,
			configuration.ServerName,
			&objectStore.Spec.Configuration,
			env,
		)
		return backupPresenceFromShowError(err)
	}

	catalogComplete, err := deleteBackupsNotInCatalog(
		ctx, c.Client, cluster, backupList.GetBackupIDs(), checkBackup)
	if err != nil {
		contextLogger.Error(err, "while deleting Backups not present in the catalog")
		return err
	}

	if !catalogComplete {
		// The listing missed backups that are still in the object store, so the
		// recovery window computed from it would be wrong. Keep the current one
		// and try again on the next cycle.
		contextLogger.Info("Backup catalog listing was incomplete, " +
			"skipping the recovery window update for this cycle")
		return nil
	}

	return updateRecoveryWindow(ctx, c.Client, backupList, objectStore, configuration.ServerName)
}

// backupPresence is the result of checking a single backup in the object store
type backupPresence int

const (
	// backupPresent means the backup exists in the object store
	backupPresent backupPresence = iota
	// backupAbsent means the object store reported the backup as missing
	backupAbsent
	// backupUnknown means the check itself failed, e.g. a read timeout
	backupUnknown
)

// barmanCloudOperationErrorExitCode is the exit code barman-cloud tools use when
// the connection to the object store worked but the operation failed. For
// barman-cloud-backup-show this means the backup.info file does not exist.
const barmanCloudOperationErrorExitCode = 1

// backupCheckFunc checks whether a single backup is present in the object store
type backupCheckFunc func(ctx context.Context, backupID string) (backupPresence, error)

// backupPresenceFromShowError maps the result of barman-cloud-backup-show
// to a backupPresence
func backupPresenceFromShowError(err error) (backupPresence, error) {
	if err == nil {
		return backupPresent, nil
	}

	var exitError *exec.ExitError
	if errors.As(err, &exitError) && exitError.ExitCode() == barmanCloudOperationErrorExitCode {
		return backupAbsent, nil
	}

	return backupUnknown, err
}

// deleteBackupsNotInCatalog deletes all Backup objects pointing to the given cluster that are not
// present in the backup anymore
//
// barman-cloud-backup-list skips backups whose backup.info cannot be read (for
// example after a read timeout), so a backup missing from the listing is not
// proof that it is gone. Each missing backup is checked again with
// checkBackup, and the Backup object is deleted only when the object store
// reports it as absent. The returned bool is false when the listing turned out
// to be incomplete, i.e. a missing backup is still present or could not be
// checked.
func deleteBackupsNotInCatalog(
	ctx context.Context,
	cli client.Client,
	cluster *cnpgv1.Cluster,
	backupIDs []string,
	checkBackup backupCheckFunc,
) (bool, error) {
	// We had two options:
	//
	// A. quicker
	// get policy checker function
	// get all backups in the namespace for this cluster
	// check with policy checker function if backup should be deleted, then delete it if true
	//
	// B. more precise
	// get the catalog (GetBackupList)
	// get all backups in the namespace for this cluster
	// go through all backups and delete them if not in the catalog
	//
	// 1: all backups in the bucket should be also in the cluster
	// 2: all backups in the cluster should be in the bucket
	//
	// A can violate 1 and 2
	// A + B can still violate 2
	// B satisfies 1 and 2
	//
	// We chose to go with B

	contextLogger := log.FromContext(ctx)
	contextLogger.Debug("Checking the catalog to delete backups not present anymore")

	backups := cnpgv1.BackupList{}
	if err := cli.List(ctx, &backups, client.InNamespace(cluster.GetNamespace())); err != nil {
		return false, fmt.Errorf("while getting backups: %w", err)
	}

	catalogComplete := true
	var errs []error
	for id, backup := range backups.Items {
		if backup.Spec.Cluster.Name != cluster.GetName() ||
			backup.Status.Phase != cnpgv1.BackupPhaseCompleted ||
			!useSameBackupLocation(&backup.Status, cluster) {
			continue
		}

		if slices.Contains(backupIDs, backup.Status.BackupID) {
			continue
		}

		presence, err := checkBackup(ctx, backup.Status.BackupID)
		switch presence {
		case backupPresent:
			catalogComplete = false
			contextLogger.Info("Keeping backup missing from the catalog listing: "+
				"it is still present in the object store",
				"backup", backup.Name, "backupID", backup.Status.BackupID)
			continue
		case backupUnknown:
			catalogComplete = false
			contextLogger.Info("Keeping backup missing from the catalog listing: "+
				"cannot verify it in the object store, will retry on the next cycle",
				"backup", backup.Name, "backupID", backup.Status.BackupID, "error", err)
			continue
		case backupAbsent:
		}

		contextLogger.Info("Deleting backup not in the catalog", "backup", backup.Name)
		if err := cli.Delete(ctx, &backups.Items[id]); err != nil {
			errs = append(errs, fmt.Errorf(
				"while deleting backup %s/%s: %w",
				backup.Namespace,
				backup.Name,
				err,
			))
		}
	}

	if len(errs) > 0 {
		return catalogComplete, fmt.Errorf("got errors while deleting Backups not in the cluster: %v", errs)
	}

	return catalogComplete, nil
}

// useSameBackupLocation checks whether the given backup was taken using the same configuration as provided
func useSameBackupLocation(backup *cnpgv1.BackupStatus, cluster *cnpgv1.Cluster) bool {
	if backup.Method != cnpgv1.BackupMethodPlugin {
		return false
	}

	meta := newBackupResultMetadataFromMap(backup.PluginMetadata)
	return meta.clusterUID == string(cluster.UID) && meta.pluginName == metadata.PluginName
}
