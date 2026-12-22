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

package sidecarupgrade

import (
	"fmt"
	"strings"
	"time"

	v1 "github.com/cloudnative-pg/api/pkg/api/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	internalClient "github.com/cloudnative-pg/plugin-barman-cloud/test/e2e/internal/client"
	internalCluster "github.com/cloudnative-pg/plugin-barman-cloud/test/e2e/internal/cluster"
	"github.com/cloudnative-pg/plugin-barman-cloud/test/e2e/internal/command"
	nmsp "github.com/cloudnative-pg/plugin-barman-cloud/test/e2e/internal/namespace"
	"github.com/cloudnative-pg/plugin-barman-cloud/test/e2e/internal/objectstore"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// This test starts a cluster with the sidecar of a previous release and moves
// it to the sidecar under test, like a cluster does when the plugin is
// upgraded. It checks that the sidecar under test can read the backups and the
// WAL files that the old one wrote, and that the files it writes can be
// restored. It covers whatever differs between the two images: Barman Cloud,
// the plugin binary or the system packages.
var _ = Describe("Sidecar upgrade", func() {
	var namespace *corev1.Namespace
	var cl client.Client

	BeforeEach(func(ctx SpecContext) {
		var err error
		cl, _, err = internalClient.NewClient()
		Expect(err).NotTo(HaveOccurred())
		namespace, err = nmsp.CreateUniqueNamespace(ctx, cl, "sidecar-upgrade")
		Expect(err).NotTo(HaveOccurred())
	})

	AfterEach(func(ctx SpecContext) {
		Expect(cl.Delete(ctx, namespace)).To(Succeed())
	})

	It("should keep the backups and the WAL archive usable", func(ctx SpecContext) {
		ns := namespace.Name

		By("starting the ObjectStore deployment")
		Expect(objectstore.NewS3ObjectStoreResources(ns, s3Name).Create(ctx, cl)).To(Succeed())

		By("creating the ObjectStore")
		Expect(cl.Create(ctx, objectstore.NewS3ObjectStore(ns, objectStoreName, s3Name))).To(Succeed())

		By("creating a Cluster whose sidecar is the one of the previous release")
		src := newSrcCluster(ns)
		Expect(cl.Create(ctx, src)).To(Succeed())

		By("having the Cluster ready")
		Eventually(func(g Gomega) {
			g.Expect(cl.Get(ctx, types.NamespacedName{Name: src.Name, Namespace: ns}, src)).To(Succeed())
			g.Expect(internalCluster.IsReady(*src)).To(BeTrue())
		}).WithTimeout(10 * time.Minute).WithPolling(10 * time.Second).Should(Succeed())

		clientSet, cfg, err := internalClient.NewClientSet()
		Expect(err).NotTo(HaveOccurred())

		psql := func(cluster, statement string) (string, error) {
			out, stderr, err := command.ExecuteInContainer(ctx, *clientSet, cfg,
				command.ContainerLocator{
					NamespaceName: ns,
					PodName:       fmt.Sprintf("%v-1", cluster),
					ContainerName: "postgres",
				},
				nil,
				[]string{"psql", "-tAc", statement})
			if err != nil {
				return "", fmt.Errorf("statement %q: %w, stderr: %s", statement, err, stderr)
			}
			return strings.TrimSpace(out), nil
		}
		sourcePod := func(g Gomega) *corev1.Pod {
			var pod corev1.Pod
			g.Expect(cl.Get(ctx, types.NamespacedName{Name: fmt.Sprintf("%v-1", clusterName), Namespace: ns},
				&pod)).To(Succeed())
			return &pod
		}
		// sidecarImage returns the image of the plugin sidecar in the pod. The
		// plugin injects it as an init container that keeps running.
		sidecarImage := func(pod *corev1.Pod) string {
			for _, container := range append(pod.Spec.InitContainers, pod.Spec.Containers...) {
				if container.Name == sidecarContainer {
					return container.Image
				}
			}
			return ""
		}
		podReady := func(pod *corev1.Pod) bool {
			for _, condition := range pod.Status.Conditions {
				if condition.Type == corev1.PodReady {
					return condition.Status == corev1.ConditionTrue
				}
			}
			return false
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
			return backup
		}

		By("verifying the instance runs the sidecar of the previous release")
		Eventually(func(g Gomega) {
			g.Expect(sidecarImage(sourcePod(g))).To(Equal(baselineSidecarImage))
		}).WithTimeout(time.Minute).WithPolling(5 * time.Second).Should(Succeed())

		By("adding data to PostgreSQL and taking a backup with the previous release")
		_, err = psql(clusterName, "CREATE TABLE test (i int); INSERT INTO test VALUES (1);")
		Expect(err).NotTo(HaveOccurred())
		before := takeBackup("before-upgrade")
		Expect(before.Status.BackupID).NotTo(BeEmpty())

		By("moving the Cluster to the sidecar under test")
		Expect(cl.Get(ctx, types.NamespacedName{Name: src.Name, Namespace: ns}, src)).To(Succeed())
		oldSrc := src.DeepCopy()
		// Without the parameter the plugin uses its own sidecar image.
		delete(src.Spec.Plugins[0].Parameters, "sidecarImage")
		if src.Annotations == nil {
			src.Annotations = map[string]string{}
		}
		src.Annotations[restartedAtAnnotation] = time.Now().Format(time.RFC3339)
		Expect(cl.Patch(ctx, src, client.MergeFrom(oldSrc))).To(Succeed())

		By("waiting for the instance to run the sidecar under test")
		Eventually(func(g Gomega) {
			pod := sourcePod(g)
			g.Expect(sidecarImage(pod)).NotTo(Or(BeEmpty(), Equal(baselineSidecarImage)))
			g.Expect(podReady(pod)).To(BeTrue())
			g.Expect(cl.Get(ctx, types.NamespacedName{Name: src.Name, Namespace: ns}, src)).To(Succeed())
			g.Expect(internalCluster.IsReady(*src)).To(BeTrue())
		}).WithTimeout(10 * time.Minute).WithPolling(10 * time.Second).Should(Succeed())

		By("adding data after the upgrade and archiving its WAL file")
		_, err = psql(clusterName, "INSERT INTO test VALUES (2)")
		Expect(err).NotTo(HaveOccurred())
		walFile, err := psql(clusterName, "SELECT pg_walfile_name(pg_switch_wal())")
		Expect(err).NotTo(HaveOccurred())
		// WAL file names of one timeline have the same length and sort by
		// position, so comparing them as text is enough.
		Eventually(func(g Gomega) {
			archived, err := psql(clusterName,
				fmt.Sprintf("SELECT coalesce(last_archived_wal, '') >= '%s' FROM pg_stat_archiver", walFile))
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(archived).To(Equal("t"))
		}).WithTimeout(2 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())

		By("taking a backup with the sidecar under test")
		after := takeBackup("after-upgrade")
		Expect(after.Status.BackupID).NotTo(BeEmpty())

		// restore creates a Cluster from the backup and returns the number of
		// rows in the restored instance.
		restore := func(name, backupID string) string {
			dst := newDstCluster(ns, name, backupID)
			Expect(cl.Create(ctx, dst)).To(Succeed())
			Eventually(func(g Gomega) {
				g.Expect(cl.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, dst)).To(Succeed())
				g.Expect(internalCluster.IsReady(*dst)).To(BeTrue())
			}).WithTimeout(10 * time.Minute).WithPolling(10 * time.Second).Should(Succeed())
			count, err := psql(name, "SELECT count(*) FROM test")
			Expect(err).NotTo(HaveOccurred())
			return count
		}

		By("restoring the backup of the previous release, which needs the new WAL file")
		Expect(restore(restoreBefore, before.Status.BackupID)).To(Equal("2"))

		By("restoring the backup of the sidecar under test")
		Expect(restore(restoreAfter, after.Status.BackupID)).To(Equal("2"))
	})
})
