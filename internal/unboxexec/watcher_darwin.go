//go:build darwin

package unboxexec

import (
	"context"
	"errors"
	"os"
	"sync"
	"syscall"
	"time"
)

func newDirWatcher(ctx context.Context, dir string, fallbackInterval time.Duration) *dirWatcher {
	if fallbackInterval <= 0 {
		fallbackInterval = 100 * time.Millisecond
	}

	dirFD, err := syscall.Open(dir, syscall.O_RDONLY|syscall.O_EVTONLY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return newTickerDirWatcher(ctx, fallbackInterval)
	}

	kq, err := syscall.Kqueue()
	if err != nil {
		_ = syscall.Close(dirFD)
		return newTickerDirWatcher(ctx, fallbackInterval)
	}
	syscall.CloseOnExec(kq)

	wakeR, wakeW, err := os.Pipe()
	if err != nil {
		_ = syscall.Close(kq)
		_ = syscall.Close(dirFD)
		return newTickerDirWatcher(ctx, fallbackInterval)
	}

	wakeFD := int(wakeR.Fd())
	var changes [2]syscall.Kevent_t
	syscall.SetKevent(&changes[0], dirFD, syscall.EVFILT_VNODE, syscall.EV_ADD|syscall.EV_ENABLE|syscall.EV_CLEAR)
	changes[0].Fflags = syscall.NOTE_WRITE | syscall.NOTE_EXTEND | syscall.NOTE_RENAME | syscall.NOTE_DELETE | syscall.NOTE_ATTRIB
	syscall.SetKevent(&changes[1], wakeFD, syscall.EVFILT_READ, syscall.EV_ADD|syscall.EV_ENABLE)

	if _, err := syscall.Kevent(kq, changes[:], nil, nil); err != nil {
		_ = wakeR.Close()
		_ = wakeW.Close()
		_ = syscall.Close(kq)
		_ = syscall.Close(dirFD)
		return newTickerDirWatcher(ctx, fallbackInterval)
	}

	notifyCh := make(chan struct{}, 1)
	stopCh := make(chan struct{})
	var stopOnce sync.Once
	stopFn := func() {
		stopOnce.Do(func() {
			close(stopCh)
			_ = wakeW.Close()
		})
	}

	// Emit an initial check signal so callers never miss pre-existing entries.
	notifyCh <- struct{}{}

	go func() {
		select {
		case <-ctx.Done():
			stopFn()
		case <-stopCh:
		}
	}()

	go func() {
		defer func() {
			stopFn()
			_ = wakeR.Close()
			_ = syscall.Close(kq)
			_ = syscall.Close(dirFD)
		}()

		wakeIdent := uint64(wakeFD)
		var events [4]syscall.Kevent_t
		for {
			ts := syscall.NsecToTimespec(fallbackInterval.Nanoseconds())
			n, err := syscall.Kevent(kq, nil, events[:], &ts)
			if err != nil {
				if errors.Is(err, syscall.EINTR) {
					continue
				}
				return
			}

			for i := 0; i < n; i++ {
				if events[i].Ident == wakeIdent {
					return
				}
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

	return &dirWatcher{
		ch:   notifyCh,
		stop: stopFn,
	}
}
