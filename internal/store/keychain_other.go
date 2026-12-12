//go:build !darwin || !cgo

package store

import "github.com/mbriggs/fleet/internal/fleet"

const keychainSupported = false

func keychainSet(_, _ string, _ []byte) error {
	return fleet.ConfigErr("Keychain sync is only supported on macOS")
}

func keychainGet(_, _, _ string) ([]byte, error) {
	return nil, fleet.ConfigErr("Keychain fallback is only supported on macOS")
}

func keychainDelete(_, _ string) {}
