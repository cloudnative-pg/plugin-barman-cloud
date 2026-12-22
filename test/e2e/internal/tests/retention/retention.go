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
	"errors"
	"fmt"
	"strings"
	"time"

	v1 "github.com/cloudnative-pg/api/pkg/api/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	executil "k8s.io/client-go/util/exec"
	"sigs.k8s.io/controller-runtime/pkg/client"

	internalClient "github.com/cloudnative-pg/plugin-barman-cloud/test/e2e/internal/client"
	internalCluster "github.com/cloudnative-pg/plugin-barman-cloud/test/e2e/internal/cluster"
	"github.com/cloudnative-pg/plugin-barman-cloud/test/e2e/internal/command"
	"github.com/cloudnative-pg/plugin-barman-cloud/test/e2e/internal/deployment"
	nmsp "github.com/cloudnative-pg/plugin-barman-cloud/test/e2e/internal/namespace"
	"github.com/cloudnative-pg/plugin-barman-cloud/test/e2e/internal/objectstore"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// This test checks that the plugin runs the retention cycle of the
// ObjectStore, and that it deletes the Backup resources of the backups that
// are not in the catalog anymore. The policy is longer than the lifetime of
// the test, so no backup expires on its own: the test removes one from the
// object store to check the synchronization.
var _ = Describe("Backup retention", func() {
	var (
		namespace *corev1.Namespace
		cl        client.Client
	)

	BeforeEach(func(ctx SpecContext) {
		var err error
		cl, _, err = internalClient.NewClient()
		Expect(err).NotTo(HaveOccurred())
		namespace, err = nmsp.CreateUniqueNamespace(ctx, cl, "retention")
		Expect(err).NotTo(HaveOccurred())
	})

	AfterEach(func(ctx SpecContext) {
		Expect(cl.Delete(ctx, namespace)).To(Succeed())
	})

	It("runs retention and deletes the Backups that left the catalog", func(ctx SpecContext) {
		ns := namespace.Name

		By("starting the ObjectStore deployment")
		Expect(objectstore.NewS3ObjectStoreResources(ns, s3Name).Create(ctx, cl)).To(Succeed())

		By("creating the ObjectStore with a retention policy")
		store := newObjectStore(ns)
		Expect(cl.Create(ctx, store)).To(Succeed())

		By("deploying the S3 client used to inspect and change the object store")
		Expect(cl.Create(ctx, objectstore.NewS3ClientDeployment(ns, s3ClientName, s3Name))).To(Succeed())

		By("creating the Cluster")
		cluster := newCluster(ns)
		Expect(cl.Create(ctx, cluster)).To(Succeed())

		By("waiting for the Cluster to be ready")
		Eventually(func(g Gomega) {
			g.Expect(cl.Get(ctx, types.NamespacedName{Name: cluster.Name, Namespace: ns}, cluster)).To(Succeed())
			g.Expect(internalCluster.IsReady(*cluster)).To(BeTrue())
		}).WithTimeout(10 * time.Minute).WithPolling(10 * time.Second).Should(Succeed())

		By("waiting for the S3 client to become ready")
		Eventually(func(g Gomega) {
			ready, err := deployment.IsReady(ctx, cl, types.NamespacedName{Name: s3ClientName, Namespace: ns})
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(ready).To(BeTrue())
		}).WithTimeout(2 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())

		clientSet, cfg, err := internalClient.NewClientSet()
		Expect(err).NotTo(HaveOccurred())

		var s3ClientPods corev1.PodList
		Expect(cl.List(ctx, &s3ClientPods,
			client.InNamespace(ns),
			client.MatchingLabels{"app": s3ClientName})).To(Succeed())
		Expect(s3ClientPods.Items).NotTo(BeEmpty())
		s3Client := s3ClientPods.Items[0].Name

		primary := fmt.Sprintf("%v-1", clusterName)

		// inBucket tells if the base backup with the given ID has objects in the
		// bucket. The base backups are in a directory named after the ID.
		// "aws s3 ls" exits with 1 and prints nothing when no object matches,
		// which is the answer here. Any other failure fails the test instead of
		// reading as "empty".
		inBucket := func(backupID string) bool {
			out, stderr, err := command.ExecuteInContainer(ctx, *clientSet, cfg,
				command.ContainerLocator{NamespaceName: ns, PodName: s3Client, ContainerName: s3ClientName},
				nil,
				[]string{"aws", "s3", "ls", "--recursive", fmt.Sprintf("s3://%s/%s/base/%s/", bucket, clusterName, backupID)})
			var exitErr executil.ExitError
			if errors.As(err, &exitErr) && exitErr.ExitStatus() == 1 && strings.TrimSpace(out+stderr) == "" {
				return false
			}
			Expect(err).NotTo(HaveOccurred(), "listing the backup %s failed: %s", backupID, stderr)
			return strings.TrimSpace(out) != ""
		}

		takeBackup := func(name string) *v1.Backup {
			backup := newBackup(ns, name)
			Expect(cl.Create(ctx, backup)).To(Succeed())
			Eventually(func(g Gomega) {
				g.Expect(cl.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, backup)).To(Succeed())
				if backup.Status.Phase == v1.BackupPhaseFailed {
					StopTrying(fmt.Sprintf("backup %s failed: %s", name, backup.Status.Error)).Now()
				}
				g.Expect(backup.Status.Phase).To(BeEquivalentTo(v1.BackupPhaseCompleted))
			}).Within(3 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())
			Expect(backup.Status.BackupID).NotTo(BeEmpty())
			return backup
		}

		By("taking two backups")
		first := takeBackup("first")
		second := takeBackup("second")
		Expect(second.Status.BackupID).NotTo(Equal(first.Status.BackupID))

		// A failed cycle of the sidecar is retried after retryInterval, not after
		// retentionIntervalSeconds, so the waits below allow for one failure.
		// When a cycle fails, the log check starts over from the next one. The
		// check is best effort: the line is logged when a cycle starts, and
		// SinceTime has a precision of one second. The recovery window and the
		// Backup deletion below are the real assertions.
		By("waiting for the plugin to run a retention cycle after the backups")
		since := metav1.Now()
		Eventually(func(g Gomega) {
			raw, err := clientSet.CoreV1().Pods(ns).GetLogs(primary, &corev1.PodLogOptions{
				Container: sidecarContainer,
				SinceTime: &since,
			}).DoRaw(ctx)
			g.Expect(err).NotTo(HaveOccurred())
			logs := string(raw)
			if strings.Contains(logs, retentionFailure) {
				since = metav1.Now()
			}
			g.Expect(logs).NotTo(ContainSubstring(retentionFailure))
			g.Expect(logs).To(ContainSubstring("Applying backup retention policy"))
		}).WithTimeout(retryInterval + time.Minute).WithPolling(10 * time.Second).Should(Succeed())

		// With both backups in the catalog, the recovery window starts at the
		// end of the first backup and ends at the end of the second one.
		var lastBackupTime metav1.Time
		By("checking the recovery window in the ObjectStore status")
		Eventually(func(g Gomega) {
			g.Expect(cl.Get(ctx, types.NamespacedName{Name: store.Name, Namespace: ns}, store)).To(Succeed())
			window := store.Status.ServerRecoveryWindow[clusterName]
			g.Expect(window.FirstRecoverabilityPoint).NotTo(BeNil())
			g.Expect(window.LastSuccessfulBackupTime).NotTo(BeNil())
			g.Expect(window.LastSuccessfulBackupTime.Time).To(BeTemporally(">", window.FirstRecoverabilityPoint.Time))
			lastBackupTime = *window.LastSuccessfulBackupTime
		}).WithTimeout(retryInterval + time.Minute).WithPolling(10 * time.Second).Should(Succeed())

		By("checking that both backups are kept")
		Expect(inBucket(first.Status.BackupID)).To(BeTrue())
		Expect(inBucket(second.Status.BackupID)).To(BeTrue())
		Expect(cl.Get(ctx, client.ObjectKeyFromObject(first), first)).To(Succeed())
		Expect(cl.Get(ctx, client.ObjectKeyFromObject(second), second)).To(Succeed())

		By("removing the first backup from the object store")
		_, stderr, err := command.ExecuteInContainer(ctx, *clientSet, cfg,
			command.ContainerLocator{NamespaceName: ns, PodName: s3Client, ContainerName: s3ClientName},
			nil,
			[]string{
				"aws", "s3", "rm", "--recursive",
				fmt.Sprintf("s3://%s/%s/base/%s/", bucket, clusterName, first.Status.BackupID),
			})
		Expect(err).NotTo(HaveOccurred(), "removing the backup failed: %s", stderr)
		Expect(inBucket(first.Status.BackupID)).To(BeFalse())

		By("waiting for the plugin to delete the Backup that left the catalog")
		Eventually(func(g Gomega) {
			err := cl.Get(ctx, client.ObjectKeyFromObject(first), first)
			g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "the Backup still exists: %v", err)
		}).WithTimeout(retryInterval + time.Minute).WithPolling(10 * time.Second).Should(Succeed())

		By("checking that the second backup is untouched")
		Expect(cl.Get(ctx, client.ObjectKeyFromObject(second), second)).To(Succeed())
		Expect(inBucket(second.Status.BackupID)).To(BeTrue())

		// The second backup is now the first one in the catalog, so the window
		// starts where it used to end, and its end does not change.
		By("checking that the recovery window starts at the second backup")
		Eventually(func(g Gomega) {
			g.Expect(cl.Get(ctx, types.NamespacedName{Name: store.Name, Namespace: ns}, store)).To(Succeed())
			window := store.Status.ServerRecoveryWindow[clusterName]
			g.Expect(window.FirstRecoverabilityPoint).NotTo(BeNil())
			g.Expect(window.LastSuccessfulBackupTime).NotTo(BeNil())
			g.Expect(window.FirstRecoverabilityPoint.Time).To(BeTemporally("==", lastBackupTime.Time))
			g.Expect(window.LastSuccessfulBackupTime.Time).To(BeTemporally("==", lastBackupTime.Time))
		}).WithTimeout(retryInterval + time.Minute).WithPolling(10 * time.Second).Should(Succeed())
	})
})
