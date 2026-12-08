//go:build !linux || !cgo

package spindle

func newDefaultClock() (Clock, error) {
	return nil, ErrClockUnavailable
}
