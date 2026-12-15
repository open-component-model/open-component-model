package test

import (
	"context"
	"slices"
	"sync"

	. "github.com/onsi/ginkgo/v2"

	"k8s.io/client-go/tools/record"
)

// EventLog keeps the events emitted through the recorder of RecordEvents.
type EventLog struct {
	mu     sync.Mutex
	events []string
}

// All returns the events emitted so far as "<type> <reason> <message> involvedObject{...}". The involved object carries
// only its kind, so match on a name in the message that is unique to the spec.
func (l *EventLog) All() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.events)
}

// RecordEvents returns an event recorder for a test suite and the log of the events emitted through it until ctx is
// done.
func RecordEvents(ctx context.Context) (record.EventRecorder, *EventLog) {
	events := make(chan string)
	log := &EventLog{}

	go func() {
		for {
			select {
			case event := <-events:
				GinkgoLogr.Info("Event received", "event", event)
				log.mu.Lock()
				log.events = append(log.events, event)
				log.mu.Unlock()
			case <-ctx.Done():
				return
			}
		}
	}()

	return &record.FakeRecorder{Events: events, IncludeObject: true}, log
}
