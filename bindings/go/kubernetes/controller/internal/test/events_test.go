package test_test

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/test"
)

func TestRecordEvents_SynchronousAndConcurrentSafe(t *testing.T) {
	t.Parallel()

	recorder, log := test.RecordEvents()

	configMap := &corev1.ConfigMap{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
		ObjectMeta: metav1.ObjectMeta{Name: "cfg", Namespace: "default"},
	}

	recorder.Event(configMap, corev1.EventTypeNormal, "Created", "first")
	require.Equal(t, []string{
		"Normal Created first involvedObject{kind=ConfigMap,apiVersion=v1}",
	}, log.All())

	recorder.AnnotatedEventf(
		configMap,
		map[string]string{"k": "v"},
		corev1.EventTypeWarning,
		"Updated",
		"item %s",
		configMap.Name,
	)
	require.Len(t, log.All(), 2)
	require.Contains(t, log.All()[1], "Warning Updated item cfg involvedObject{kind=ConfigMap,apiVersion=v1} map[k:v]")

	const workers = 16
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			recorder.Eventf(configMap, corev1.EventTypeWarning, "Draining", "draining %s", configMap.Name)
		})
	}
	wg.Wait()

	require.Len(t, log.All(), 2+workers)
}
