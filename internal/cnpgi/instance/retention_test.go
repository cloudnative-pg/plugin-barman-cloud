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
	"os/exec"

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/cloudnative-pg/plugin-barman-cloud/internal/cnpgi/metadata"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("deleteBackupsNotInCatalog", func() {
	const namespace = "test"

	var (
		ctx     context.Context
		cluster *cnpgv1.Cluster
		cli     client.Client
	)

	newBackup := func(name, backupID string) *cnpgv1.Backup {
		return &cnpgv1.Backup{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
			Spec: cnpgv1.BackupSpec{
				Cluster: cnpgv1.LocalObjectReference{Name: cluster.Name},
			},
			Status: cnpgv1.BackupStatus{
				Phase:          cnpgv1.BackupPhaseCompleted,
				Method:         cnpgv1.BackupMethodPlugin,
				BackupID:       backupID,
				PluginMetadata: newBackupResultMetadata(cluster.UID, 1).toMap(),
			},
		}
	}

	backupExists := func(name string) bool {
		var backup cnpgv1.Backup
		err := cli.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &backup)
		return err == nil
	}

	BeforeEach(func() {
		ctx = context.Background()
		cluster = &cnpgv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{Name: "pg", Namespace: namespace, UID: "cluster-uid"},
		}
		Expect(metadata.PluginName).NotTo(BeEmpty())

		scheme := runtime.NewScheme()
		Expect(cnpgv1.AddToScheme(scheme)).To(Succeed())
		cli = fake.NewClientBuilder().
			WithScheme(scheme).
			WithObjects(
				newBackup("listed", "20261212T010000"),
				newBackup("missing", "20261213T010000"),
			).
			WithStatusSubresource(&cnpgv1.Backup{}).
			Build()
	})

	It("does not check backups that are in the catalog listing", func() {
		var checked []string
		check := func(_ context.Context, backupID string) (backupPresence, error) {
			checked = append(checked, backupID)
			return backupAbsent, nil
		}

		complete, err := deleteBackupsNotInCatalog(ctx, cli, cluster,
			[]string{"20261212T010000", "20261213T010000"}, check)
		Expect(err).NotTo(HaveOccurred())
		Expect(complete).To(BeTrue())
		Expect(checked).To(BeEmpty())
		Expect(backupExists("listed")).To(BeTrue())
		Expect(backupExists("missing")).To(BeTrue())
	})

	It("deletes a backup that the object store reports as absent", func() {
		check := func(_ context.Context, _ string) (backupPresence, error) {
			return backupAbsent, nil
		}

		complete, err := deleteBackupsNotInCatalog(ctx, cli, cluster, []string{"20261212T010000"}, check)
		Expect(err).NotTo(HaveOccurred())
		Expect(complete).To(BeTrue())
		Expect(backupExists("listed")).To(BeTrue())
		Expect(backupExists("missing")).To(BeFalse())
	})

	It("keeps a backup that the listing missed but the object store still has", func() {
		check := func(_ context.Context, _ string) (backupPresence, error) {
			return backupPresent, nil
		}

		complete, err := deleteBackupsNotInCatalog(ctx, cli, cluster, []string{"20261212T010000"}, check)
		Expect(err).NotTo(HaveOccurred())
		Expect(complete).To(BeFalse())
		Expect(backupExists("missing")).To(BeTrue())
	})

	It("keeps a backup when the object store check fails", func() {
		check := func(_ context.Context, _ string) (backupPresence, error) {
			return backupUnknown, errors.New("read timeout")
		}

		complete, err := deleteBackupsNotInCatalog(ctx, cli, cluster, []string{}, check)
		Expect(err).NotTo(HaveOccurred())
		Expect(complete).To(BeFalse())
		Expect(backupExists("listed")).To(BeTrue())
		Expect(backupExists("missing")).To(BeTrue())
	})
})

var _ = Describe("backupPresenceFromShowError", func() {
	exitError := func(code string) error {
		err := exec.Command("sh", "-c", "exit "+code).Run()
		Expect(err).To(HaveOccurred())
		return err
	}

	It("reports a backup as present when barman-cloud-backup-show succeeds", func() {
		presence, err := backupPresenceFromShowError(nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(presence).To(Equal(backupPresent))
	})

	It("reports a backup as absent on the operation error exit code", func() {
		presence, err := backupPresenceFromShowError(exitError("1"))
		Expect(err).NotTo(HaveOccurred())
		Expect(presence).To(Equal(backupAbsent))
	})

	It("reports unknown on the general error exit code", func() {
		presence, err := backupPresenceFromShowError(exitError("4"))
		Expect(err).To(HaveOccurred())
		Expect(presence).To(Equal(backupUnknown))
	})

	It("reports unknown when the command could not run", func() {
		presence, err := backupPresenceFromShowError(errors.New("exec: not found"))
		Expect(err).To(HaveOccurred())
		Expect(presence).To(Equal(backupUnknown))
	})
})
