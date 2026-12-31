/*
 * Copyright 2022 Red Hat, Inc.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package mustgather

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/k8stopologyawareschedwg/deployer/pkg/deployer/platform"

	nropv1 "github.com/openshift-kni/numaresources-operator/api/numaresourcesoperator/v1"
	intsched "github.com/openshift-kni/numaresources-operator/internal/api/scheduler"
	e2eclient "github.com/openshift-kni/numaresources-operator/test/utils/clients"
	"github.com/openshift-kni/numaresources-operator/test/utils/configuration"
	"github.com/openshift-kni/numaresources-operator/test/utils/deploy"
	e2eenvvar "github.com/openshift-kni/numaresources-operator/test/utils/envvar"
	e2esched "github.com/openshift-kni/numaresources-operator/test/utils/nrosched"
	"github.com/openshift-kni/numaresources-operator/test/utils/objects"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
)

const (
	envVarMustGatherImage = "E2E_NROP_MUSTGATHER_IMAGE"
	envVarMustGatherTag   = "E2E_NROP_MUSTGATHER_TAG"

	defaultMustGatherImage = "quay.io/openshift-kni/numaresources-must-gather"
	defaultMustGatherTag   = "4.18.999-snapshot"

	nroSchedTimeout = 5 * time.Minute
)

var (
	deployment deploy.Deployer

	nroSchedObj *nropv1.NUMAResourcesScheduler

	mustGatherImage string
	mustGatherTag   string
)

func TestMustGather(t *testing.T) {
	gomega.RegisterFailHandler(ginkgo.Fail)

	ginkgo.RunSpecs(t, "NROP must-gather test")
}

var _ = ginkgo.BeforeSuite(func() {
	if configuration.Plat != platform.OpenShift {
		ginkgo.Skip(fmt.Sprintf("running on %q platform but must-gather is only supported on %q platform", configuration.Plat, platform.OpenShift))
	}

	mustGatherImage = getStringValueFromEnv(envVarMustGatherImage, defaultMustGatherImage)
	mustGatherTag = getStringValueFromEnv(envVarMustGatherTag, defaultMustGatherTag)
	ginkgo.By(fmt.Sprintf("Using must-gather image %q tag %q", mustGatherImage, mustGatherTag))

	ctx := context.Background()

	if _, ok := os.LookupEnv("E2E_NROP_INFRA_SETUP_SKIP"); ok {
		ginkgo.By("Fetching up cluster data")

		// assume cluster is set up correctly, so just fetch what we have already;
		// fail loudly if we can't get, this means the assumption was wrong
		nroSchedObj = &nropv1.NUMAResourcesScheduler{}
		gomega.Expect(e2eclient.Client.Get(ctx, objects.NROSchedObjectKey(), nroSchedObj)).To(gomega.Succeed())
		return
	}

	ginkgo.By("Setting up the cluster")

	deployment = deploy.NewForPlatform(configuration.Plat)
	_ = deployment.Deploy(ctx, configuration.MachineConfigPoolUpdateTimeout) // we don't care about the nrop instance

	if !e2esched.IsSchedulerImageValidationEnabled() {
		// for e2e verification we disable the image validation because handling pulling images in the CI from the
		// production registry is troublesome, and so is handling changing the digests on each branch. Testing e2e
		// for the image validation will be handled in a separate test.
		ginkgo.By("identify the source of operator installation and disable scheduler image validation")
		var err error
		restoreFunc, err := e2eenvvar.SetOperatorEnvVar(ctx, e2eclient.Client, intsched.SchedulerImageValidationEnvVar, "false")
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
		ginkgo.DeferCleanup(func(cleanupCtx context.Context) {
			ginkgo.By("restoring scheduler image validation settings")
			gomega.Expect(restoreFunc(cleanupCtx)).To(gomega.Succeed())
		})
	}

	nroSchedObj = deploy.DeployNROScheduler(ctx, nroSchedTimeout)

})

var _ = ginkgo.AfterSuite(func() {
	// TODO: unify and generalize
	if _, ok := os.LookupEnv("E2E_NROP_INFRA_TEARDOWN_SKIP"); ok {
		return
	}
	ginkgo.By("tearing down the cluster")
	ctx := context.Background()
	deploy.TeardownNROScheduler(ctx, nroSchedObj, nroSchedTimeout)
	deployment.Teardown(ctx, 5*time.Minute)
})

func getStringValueFromEnv(envVar, fallback string) string {
	val, ok := os.LookupEnv(envVar)
	if !ok {
		return fallback
	}
	return val
}
