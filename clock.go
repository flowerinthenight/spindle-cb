package spindle

import (
	"errors"
	"time"
)

var (
	// ErrClockUnsynchronized is returned when ClockBound is not in the SYNCHRONIZED state
	// or returns malformed bounds.
	ErrClockUnsynchronized = errors.New("spindle: clockbound clock is not synchronized")

	// ErrClockUnavailable is returned when no ClockBound client is available (for example,
	// on non-Linux or CGO-disabled builds when WithClock is not provided).
	ErrClockUnavailable = errors.New("spindle: clockbound requires linux with cgo or WithClock")
)

// ClockStatus mirrors AWS ClockBound's clock synchronization status.
type ClockStatus int

const (
	ClockStatusUnknown ClockStatus = iota
	ClockStatusSynchronized
	ClockStatusFreeRunning
	ClockStatusDisrupted
)

func (s ClockStatus) String() string {
	switch s {
	case ClockStatusSynchronized:
		return "SYNCHRONIZED"
	case ClockStatusFreeRunning:
		return "FREE_RUNNING"
	case ClockStatusDisrupted:
		return "DISRUPTED"
	default:
		return "UNKNOWN"
	}
}

// ClockReading represents a bounded timestamp interval [Earliest, Latest]
// bracketing true physical time.
type ClockReading struct {
	Earliest time.Time
	Latest   time.Time
	Status   ClockStatus
}

// Clock provides bounded physical timestamps from ClockBound (or a test double).
type Clock interface {
	Now() (ClockReading, error)
	Close()
}
