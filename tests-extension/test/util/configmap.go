package util

import (
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/retry"
)

// InsightsConfigMapName is the name of the "insights-config" ConfigMap in
// the openshift-insights namespace
const InsightsConfigMapName = "insights-config"

// insightsConfigMapDataKey is the key under which the operator expects its
// YAML configuration inside the "insights-config" ConfigMap's Data.
const insightsConfigMapDataKey = "config.yaml"

// OriginalConfigMap captures the "insights-config" ConfigMap's state
// from before a test's mutation, so RestoreConfigMap can put it back
// exactly as found.
type OriginalConfigMap struct {
	// existed is true if "insights-config" was already present
	existed bool
	// data is the ConfigMap's Data from before mutation. Only meaningful
	// when existed is true.
	data map[string]string
}

// ShortReportingInterval is the DataReporting.Interval the tests configure
// before restarting the operator.
const ShortReportingInterval = 10 * time.Minute

// SetShortReportingInterval creates or updates the "insights-config"
// ConfigMap so the operator uses ShortReportingInterval, collapsing its
// startup delays.
//
// It returns a restore function that puts the ConfigMap back exactly as it
// was. Callers must defer that function, and must register it
// before asserting on the returned error: the write may have landed on the
// server even when it reports a failure.
func SetShortReportingInterval(
	ctx context.Context, kubeClient kubernetes.Interface,
) (restore func(ctx context.Context) error, err error) {
	cms := kubeClient.CoreV1().ConfigMaps(InsightsNamespace)

	existing, getErr := cms.Get(ctx, InsightsConfigMapName, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(getErr):
		// Nothing there before: restore means delete whatever we create.
		restore = func(ctx context.Context) error {
			delErr := cms.Delete(ctx, InsightsConfigMapName, metav1.DeleteOptions{})
			if delErr != nil && !apierrors.IsNotFound(delErr) {
				return fmt.Errorf("failed to delete ConfigMap %s/%s: %w",
					InsightsNamespace, InsightsConfigMapName, delErr)
			}
			return nil
		}
	case getErr != nil:
		return nil, fmt.Errorf("failed to get ConfigMap %s/%s: %w",
			InsightsNamespace, InsightsConfigMapName, getErr)
	default:
		// Capture the prior contents so the original config is put back
		// verbatim, including any keys this helper does not touch.
		originalData := existing.DeepCopy().Data
		restore = func(ctx context.Context) error {
			return retry.RetryOnConflict(retry.DefaultRetry, func() error {
				current, err := cms.Get(ctx, InsightsConfigMapName, metav1.GetOptions{})
				if err != nil {
					if apierrors.IsNotFound(err) {
						return nil
					}
					return err
				}
				current.Data = originalData
				_, err = cms.Update(ctx, current, metav1.UpdateOptions{})
				return err
			})
		}
	}

	// config is the serialized InsightsConfiguration (see
	// pkg/config/types.go); the operator merges non-empty values over its
	// defaults, so naming only the interval leaves everything else alone.
	config := fmt.Sprintf("dataReporting:\n  interval: %s\n", ShortReportingInterval)

	if apierrors.IsNotFound(getErr) {
		_, err = cms.Create(ctx, &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      InsightsConfigMapName,
				Namespace: InsightsNamespace,
			},
			Data: map[string]string{"config.yaml": config},
		}, metav1.CreateOptions{})
		if err != nil && !apierrors.IsAlreadyExists(err) {
			return restore, fmt.Errorf("failed to create ConfigMap %s/%s: %w",
				InsightsNamespace, InsightsConfigMapName, err)
		}
		return restore, nil
	}

	updateErr := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current, err := cms.Get(ctx, InsightsConfigMapName, metav1.GetOptions{})
		if err != nil {
			return err
		}
		if current.Data == nil {
			current.Data = map[string]string{}
		}
		current.Data["config.yaml"] = config
		_, err = cms.Update(ctx, current, metav1.UpdateOptions{})
		return err
	})

	return restore, updateErr
}

// SetDisableRuntimeExtractor fetches the "insights-config" ConfigMap,
// creating it empty first if it does not exist, sets its
// dataReporting.disableRuntimeExtractor field to the given value, and
// updates/creates it.
func SetDisableRuntimeExtractor(
	ctx context.Context, kubeClient kubernetes.Interface, disableRuntimeExtractor string,
) (*OriginalConfigMap, error) {
	var original *OriginalConfigMap
	first := true

	retryErr := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		cm, err := kubeClient.CoreV1().ConfigMaps(InsightsNamespace).Get(ctx, InsightsConfigMapName, metav1.GetOptions{})
		notFound := apierrors.IsNotFound(err)
		if err != nil && !notFound {
			return fmt.Errorf("failed to get ConfigMap %s/%s: %w", InsightsNamespace, InsightsConfigMapName, err)
		}

		if first {
			if notFound {
				original = &OriginalConfigMap{existed: false}
			} else {
				original = &OriginalConfigMap{existed: true, data: copyStringMap(cm.Data)}
			}
			first = false
		}

		configYAML := fmt.Sprintf("dataReporting:\n  disableRuntimeExtractor: %q\n", disableRuntimeExtractor)

		if notFound {
			newCM := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      InsightsConfigMapName,
					Namespace: InsightsNamespace,
				},
				Data: map[string]string{insightsConfigMapDataKey: configYAML},
			}
			_, err = kubeClient.CoreV1().ConfigMaps(InsightsNamespace).Create(ctx, newCM, metav1.CreateOptions{})
			return err
		}

		if cm.Data == nil {
			cm.Data = map[string]string{}
		}
		cm.Data[insightsConfigMapDataKey] = configYAML
		_, err = kubeClient.CoreV1().ConfigMaps(InsightsNamespace).Update(ctx, cm, metav1.UpdateOptions{})
		return err
	})

	// original is returned even on failure: a failed RetryOnConflict may still
	// have had an Update accepted server-side, so the caller needs it to clean
	// up. It is nil only if the very first Get failed with a non-NotFound
	// error, in which case nothing was written and RestoreConfigMap no-ops.
	return original, retryErr
}

// RestoreConfigMap restores the "insights-config" ConfigMap to the state
// captured by original: deleting it if it did not previously exist, or
// restoring its Data otherwise, retrying on update conflicts by re-fetching
// the current resourceVersion each attempt.
func RestoreConfigMap(ctx context.Context, kubeClient kubernetes.Interface, original *OriginalConfigMap) error {
	if original == nil {
		return nil
	}

	if !original.existed {
		err := kubeClient.CoreV1().ConfigMaps(InsightsNamespace).Delete(ctx, InsightsConfigMapName, metav1.DeleteOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed to delete ConfigMap %s/%s: %w", InsightsNamespace, InsightsConfigMapName, err)
		}
		return nil
	}

	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		cm, err := kubeClient.CoreV1().ConfigMaps(InsightsNamespace).Get(ctx, InsightsConfigMapName, metav1.GetOptions{})
		if err != nil {
			return fmt.Errorf("failed to get ConfigMap %s/%s: %w", InsightsNamespace, InsightsConfigMapName, err)
		}

		cm.Data = copyStringMap(original.data)
		_, err = kubeClient.CoreV1().ConfigMaps(InsightsNamespace).Update(ctx, cm, metav1.UpdateOptions{})
		return err
	})
}

func copyStringMap(m map[string]string) map[string]string {
	if m == nil {
		return nil
	}
	cp := make(map[string]string, len(m))
	for k, v := range m {
		cp[k] = v
	}
	return cp
}
