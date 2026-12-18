//go:build !linux && !darwin

package genesis

import "errors"

func witnessLock(string) (func() error, error) {
	return nil, errors.New("witness_platform_unsupported")
}
