package message

import (
	"time"

	"github.com/charmbracelet/crush/internal/pubsub"
)

// The external tests use the same narrow implementation seam as the
// package's internal tests.
type ServiceForTest = service

const DeletingForTest = deleting

func WithClockForTest(now func() time.Time) ServiceOption {
	return func(s *service) { s.now = now }
}

func IsDeletingForTest(svc Service, id string) bool {
	impl := svc.(*service)
	impl.mu.Lock()
	defer impl.mu.Unlock()
	p, ok := impl.pending[id]
	return ok && p.deletion() == deleting
}

func IsFlushingForTest(svc Service, id string) bool {
	impl := svc.(*service)
	impl.mu.Lock()
	defer impl.mu.Unlock()
	return impl.pending[id].flushDone != nil
}

// SwapBrokerForTest replaces the service's embedded event broker with a
// tiny-buffered one and shortens the must-deliver timeout, so tests can
// saturate the publish path without long waits. Shuts down the original
// broker first and returns the replacement so tests can read its drop
// counters. Only compiled into test binaries.
func SwapBrokerForTest(svc Service, buffer int, mustDeliverTimeout time.Duration) *pubsub.Broker[Message] {
	impl := svc.(*service)
	impl.Shutdown()
	impl.Broker = pubsub.NewBrokerWithOptions[Message](buffer)
	impl.SetMustDeliverTimeout(mustDeliverTimeout)
	return impl.Broker
}

// PendingStateForTest exposes the coalescing bookkeeping retained for a
// message after a flush, so tests can assert that flushed pending state
// holds bookkeeping only and never the message payload. Only compiled
// into test binaries.
func PendingStateForTest(svc Service, id string) (exists, dirty, hasFlushed bool, partsLen int, toolCallsFinished []bool) {
	impl := svc.(*service)
	impl.mu.Lock()
	defer impl.mu.Unlock()
	p := impl.pending[id]
	if p == nil {
		return false, false, false, 0, nil
	}
	return true, p.dirty, p.hasFlushed, len(p.latest.Parts), p.baseline.toolCallsFinished
}
