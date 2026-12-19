package chat

import (
	"testing"
)

func TestSendDelayBounds(t *testing.T) {
	s := NewService(nil, nil, nil)
	for i := 0; i < 50; i++ {
		d := s.sendDelay()
		if d < MinSendDelay || d >= MaxSendDelay {
			t.Fatalf("delay %v out of [%v, %v)", d, MinSendDelay, MaxSendDelay)
		}
	}
}
