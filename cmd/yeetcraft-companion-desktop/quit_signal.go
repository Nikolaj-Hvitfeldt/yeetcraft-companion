//go:build windows

package main

import (
	"errors"
	"sync"
	"time"

	winapi "golang.org/x/sys/windows"
)

// quitEventName is a per-session named event the running app waits on. The
// installer and uninstaller run `yeetcraft-companion-desktop.exe --quit`,
// which sets it, so the app shuts down cleanly (closing the database) before
// its files are replaced. Closing the window cannot do this: it only hides
// the app to the tray.
const quitEventName = `Local\YeetcraftCompanion.Quit`

// listenForQuit calls onQuit when another process signals quitEventName.
func listenForQuit(onQuit func()) (stop func(), err error) {
	name, _ := winapi.UTF16PtrFromString(quitEventName)
	ev, err := winapi.CreateEvent(nil, 0, 0, name)
	if err != nil {
		return nil, err
	}
	stopEv, err := winapi.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		winapi.CloseHandle(ev)
		return nil, err
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		r, _ := winapi.WaitForMultipleObjects([]winapi.Handle{ev, stopEv}, false, winapi.INFINITE)
		if r == winapi.WAIT_OBJECT_0 {
			// Keep ev open until the process exits: signalQuit waits for
			// the event to disappear, so the installer only proceeds once
			// this process (and its file locks) is gone. onQuit runs on its
			// own goroutine because shutdown calls stop, which waits for
			// this one.
			go onQuit()
			return
		}
		winapi.CloseHandle(ev)
	}()
	// stopEv belongs to stop alone: it is closed only after the goroutine
	// has finished, so SetEvent never touches a closed (possibly reused)
	// handle, whichever way the goroutine ended.
	var once sync.Once
	return func() {
		once.Do(func() {
			winapi.SetEvent(stopEv)
			<-done
			winapi.CloseHandle(stopEv)
		})
	}, nil
}

// signalQuit asks a running instance to quit and waits (up to 20 s) until it
// has released the event. It exits 0 when nothing is running.
func signalQuit() int {
	name, _ := winapi.UTF16PtrFromString(quitEventName)
	ev, err := winapi.OpenEvent(winapi.EVENT_MODIFY_STATE, false, name)
	if err != nil {
		if errors.Is(err, winapi.ERROR_FILE_NOT_FOUND) {
			return 0
		}
		return 1
	}
	winapi.SetEvent(ev)
	winapi.CloseHandle(ev)
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		time.Sleep(200 * time.Millisecond)
		probe, err := winapi.OpenEvent(winapi.SYNCHRONIZE, false, name)
		if err != nil {
			return 0 // the running instance is gone
		}
		winapi.CloseHandle(probe)
	}
	return 2
}
