//go:build !darwin && !linux

package llmserver

import "errors"

// SystemRAMGB is not supported on this platform; callers should skip RAM checks.
func SystemRAMGB() (int, error) {
	return 0, errors.New("RAM check not supported on this platform")
}
