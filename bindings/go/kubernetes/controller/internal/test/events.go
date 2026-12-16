package test

import (
	"slices"
	"sync"

	. "github.com/onsi/ginkgo/v2"

	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
)

// EventLog records events synchronously and implements record.EventRecorder.
type EventLog struct {
	mu       sync.Mutex
	recorder *record.FakeRecorder
	events   []string
}

var _ record.EventRecorder = (*EventLog)(nil)

func (l *EventLog) record(fn func(r *record.FakeRecorder)) {
	l.mu.Lock()
	defer l.mu.Unlock()

	fn(l.recorder)
	event := <-l.recorder.Events
	GinkgoLogr.Info("Event received", "event", event)
	l.events = append(l.events, event)
}

func (l *EventLog) Event(object k8sruntime.Object, eventtype, reason, message string) {
	l.record(func(r *record.FakeRecorder) {
		r.Event(object, eventtype, reason, message)
	})
}

func (l *EventLog) Eventf(object k8sruntime.Object, eventtype, reason, messageFmt string, args ...any) {
	l.record(func(r *record.FakeRecorder) {
		r.Eventf(object, eventtype, reason, messageFmt, args...)
	})
}

func (l *EventLog) AnnotatedEventf(
	object k8sruntime.Object,
	annotations map[string]string,
	eventtype, reason, messageFmt string,
	args ...any,
) {
	l.record(func(r *record.FakeRecorder) {
		r.AnnotatedEventf(object, annotations, eventtype, reason, messageFmt, args...)
	})
}

// All returns the events emitted so far as "<type> <reason> <message> involvedObject{...}".
// The involved object carries only its kind, so match on a name in the message that is unique to the spec.
func (l *EventLog) All() []string {
	l.mu.Lock()
	defer l.mu.Unlock()

	return slices.Clone(l.events)
}

// RecordEvents returns a synchronous event recorder for a test suite and the log of the events emitted through it.
func RecordEvents() (record.EventRecorder, *EventLog) {
	log := &EventLog{
		recorder: &record.FakeRecorder{Events: make(chan string, 1), IncludeObject: true},
	}

	return log, log
}
