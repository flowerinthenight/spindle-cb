//go:build linux && cgo

package spindle

import (
	"fmt"

	"github.com/flowerinthenight/clockbound-ffi-go"
)

type clockBoundAdapter struct {
	cb *clockbound.Client
}

func newDefaultClock() (Clock, error) {
	cb, err := clockbound.New()
	if err != nil {
		return nil, fmt.Errorf("spindle: clockbound open failed: %w", err)
	}
	return &clockBoundAdapter{cb: cb}, nil
}

func (a *clockBoundAdapter) Now() (ClockReading, error) {
	now, err := a.cb.Now()
	if err != nil {
		return ClockReading{}, err
	}
	var st ClockStatus
	switch now.Status {
	case clockbound.ClockStatusSynchronized:
		st = ClockStatusSynchronized
	case clockbound.ClockStatusFreeRunning:
		st = ClockStatusFreeRunning
	case clockbound.ClockStatusDisrupted:
		st = ClockStatusDisrupted
	default:
		st = ClockStatusUnknown
	}
	return ClockReading{
		Earliest: now.Earliest,
		Latest:   now.Latest,
		Status:   st,
	}, nil
}

func (a *clockBoundAdapter) Close() {
	if a.cb != nil {
		_ = a.cb.Close()
	}
}
