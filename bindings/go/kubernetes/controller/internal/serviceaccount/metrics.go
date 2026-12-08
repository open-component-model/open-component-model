package serviceaccount

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
	authorizationv1 "k8s.io/api/authorization/v1"
)

const (
	metricsNamespace = "ocm_system"
	metricsSubsystem = "ocm_k8s_toolkit"

	resultAllowed = "allowed"
	resultDenied  = "denied"
	resultError   = "error"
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

// reviewResult returns the result label of a review. A review that failed or could not be evaluated is no denial.
func reviewResult(review *authorizationv1.SubjectAccessReview, err error) string {
	switch {
	case err != nil:
		return resultError
	case review.Status.Allowed:
		return resultAllowed
	case review.Status.EvaluationError != "":
		return resultError
	default:
		return resultDenied
	}
}

func (a *Authorizer) observe(ref reference, result string, start time.Time) {
	reviewDuration.WithLabelValues(a.name, ref.verb, ref.resource.String(), result).Observe(time.Since(start).Seconds())
}
