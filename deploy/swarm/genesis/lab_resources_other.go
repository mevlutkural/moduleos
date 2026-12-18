//go:build !linux

package genesis

import (
	"context"
	"errors"
)

func readNativeResources(context.Context, int, string) (*CampaignResources, error) {
	return nil, errors.New("resource_native_linux_required")
}
