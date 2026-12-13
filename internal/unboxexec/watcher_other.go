//go:build !darwin && !linux

package unboxexec

import (
	"context"
	"time"
)

func newDirWatcher(ctx context.Context, dir string, fallbackInterval time.Duration) *dirWatcher {
	return newTickerDirWatcher(ctx, fallbackInterval)
}
