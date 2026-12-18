//go:build !linux

package genesis

import (
	"context"
	"errors"
)

func nativeUnsupported() error                                { return errors.New("native_linux_required") }
func nativeUnitsReady(context.Context) error                  { return nativeUnsupported() }
func nativeUnitActive(context.Context, string) string         { return "unknown" }
func nativeUnitCommand(context.Context, string, string) error { return nativeUnsupported() }
func nativeBoot() (string, error)                             { return "", nativeUnsupported() }
func nativeKernelArch() (string, error)                       { return "", nativeUnsupported() }
func nativeSameSocket(string, string) bool                    { return false }
func nativeSocketGroup(string) error                          { return nativeUnsupported() }
func nativeDiskBound(string, string, int64) error             { return nativeUnsupported() }
func nativePressureCreate(string, string) (nativeFileIdentity, error) {
	return nativeFileIdentity{}, nativeUnsupported()
}
func nativePressureFill(context.Context, string, string, nativeFileIdentity, int64) error {
	return nativeUnsupported()
}
func nativePressureExists(string, string, nativeFileIdentity) bool  { return false }
func nativePressureRemove(string, string, nativeFileIdentity) error { return nativeUnsupported() }
func nativePressureCleared(string, string) bool                     { return false }
