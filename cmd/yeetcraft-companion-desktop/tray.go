//go:build windows

package main

import (
	"context"
	"os"
	"runtime"
	"strconv"
	"sync"
	"time"

	"fyne.io/systray"

	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/appservice"
)

// trayRefresh is how often the tray re-reads status from SQLite.
const trayRefresh = 3 * time.Second

// tray is the notification-area icon: status, pause/resume, retry now, open
// Yeetcraft, and quit. Wails v2 has no tray API, so it runs fyne.io/systray on
// its own OS thread with its own message loop.
type tray struct {
	app     *App
	kick    chan struct{}
	once    sync.Once
	stopped chan struct{}

	status, sync_, review    *systray.MenuItem
	open, pause, retry, site *systray.MenuItem
	quit                     *systray.MenuItem
	paused                   bool
	lastIcon                 string
}

func startTray(app *App) *tray {
	t := &tray{app: app, kick: make(chan struct{}, 1), stopped: make(chan struct{})}
	go func() {
		// The tray window and its message loop must share one OS thread.
		runtime.LockOSThread()
		systray.Run(t.onReady, func() { close(t.stopped) })
	}()
	return t
}

func (t *tray) onReady() {
	systray.SetIcon(trayIcon(appservice.LevelIdle))
	systray.SetTooltip(appTitle)
	systray.SetOnTapped(t.app.ShowWindow)

	t.status = systray.AddMenuItem("Capture: starting", "Capture health")
	t.status.Disable()
	t.sync_ = systray.AddMenuItem("Sync: starting", "Sync health")
	t.sync_.Disable()
	t.review = systray.AddMenuItem("Review: –", "Items waiting for a person")
	t.review.Disable()
	systray.AddSeparator()
	t.open = systray.AddMenuItem("Open Yeetcraft Companion", "Show the window")
	t.pause = systray.AddMenuItem("Pause monitoring", "Stop reading the combat log and uploading")
	t.retry = systray.AddMenuItem("Retry uploads now", "Send pending uploads now")
	t.site = systray.AddMenuItem("Open Yeetcraft website", "Open the website in your browser")
	systray.AddSeparator()
	t.quit = systray.AddMenuItem("Quit", "Stop the companion")

	go t.loop()
}

func (t *tray) loop() {
	ticker := time.NewTicker(trayRefresh)
	defer ticker.Stop()
	t.update()
	for {
		select {
		case <-t.stopped:
			return
		case <-ticker.C:
			t.update()
		case <-t.kick:
			t.update()
		case <-t.open.ClickedCh:
			t.app.ShowWindow()
		case <-t.pause.ClickedCh:
			var err error
			if t.paused {
				err = t.app.Resume()
			} else {
				err = t.app.Pause()
			}
			if err != nil {
				t.app.log.Warn("tray pause/resume", "error", err.Error())
			}
			t.update()
		case <-t.retry.ClickedCh:
			if _, err := t.app.RetryNow(); err != nil {
				t.app.log.Warn("tray retry", "error", err.Error())
			}
			t.update()
		case <-t.site.ClickedCh:
			if err := t.app.OpenWebsite(); err != nil {
				t.app.ShowWindow()
			}
		case <-t.quit.ClickedCh:
			t.app.Quit()
			return
		}
	}
}

func (t *tray) update() {
	if t.app.ready() != nil || t.app.context() == nil {
		t.status.SetTitle("Capture: unavailable (open the window)")
		t.setIcon(appservice.LevelError)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	v, err := t.app.svc.Status(ctx)
	if err != nil {
		t.status.SetTitle("Capture: status unavailable")
		t.setIcon(appservice.LevelError)
		return
	}
	t.status.SetTitle("Capture: " + v.Capture.Label)
	t.sync_.SetTitle("Sync: " + v.Sync.Label)
	if v.Review.NeedsReview > 0 {
		t.review.SetTitle("Review: " + strconv.Itoa(v.Review.NeedsReview) + " waiting")
	} else {
		t.review.SetTitle("Review: nothing waiting")
	}
	systray.SetTooltip(truncate(v.TrayLine(), 120))
	t.paused = v.Paused
	if v.Paused {
		t.pause.SetTitle("Resume monitoring")
	} else {
		t.pause.SetTitle("Pause monitoring")
	}
	if v.Configured {
		t.pause.Enable()
		t.retry.Enable()
	} else {
		t.pause.Disable()
		t.retry.Disable()
	}
	if v.WebsiteURL != "" {
		t.site.Enable()
	} else {
		t.site.Disable()
	}
	t.setIcon(worstLevel(v))
}

func (t *tray) setIcon(level string) {
	if level == t.lastIcon {
		return
	}
	t.lastIcon = level
	systray.SetIcon(trayIcon(level))
}

func (t *tray) refresh() {
	select {
	case t.kick <- struct{}{}:
	default:
	}
}

func (t *tray) stop() {
	t.once.Do(func() {
		systray.Quit()
		select {
		case <-t.stopped:
		case <-time.After(2 * time.Second):
		}
	})
}

// worstLevel picks the tray colour: any error is red, any warning amber,
// monitoring with nothing wrong green, otherwise grey.
func worstLevel(v appservice.StatusView) string {
	levels := []string{v.Capture.Level, v.Sync.Level}
	for _, want := range []string{appservice.LevelError, appservice.LevelWarn} {
		for _, l := range levels {
			if l == want {
				return want
			}
		}
	}
	if v.Capture.Level == appservice.LevelOK {
		return appservice.LevelOK
	}
	return appservice.LevelIdle
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

func statDir(p string) (bool, error) {
	fi, err := os.Stat(p)
	if err != nil {
		return false, err
	}
	return fi.IsDir(), nil
}
