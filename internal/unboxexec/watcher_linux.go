//go:build linux

package unboxexec

import (
	"context"
	"os"
	"sync"
	"syscall"
	"time"
)

func newDirWatcher(ctx context.Context, dir string, fallbackInterval time.Duration) *dirWatcher {
	if fallbackInterval <= 0 {
		fallbackInterval = 100 * time.Millisecond
	}

	fd, err := syscall.InotifyInit1(syscall.IN_CLOEXEC | syscall.IN_NONBLOCK)
	if err != nil {
		return newTickerDirWatcher(ctx, fallbackInterval)
	}

	const mask = syscall.IN_CREATE | syscall.IN_MOVED_TO | syscall.IN_MODIFY |
		syscall.IN_CLOSE_WRITE | syscall.IN_ATTRIB | syscall.IN_DELETE
	if _, err := syscall.InotifyAddWatch(fd, dir, mask); err != nil {
		_ = syscall.Close(fd)
		return newTickerDirWatcher(ctx, fallbackInterval)
	}

	inotifyFile := os.NewFile(uintptr(fd), "enclave-inotify")
	if inotifyFile == nil {
		_ = syscall.Close(fd)
		return newTickerDirWatcher(ctx, fallbackInterval)
	}

	notifyCh := make(chan struct{}, 1)
	stopCh := make(chan struct{})
	var stopOnce sync.Once
	stopFn := func() {
		stopOnce.Do(func() {
			close(stopCh)
			_ = inotifyFile.Close()
		})
	}

	notifyCh <- struct{}{}

	go func() {
		select {
		case <-ctx.Done():
			stopFn()
		case <-stopCh:
		}
	}()

	// Event reader backed by Go's runtime epoll poller.
	go func() {
		defer stopFn()
		var buf [4096]byte
		for {
			_, err := inotifyFile.Read(buf[:])
			if err != nil {
				return
			}
			select {
			case <-stopCh:
				return
			default:
			}
			select {
			case notifyCh <- struct{}{}:
			default:
			}
		}
	}()

	// Safety fallback ticker in case a virtual/bind filesystem coalesces or drops inotify events.
	go func() {
		ticker := time.NewTicker(fallbackInterval)
		defer ticker.Stop()
		for {
			select {
			case <-stopCh:
				return
			case <-ticker.C:
				select {
				case notifyCh <- struct{}{}:
				default:
				}
			}
		}
	}()

	return &dirWatcher{
		ch:   notifyCh,
		stop: stopFn,
	}
}
