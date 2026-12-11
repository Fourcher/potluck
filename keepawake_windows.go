//go:build windows

package main

import (
	"runtime"
	"sync"

	"golang.org/x/sys/windows"
)

const (
	esContinuous     = 0x80000000
	esSystemRequired = 0x00000001
)

var awake struct {
	once sync.Once
	ch   chan bool
}

// keepAwake on Windows: SetThreadExecutionState keeps the computer from sleeping by itself
// (the screen may still turn off). Windows ties the request to the thread that made it, so
// one thread that never changes makes every call.
func keepAwake(on bool) {
	awake.once.Do(func() {
		awake.ch = make(chan bool, 1)
		go func() {
			runtime.LockOSThread()
			proc := windows.NewLazySystemDLL("kernel32.dll").NewProc("SetThreadExecutionState")
			if proc.Find() != nil {
				for range awake.ch {
				}
				return
			}
			cur := false
			for want := range awake.ch {
				if want == cur {
					continue
				}
				flags := uintptr(esContinuous)
				if want {
					flags |= esSystemRequired
				}
				r, _, _ := proc.Call(flags)
				if r != 0 {
					cur = want
				}
			}
		}()
	})
	// Only the latest wish matters: replace one still waiting.
	select {
	case awake.ch <- on:
	default:
		select {
		case <-awake.ch:
		default:
		}
		select {
		case awake.ch <- on:
		default:
		}
	}
}
