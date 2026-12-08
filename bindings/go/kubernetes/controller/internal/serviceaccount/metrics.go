package serviceaccount

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

const (
	metricsNamespace = "ocm_system"
	metricsSubsystem = "ocm_k8s_toolkit"
)

// reviewDuration tracks the duration of SubjectAccessReviews. Its count is the rate of reviews, which are not cached.
// The namespace and name of the reviewed object are deliberately not labels: series are never deleted, so every
// referenced object would add a histogram for the lifetime of the process.
var reviewDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
	Namespace: metricsNamespace,
	Subsystem: metricsSubsystem,
	Name:      "access_review_duration_seconds",
	Help:      "Duration of SubjectAccessReviews for OCM configuration and drift watches in seconds.",
	Buckets:   []float64{.001, .005, .01, .025, .05, .1, .25, .5, 1},
}, []string{"controller", "verb", "resource", "result"})

// MustRegisterMetrics registers the metrics of this package with registerer and panics if that fails.
func MustRegisterMetrics(registerer prometheus.Registerer) {
	registerer.MustRegister(reviewDuration)
}

// observe measures a review of ref that started at start and ended with result.
func (a *Authorizer) observe(ref reference, result reviewResult, start time.Time) {
	reviewDuration.WithLabelValues(a.name, ref.verb, ref.resource.String(), string(result)).Observe(time.Since(start).Seconds())
}
