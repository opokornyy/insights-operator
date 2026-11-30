package util

import (
	"context"
	"fmt"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/retry"
)

// RuntimeExtractorDaemonSetName is the name of the DaemonSet the runtime
// extractor controller manages
const RuntimeExtractorDaemonSetName = "insights-runtime-extractor"

// GetRuntimeExtractorDaemonSet returns the insights-runtime-extractor
// DaemonSet, or nil if it does not currently exist.
func GetRuntimeExtractorDaemonSet(
	ctx context.Context, kubeClient kubernetes.Interface,
) (*appsv1.DaemonSet, error) {
	ds, err := kubeClient.AppsV1().DaemonSets(InsightsNamespace).Get(ctx, RuntimeExtractorDaemonSetName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf(
			"failed to get DaemonSet %s/%s: %w", InsightsNamespace, RuntimeExtractorDaemonSetName, err,
		)
	}
	return ds, nil
}

// WaitForRuntimeExtractorDaemonSetHealthy polls until the
// insights-runtime-extractor DaemonSet exists and all of its desired pods are
// up and ready (DesiredNumberScheduled == NumberReady, and
// DesiredNumberScheduled > 0 so a not-yet-reconciled zero-value status does
// not pass vacuously).
func WaitForRuntimeExtractorDaemonSetHealthy(
	ctx context.Context, kubeClient kubernetes.Interface, timeout time.Duration,
) (*appsv1.DaemonSet, error) {
	var latest *appsv1.DaemonSet

	pollErr := wait.PollUntilContextTimeout(ctx, 5*time.Second, timeout, true, func(ctx context.Context) (bool, error) {
		callCtx, cancel := apiCallCtx(ctx)
		defer cancel()
		ds, err := GetRuntimeExtractorDaemonSet(callCtx, kubeClient)
		if err != nil {
			return false, err
		}
		if ds == nil {
			return false, nil
		}
		latest = ds

		return ds.Status.DesiredNumberScheduled > 0 &&
			ds.Status.DesiredNumberScheduled == ds.Status.NumberReady, nil
	})
	if pollErr != nil {
		if wait.Interrupted(pollErr) {
			return latest, fmt.Errorf(
				"timed out waiting for DaemonSet %s/%s to become healthy, last status: %#v",
				InsightsNamespace, RuntimeExtractorDaemonSetName, statusOf(latest),
			)
		}
		return latest, pollErr
	}

	return latest, nil
}

// WaitForRuntimeExtractorDaemonSetDeleted polls until the
// insights-runtime-extractor DaemonSet no longer exists.
func WaitForRuntimeExtractorDaemonSetDeleted(
	ctx context.Context, kubeClient kubernetes.Interface, timeout time.Duration,
) error {
	pollErr := wait.PollUntilContextTimeout(ctx, 5*time.Second, timeout, true, func(ctx context.Context) (bool, error) {
		callCtx, cancel := apiCallCtx(ctx)
		defer cancel()
		ds, err := GetRuntimeExtractorDaemonSet(callCtx, kubeClient)
		if err != nil {
			return false, err
		}
		return ds == nil, nil
	})
	if pollErr != nil && wait.Interrupted(pollErr) {
		return fmt.Errorf(
			"timed out waiting for DaemonSet %s/%s to be deleted", InsightsNamespace, RuntimeExtractorDaemonSetName,
		)
	}
	return pollErr
}

// ConsistentlyNoRuntimeExtractorDaemonSet polls until timeout, failing fast
// with an error as soon as the insights-runtime-extractor DaemonSet is
// observed to exist. A nil return means it stayed absent for the whole
// duration.
func ConsistentlyNoRuntimeExtractorDaemonSet(
	ctx context.Context, kubeClient kubernetes.Interface, duration time.Duration,
) error {
	var observeErr error

	pollErr := wait.PollUntilContextTimeout(ctx, 5*time.Second, duration, true, func(ctx context.Context) (bool, error) {
		callCtx, cancel := apiCallCtx(ctx)
		defer cancel()
		ds, err := GetRuntimeExtractorDaemonSet(callCtx, kubeClient)
		if err != nil {
			observeErr = fmt.Errorf("failed to check for the %s DaemonSet: %w", RuntimeExtractorDaemonSetName, err)
			return false, observeErr
		}
		if ds != nil {
			observeErr = fmt.Errorf("expected no %s DaemonSet to exist, but found one", RuntimeExtractorDaemonSetName)
			return false, observeErr
		}
		return false, nil
	})
	if observeErr != nil {
		return observeErr
	}
	if pollErr != nil && !wait.Interrupted(pollErr) {
		return pollErr
	}
	return nil
}

