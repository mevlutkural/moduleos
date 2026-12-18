//go:build !darwin && !linux

package genesis

import (
	"errors"
	"os"
)

func openExecutable() (*os.File, error) { return nil, errors.New("executable_unknown") }
