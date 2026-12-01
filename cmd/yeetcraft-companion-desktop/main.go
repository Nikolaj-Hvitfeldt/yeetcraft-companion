//go:build windows

// Command yeetcraft-companion-desktop is the Windows desktop shell (Wails v2)
// around the headless companion core. It owns windows, the tray icon, and
// process lifetime only; capture, persistence, upload, review, and retention
// live in internal/appservice and the packages it wires together.
//
// Build it with `wails build` from this folder (scripts/build-desktop.ps1 makes
// the release build and installer). `go build`/`go vet` work without the Wails
// CLI or a built frontend.
package main

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/wailsapp/wails/v2"
	"github.com/wailsapp/wails/v2/pkg/logger"
	"github.com/wailsapp/wails/v2/pkg/options"
	"github.com/wailsapp/wails/v2/pkg/options/assetserver"
	"github.com/wailsapp/wails/v2/pkg/options/windows"
	winapi "golang.org/x/sys/windows"

	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/applog"
	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/appservice"
)

const (
	appTitle = "Yeetcraft Companion"
	// singleInstanceID keys the Wails single-instance lock: a second launch
	// focuses the running window instead of starting a second capture.
	singleInstanceID = "yeetcraft-companion-desktop-3f6c1d2e"
)

func main() {
	if hasArg("--quit") {
		// Used by the installer and uninstaller to stop a running copy
		// cleanly before replacing or removing files.
		os.Exit(signalQuit())
	}

	paths, err := appservice.DefaultPaths(os.LookupEnv)
	if err != nil {
		fatal(err)
	}
	logFile, err := applog.OpenRotating(paths.LogDir, applog.DefaultMaxBytes, applog.DefaultKeep)
	if err != nil {
		fatal(err)
	}
	defer logFile.Close()
	log := applog.NewLogger(logFile)

	svc := appservice.New(appservice.Options{
		Paths:       paths,
		Credentials: appservice.SystemCredentials(),
		Logger:      log,
		LogFile:     logFile,
	})
	app := newApp(svc, log)

	err = wails.Run(&options.App{
		Title:             appTitle,
		Width:             1120,
		Height:            780,
		MinWidth:          880,
		MinHeight:         600,
		AssetServer:       &assetserver.Options{Assets: assets},
		BackgroundColour:  &options.RGBA{R: 17, G: 19, B: 25, A: 1},
		HideWindowOnClose: true, // closing the window minimises to the tray
		StartHidden:       hasArg("--minimized"),
		SingleInstanceLock: &options.SingleInstanceLock{
			UniqueId:               singleInstanceID,
			OnSecondInstanceLaunch: app.onSecondInstance,
		},
		OnStartup:  app.startup,
		OnShutdown: app.shutdown,
		Bind:       []interface{}{app},
		LogLevel:   logger.WARNING,
		Windows: &windows.Options{
			// Keep WebView2's profile with the rest of the app data.
			WebviewUserDataPath: filepath.Join(paths.Dir, "webview"),
			Theme:               windows.Dark,
		},
	})
	if err != nil {
		log.Error("wails", "error", err.Error())
		fatal(err)
	}
}

func hasArg(name string) bool {
	for _, a := range os.Args[1:] {
		if a == name {
			return true
		}
	}
	return false
}

// fatal shows a message box (there is no console) and exits.
func fatal(err error) {
	text, _ := winapi.UTF16PtrFromString(fmt.Sprintf("Yeetcraft Companion could not start:\n\n%v", err))
	title, _ := winapi.UTF16PtrFromString(appTitle)
	winapi.MessageBox(0, text, title, winapi.MB_OK|winapi.MB_ICONERROR)
	os.Exit(1)
}
