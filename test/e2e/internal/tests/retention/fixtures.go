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

package retention

import (
	"time"

	cloudnativepgv1 "github.com/cloudnative-pg/api/pkg/api/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	pluginBarmanCloudV1 "github.com/cloudnative-pg/plugin-barman-cloud/api/v1"
	"github.com/cloudnative-pg/plugin-barman-cloud/test/e2e/internal/objectstore"
)

const (
	s3Name          = "s3"
	s3ClientName    = "s3-client"
	objectStoreName = "source"
	clusterName     = "source"
	storageSize     = "1Gi"
	// bucket is the destination bucket of the S3 ObjectStore.
	bucket = "backups"
	// retentionPolicy is longer than the lifetime of the test, so the backups
	// never expire on their own. The test checks that the plugin enforces the
	// policy without removing backups that are inside the window.
	retentionPolicy = "7d"
	// retentionIntervalSeconds is how often the sidecar enforces the retention
	// policy and syncs the Backup resources. The default is 30 minutes.
	retentionIntervalSeconds = 30
	// retryInterval is when the sidecar tries again after a failed cycle. It
	// does not use retentionIntervalSeconds in that case.
	retryInterval = 5 * time.Minute
	// sidecarContainer is the container of the plugin sidecar in the instance pods.
	sidecarContainer = "plugin-barman-cloud"
	// retentionFailure is logged by the sidecar when it fails to enforce the
	// retention policy.
	retentionFailure = "while enforcing retention policies"
)

// newObjectStore returns an S3-backed ObjectStore with a retention policy
// that the sidecar enforces every retentionIntervalSeconds.
func newObjectStore(namespace string) *pluginBarmanCloudV1.ObjectStore {
	store := objectstore.NewS3ObjectStore(namespace, objectStoreName, s3Name)
	store.Spec.RetentionPolicy = retentionPolicy
	store.Spec.InstanceSidecarConfiguration.RetentionPolicyIntervalSeconds = retentionIntervalSeconds
	return store
}

// newCluster returns a single-instance cluster that uses the plugin as its
// WAL archiver and for the backups.
func newCluster(namespace string) *cloudnativepgv1.Cluster {
	return &cloudnativepgv1.Cluster{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Cluster",
			APIVersion: "postgresql.cnpg.io/v1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      clusterName,
			Namespace: namespace,
		},
		Spec: cloudnativepgv1.ClusterSpec{
			Instances:       1,
			ImagePullPolicy: corev1.PullAlways,
			Plugins: []cloudnativepgv1.PluginConfiguration{
				{
					Name: "barman-cloud.cloudnative-pg.io",
					Parameters: map[string]string{
						"barmanObjectName": objectStoreName,
					},
					IsWALArchiver: ptr.To(true),
				},
			},
			StorageConfiguration: cloudnativepgv1.StorageConfiguration{
				Size: storageSize,
			},
		},
	}
}

// newBackup returns a backup of the cluster taken with the plugin.
func newBackup(namespace, name string) *cloudnativepgv1.Backup {
	return &cloudnativepgv1.Backup{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Backup",
			APIVersion: "postgresql.cnpg.io/v1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Spec: cloudnativepgv1.BackupSpec{
			Cluster: cloudnativepgv1.LocalObjectReference{
				Name: clusterName,
			},
			Method: "plugin",
			PluginConfiguration: &cloudnativepgv1.BackupPluginConfiguration{
				Name: "barman-cloud.cloudnative-pg.io",
			},
		},
	}
}