func statusOf(ds *appsv1.DaemonSet) *appsv1.DaemonSetStatus {
	if ds == nil {
		return nil
	}
	return &ds.Status
}

// RuntimeExtractorExtractorContainerName is the name of the "extractor"
// container in the insights-runtime-extractor DaemonSet's pod template,
// used as a stable target for drift-detection tests since its image is
// set by the operator from the RELATED_IMAGE_INSIGHTS_RUNTIME_EXTRACTOR
// env var rather than a fixed literal.
const RuntimeExtractorExtractorContainerName = "extractor"

// GetRuntimeExtractorContainerImage returns the image set on the named
// container in the insights-runtime-extractor DaemonSet's pod template, or an
// error if the DaemonSet or container is not found.
func GetRuntimeExtractorContainerImage(ds *appsv1.DaemonSet, containerName string) (string, error) {
	for _, c := range ds.Spec.Template.Spec.Containers {
		if c.Name == containerName {
			return c.Image, nil
		}
	}
	return "", fmt.Errorf("container %q not found in DaemonSet %s/%s", containerName, ds.Namespace, ds.Name)
}

// SetRuntimeExtractorContainerImage patches the named container's image on
// the live insights-runtime-extractor DaemonSet directly, simulating an
// external user mutating it by hand. This is expected to be transient: the
// controller's drift-detection informer should notice the resulting Generation
// bump and revert it.
//
// The DaemonSet is under active reconciliation by the operator, whose apply
// path rewrites it unconditionally, so a plain Get-then-Update races with it
// and can fail with a 409 that has nothing to do with the behavior under
// test. Each attempt therefore re-fetches the object.
func SetRuntimeExtractorContainerImage(
	ctx context.Context, kubeClient kubernetes.Interface, containerName, image string,
) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		ds, err := GetRuntimeExtractorDaemonSet(ctx, kubeClient)
		if err != nil {
			return err
		}
		if ds == nil {
			return fmt.Errorf("DaemonSet %s/%s does not exist", InsightsNamespace, RuntimeExtractorDaemonSetName)
		}

		found := false
		for i := range ds.Spec.Template.Spec.Containers {
			if ds.Spec.Template.Spec.Containers[i].Name == containerName {
				ds.Spec.Template.Spec.Containers[i].Image = image
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("container %q not found in DaemonSet %s/%s",
				containerName, InsightsNamespace, RuntimeExtractorDaemonSetName)
		}

		// The conflict error is returned unwrapped so RetryOnConflict can
		// recognize it; anything else is wrapped for a usable failure message.
		_, err = kubeClient.AppsV1().DaemonSets(InsightsNamespace).Update(ctx, ds, metav1.UpdateOptions{})
		if err != nil && !apierrors.IsConflict(err) {
			return fmt.Errorf("failed to update DaemonSet %s/%s: %w",
				InsightsNamespace, RuntimeExtractorDaemonSetName, err)
		}
		return err
	})
}

// WaitForRuntimeExtractorContainerImage polls until the named container's
// image on the live DaemonSet equals wantImage, e.g. after an external
// mutation is expected to be reverted by the controller's drift detection.
func WaitForRuntimeExtractorContainerImage(
	ctx context.Context, kubeClient kubernetes.Interface, containerName, wantImage string, timeout time.Duration,
) error {
	var lastImage string

	pollErr := wait.PollUntilContextTimeout(ctx, 5*time.Second, timeout, true, func(ctx context.Context) (bool, error) {
		callCtx, cancel := apiCallCtx(ctx)
		defer cancel()
		ds, err := GetRuntimeExtractorDaemonSet(callCtx, kubeClient)
		if err != nil {
			return false, err
		}
		if ds == nil {
			return false, nil
		}

		image, err := GetRuntimeExtractorContainerImage(ds, containerName)
		if err != nil {
			return false, err
		}
		lastImage = image

		return image == wantImage, nil
	})
	if pollErr != nil && wait.Interrupted(pollErr) {
		return fmt.Errorf(
			"timed out waiting for container %q's image to be reverted to %q, last observed: %q",
			containerName, wantImage, lastImage,
		)
	}
	return pollErr
}
