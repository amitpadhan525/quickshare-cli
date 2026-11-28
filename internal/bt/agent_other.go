//go:build !linux

package bt

// AcquireAutoAcceptAgent is a no-op outside Linux BlueZ.
func AcquireAutoAcceptAgent() (func(), error) {
	return func() {}, nil
}
