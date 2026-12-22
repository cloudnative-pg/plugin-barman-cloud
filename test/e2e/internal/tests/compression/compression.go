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

package compression

import (
	"fmt"
	"strings"
	"time"

	v1 "github.com/cloudnative-pg/api/pkg/api/v1"
	barmanapi "github.com/cloudnative-pg/barman-cloud/pkg/api"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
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

// The other tests archive the WAL files with gzip, or leave the backups
// uncompressed. These ones check the compression types that need a library
// that is not part of the Python standard library. Every one of them is used
// for the base backups and for the WAL files in at least one entry.
var _ = Describe("Compression", func() {
	var namespace *corev1.Namespace
	var cl client.Client

	BeforeEach(func(ctx SpecContext) {
		var err error
		cl, _, err = internalClient.NewClient()
		Expect(err).NotTo(HaveOccurred())
		namespace, err = nmsp.CreateUniqueNamespace(ctx, cl, "compression")
		Expect(err).NotTo(HaveOccurred())
	})

	AfterEach(func(ctx SpecContext) {
		Expect(cl.Delete(ctx, namespace)).To(Succeed())
	})

	DescribeTable("should backup and restore a cluster",
		func(ctx SpecContext, data, wal barmanapi.CompressionType) {
			ns := namespace.Name

			By("starting the ObjectStore deployment")
			Expect(objectstore.NewS3ObjectStoreResources(ns, s3Name).Create(ctx, cl)).To(Succeed())

			By("creating the ObjectStore")
			Expect(cl.Create(ctx, newObjectStore(ns, data, wal))).To(Succeed())

			By("deploying the S3 client used to inspect the object store")
			Expect(cl.Create(ctx, objectstore.NewS3ClientDeployment(ns, s3ClientName, s3Name))).To(Succeed())

			By("creating a CloudNativePG cluster")
			src := newSrcCluster(ns)
			Expect(cl.Create(ctx, src)).To(Succeed())

			By("having the Cluster ready")
			Eventually(func(g Gomega) {
				g.Expect(cl.Get(ctx, types.NamespacedName{Name: src.Name, Namespace: ns}, src)).To(Succeed())
				g.Expect(internalCluster.IsReady(*src)).To(BeTrue())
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

			psql := func(cluster, statement string) string {
				out, stderr, err := command.ExecuteInContainer(ctx, *clientSet, cfg,
					command.ContainerLocator{
						NamespaceName: ns,
						PodName:       fmt.Sprintf("%v-1", cluster),
						ContainerName: "postgres",
					},
					nil,
					[]string{"psql", "-tAc", statement})
				Expect(err).NotTo(HaveOccurred(), "statement %q, stderr: %s", statement, stderr)
				return strings.TrimSpace(out)
			}
			// listBucket returns the keys of the objects under a prefix of the bucket.
			// A failure of the listing is reported on g, with the stderr of the command.
			listBucket := func(g Gomega, prefix string) string {
				out, stderr, err := command.ExecuteInContainer(ctx, *clientSet, cfg,
					command.ContainerLocator{NamespaceName: ns, PodName: s3Client, ContainerName: s3ClientName},
					nil,
					[]string{"aws", "s3", "ls", "--recursive", fmt.Sprintf("s3://%s/%s", bucket, prefix)})
				g.Expect(err).NotTo(HaveOccurred(), "listing %q failed: %s", prefix, stderr)
				return out
			}

			By("adding data to PostgreSQL")
			psql(clusterName, "CREATE TABLE test (i int); INSERT INTO test VALUES (1);")

			By("creating a backup")
			backup := newSrcBackup(ns)
			Expect(cl.Create(ctx, backup)).To(Succeed())

			By("waiting for the backup to complete")
			Eventually(func(g Gomega) {
				g.Expect(cl.Get(ctx, types.NamespacedName{Name: backup.Name, Namespace: ns}, backup)).To(Succeed())
				if backup.Status.Phase == v1.BackupPhaseFailed {
					StopTrying(fmt.Sprintf("backup %s failed: %s", backup.Name, backup.Status.Error)).Now()
				}
				g.Expect(backup.Status.Phase).To(BeEquivalentTo(v1.BackupPhaseCompleted))
			}).Within(3 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())

			// The second row is not in the backup, so the restored cluster only
			// has it if the WAL file with the compression under test is read.
			By("adding data after the backup and archiving its WAL")
			psql(clusterName, "INSERT INTO test VALUES (2)")
			walFile := psql(clusterName, "SELECT pg_walfile_name(pg_switch_wal())")

			By("checking that the backup is compressed with " + string(data))
			Eventually(func(g Gomega) string {
				return listBucket(g, fmt.Sprintf("%s/base/%s/", clusterName, backup.Status.BackupID))
			}).WithTimeout(time.Minute).WithPolling(5 * time.Second).
				Should(ContainSubstring("data.tar" + extensions[data]))

			By("checking that the WAL file is compressed with " + string(wal))
			Eventually(func(g Gomega) string {
				return listBucket(g, fmt.Sprintf("%s/wals/", clusterName))
			}).WithTimeout(2 * time.Minute).WithPolling(5 * time.Second).
				Should(ContainSubstring(walFile + extensions[wal]))

			By("restoring the backup")
			dst := newDstCluster(ns)
			Expect(cl.Create(ctx, dst)).To(Succeed())

			By("having the restored Cluster ready")
			Eventually(func(g Gomega) {
				g.Expect(cl.Get(ctx, types.NamespacedName{Name: dst.Name, Namespace: ns}, dst)).To(Succeed())
				g.Expect(internalCluster.IsReady(*dst)).To(BeTrue())
			}).WithTimeout(10 * time.Minute).WithPolling(10 * time.Second).Should(Succeed())

			By("verifying the data of the backup and of the WAL file is in the restored instance")
			Expect(psql(restoreName, "SELECT count(*) FROM test")).To(Equal("2"))
		},
		Entry("zstd backup and snappy WAL", barmanapi.CompressionTypeZstd, barmanapi.CompressionTypeSnappy),
		Entry("snappy backup and lz4 WAL", barmanapi.CompressionTypeSnappy, barmanapi.CompressionTypeLz4),
		Entry("lz4 backup and zstd WAL", barmanapi.CompressionTypeLz4, barmanapi.CompressionTypeZstd),
	)
})
