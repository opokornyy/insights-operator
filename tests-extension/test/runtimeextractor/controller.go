// Package runtimeextractor contains integration tests for the lifecycle
// management of the insights-runtime-extractor DaemonSet by insights-operator's
// runtime extractor controller. These tests only cover that the operator creates,
// tears down, and recreates the DaemonSet in response to configuration changes
package runtimeextractor

import (
	"context"
	"time"

	g "github.com/onsi/ginkgo/v2"
	o "github.com/onsi/gomega"

	testutil "github.com/openshift/insights-operator/tests-extension/test/util"
)

const (
	daemonSetHealthyTimeout = 5 * time.Minute
	daemonSetDeletedTimeout = 2 * time.Minute
	// daemonSetAbsentHoldDuration is how long the test keeps checking that the
	// DaemonSet stays deleted while the runtime extractor remains disabled.
	daemonSetAbsentHoldDuration = 1 * time.Minute
	// driftRevertTimeout bounds how long a test waits for the controller's
	// drift-detection informer to notice and revert an externally made change to
	// the DaemonSet.
	driftRevertTimeout = 2 * time.Minute
)

var _ = g.Describe("[sig-insights][Feature:RuntimeExtractor] runtime extractor controller lifecycle", func() {
	g.It("deploys a healthy insights-runtime-extractor DaemonSet by default", func() {
		ctx := context.Background()
		clients := testutil.Get()

		_, err := testutil.WaitForRuntimeExtractorDaemonSetHealthy(ctx, clients.Kube, daemonSetHealthyTimeout)
		o.Expect(err).NotTo(o.HaveOccurred(),
			"expected the %s DaemonSet to exist and be healthy by default", testutil.RuntimeExtractorDaemonSetName)
	})

	g.It("tears down the insights-runtime-extractor DaemonSet when dataReporting.disableRuntimeExtractor is set, and recreates it when unset", func() {
		ctx := context.Background()
		clients := testutil.Get()

		// Confirm the runtime extractor is enabled
		_, err := testutil.WaitForRuntimeExtractorDaemonSetHealthy(ctx, clients.Kube, daemonSetHealthyTimeout)
		o.Expect(err).NotTo(o.HaveOccurred(),
			"expected the %s DaemonSet to be healthy before disabling it", testutil.RuntimeExtractorDaemonSetName)

		// The cleanup is registered before the error is asserted on: a failed
		// write may still have landed on the server, and leaving
		// disableRuntimeExtractor set in the cluster-wide ConfigMap would
		// disable the extractor for every spec that runs after this one.
		// RestoreConfigMap tolerates a nil original.
		original, err := testutil.SetDisableRuntimeExtractor(ctx, clients.Kube, "true")
		g.DeferCleanup(func(ctx context.Context) {
			o.Expect(testutil.RestoreConfigMap(ctx, clients.Kube, original)).To(o.Succeed())
		})
		o.Expect(err).NotTo(o.HaveOccurred())

		err = testutil.WaitForRuntimeExtractorDaemonSetDeleted(ctx, clients.Kube, daemonSetDeletedTimeout)
		o.Expect(err).NotTo(o.HaveOccurred(),
			"expected disableRuntimeExtractor=true to fully delete the %s DaemonSet, not just scale it down",
			testutil.RuntimeExtractorDaemonSetName)

		err = testutil.ConsistentlyNoRuntimeExtractorDaemonSet(ctx, clients.Kube, daemonSetAbsentHoldDuration)
		o.Expect(err).NotTo(o.HaveOccurred(),
			"expected the %s DaemonSet to stay absent while disabled", testutil.RuntimeExtractorDaemonSetName)

		_, err = testutil.SetDisableRuntimeExtractor(ctx, clients.Kube, "false")
		o.Expect(err).NotTo(o.HaveOccurred())

		_, err = testutil.WaitForRuntimeExtractorDaemonSetHealthy(ctx, clients.Kube, daemonSetHealthyTimeout)
		o.Expect(err).NotTo(o.HaveOccurred(),
			"expected the %s DaemonSet to be recreated and become healthy after re-enabling it",
			testutil.RuntimeExtractorDaemonSetName)
	})

	g.It("reverts an externally changed container image on the insights-runtime-extractor DaemonSet", func() {
		ctx := context.Background()
		clients := testutil.Get()

		ds, err := testutil.WaitForRuntimeExtractorDaemonSetHealthy(ctx, clients.Kube, daemonSetHealthyTimeout)
		o.Expect(err).NotTo(o.HaveOccurred(),
			"expected the %s DaemonSet to be healthy before mutating it", testutil.RuntimeExtractorDaemonSetName)

		// originalImage is whatever the operator actually set, not a hardcoded literal
		originalImage, err := testutil.GetRuntimeExtractorContainerImage(ds, testutil.RuntimeExtractorExtractorContainerName)
		o.Expect(err).NotTo(o.HaveOccurred())

		const fakeImage = "example.com/tampered/insights-runtime-extractor:test"
		o.Expect(fakeImage).NotTo(o.Equal(originalImage), "test image must differ from the live one to prove a revert happened")

		// Set the correct runtime-extractor image back. Registered before
		// the write below, and before its error is checked, because a write
		// the client reports as failed may still have landed server-side.
		g.DeferCleanup(func(ctx context.Context) {
			o.Expect(testutil.SetRuntimeExtractorContainerImage(
				ctx, clients.Kube, testutil.RuntimeExtractorExtractorContainerName, originalImage,
			)).To(o.Succeed())
			// Wait for health before returning, so a later spec does not
			// inherit a DaemonSet whose pods are still rolling out.
			_, err := testutil.WaitForRuntimeExtractorDaemonSetHealthy(ctx, clients.Kube, daemonSetHealthyTimeout)
			o.Expect(err).NotTo(o.HaveOccurred())
		})

		err = testutil.SetRuntimeExtractorContainerImage(ctx, clients.Kube, testutil.RuntimeExtractorExtractorContainerName, fakeImage)
		o.Expect(err).NotTo(o.HaveOccurred())

		err = testutil.WaitForRuntimeExtractorContainerImage(
			ctx, clients.Kube, testutil.RuntimeExtractorExtractorContainerName, originalImage, driftRevertTimeout,
		)
		o.Expect(err).NotTo(o.HaveOccurred(),
			"expected the operator to revert the externally set image back to %q", originalImage)

		_, err = testutil.WaitForRuntimeExtractorDaemonSetHealthy(ctx, clients.Kube, daemonSetHealthyTimeout)
		o.Expect(err).NotTo(o.HaveOccurred(),
			"expected the %s DaemonSet to become healthy again after the revert", testutil.RuntimeExtractorDaemonSetName)
	})
})
