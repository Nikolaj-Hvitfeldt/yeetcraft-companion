//go:build windows

package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os/exec"
	"path/filepath"
	"sync"
	"time"

	"github.com/wailsapp/go-webview2/webviewloader"
	"github.com/wailsapp/wails/v2/pkg/options"
	"github.com/wailsapp/wails/v2/pkg/runtime"

	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/appservice"
	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/version"
)

// App is bound to the frontend. Every method is a thin call into
// appservice.Service plus native dialogs; no business logic lives here.
type App struct {
	svc *appservice.Service
	log *slog.Logger

	mu       sync.Mutex
	ctx      context.Context
	openErr  error
	stopQuit func()
	tray     *tray
}

func newApp(svc *appservice.Service, log *slog.Logger) *App {
	return &App{svc: svc, log: log}
}

func (a *App) startup(ctx context.Context) {
	a.mu.Lock()
	a.ctx = ctx
	a.mu.Unlock()
	// Opened here, after Wails' single-instance check, so a second launch
	// never starts a second capture over the same database.
	if err := a.svc.Open(ctx); err != nil {
		a.log.Error("open service", "error", err.Error())
		a.mu.Lock()
		a.openErr = err
		a.mu.Unlock()
	}
	if stop, err := listenForQuit(a.Quit); err == nil {
		a.stopQuit = stop
	} else {
		a.log.Warn("quit signal unavailable", "error", err.Error())
	}
	a.tray = startTray(a)
}

func (a *App) shutdown(context.Context) {
	if a.tray != nil {
		a.tray.stop()
	}
	if a.stopQuit != nil {
		a.stopQuit()
	}
	if a.openErr == nil {
		if err := a.svc.Close(); err != nil {
			a.log.Error("close service", "error", err.Error())
		}
	}
}

func (a *App) onSecondInstance(options.SecondInstanceData) {
	a.ShowWindow()
}

func (a *App) context() context.Context {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.ctx
}

func (a *App) ready() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.openErr != nil {
		return fmt.Errorf("the companion could not open its data: %w", a.openErr)
	}
	return nil
}

// AppState is the frontend's boot payload.
type AppState struct {
	Version             string                `json:"version"`
	IngestSchemaVersion int                   `json:"ingestSchemaVersion"`
	FatalError          string                `json:"fatalError"`
	NeedsSetup          bool                  `json:"needsSetup"`
	Status              appservice.StatusView `json:"status"`
}

// GetState returns what the UI needs to pick a screen.
func (a *App) GetState() AppState {
	st := AppState{Version: version.Version, IngestSchemaVersion: version.IngestSchemaVersion}
	if err := a.ready(); err != nil {
		st.FatalError = err.Error()
		return st
	}
	st.NeedsSetup = a.svc.NeedsSetup()
	if v, err := a.svc.Status(a.context()); err == nil {
		st.Status = v
	} else {
		st.FatalError = err.Error()
	}
	return st
}

// GetStatus returns the Home screen view.
func (a *App) GetStatus() (appservice.StatusView, error) {
	if err := a.ready(); err != nil {
		return appservice.StatusView{}, err
	}
	return a.svc.Status(a.context())
}

// GetSetupForm pre-fills setup / settings.
func (a *App) GetSetupForm() (appservice.SetupForm, error) {
	if err := a.ready(); err != nil {
		return appservice.SetupForm{}, err
	}
	return a.svc.SetupDefaults(), nil
}

// BrowseLogsFolder opens a folder picker; "" when cancelled.
func (a *App) BrowseLogsFolder(start string) (string, error) {
	return runtime.OpenDirectoryDialog(a.context(), runtime.OpenDialogOptions{
		Title:            "Choose the World of Warcraft Logs folder (…\\_retail_\\Logs)",
		DefaultDirectory: existingDir(start),
	})
}

// SaveSetup validates and saves setup and (re)starts monitoring.
func (a *App) SaveSetup(in appservice.SetupInput) (appservice.ConfigureResult, error) {
	if err := a.ready(); err != nil {
		return appservice.ConfigureResult{}, err
	}
	res := a.svc.Configure(a.context(), in)
	a.refreshTray()
	return res, nil
}

// Pause stops capture and upload.
func (a *App) Pause() error {
	if err := a.ready(); err != nil {
		return err
	}
	defer a.refreshTray()
	return a.svc.Pause()
}

// Resume restarts capture and upload.
func (a *App) Resume() error {
	if err := a.ready(); err != nil {
		return err
	}
	defer a.refreshTray()
	return a.svc.Resume()
}

// RetryNow makes pending uploads due now.
func (a *App) RetryNow() (appservice.RetryResult, error) {
	if err := a.ready(); err != nil {
		return appservice.RetryResult{}, err
	}
	return a.svc.RetryNow(a.context())
}

// ListReview lists review items ("attention", "hints", "ignored", "all").
func (a *App) ListReview(scope string) ([]appservice.ReviewItemView, error) {
	if err := a.ready(); err != nil {
		return nil, err
	}
	return a.svc.ReviewList(a.context(), scope)
}

// ReviewDetail returns one item with its audit history.
func (a *App) ReviewDetail(id int64) (appservice.ReviewItemView, error) {
	if err := a.ready(); err != nil {
		return appservice.ReviewItemView{}, err
	}
	return a.svc.ReviewDetail(a.context(), id)
}

// ReviewAction applies requeue / ignore / restore.
func (a *App) ReviewAction(action string, ids []int64, reason string) (appservice.ReviewActionResult, error) {
	if err := a.ready(); err != nil {
		return appservice.ReviewActionResult{}, err
	}
	defer a.refreshTray()
	return a.svc.ReviewAction(a.context(), action, ids, reason)
}

// DiagnosticsPayload is the Diagnostics screen.
type DiagnosticsPayload struct {
	appservice.DiagnosticsView
	WebView2 string `json:"webview2"`
}

// GetDiagnostics returns versions, paths, and the redacted log.
func (a *App) GetDiagnostics() (DiagnosticsPayload, error) {
	if err := a.ready(); err != nil {
		return DiagnosticsPayload{}, err
	}
	d, err := a.svc.Diagnostics(a.context())
	return DiagnosticsPayload{DiagnosticsView: d, WebView2: webView2Version()}, err
}

// ExportDiagnostics asks where to save the summary; "" when cancelled.
func (a *App) ExportDiagnostics() (string, error) {
	if err := a.ready(); err != nil {
		return "", err
	}
	path, err := runtime.SaveFileDialog(a.context(), runtime.SaveDialogOptions{
		Title:           "Save diagnostic summary",
		DefaultFilename: "yeetcraft-companion-diagnostics-" + time.Now().Format("20060102-150405") + ".txt",
		Filters:         []runtime.FileFilter{{DisplayName: "Text files (*.txt)", Pattern: "*.txt"}},
	})
	if err != nil || path == "" {
		return "", err
	}
	if err := a.svc.ExportDiagnostics(a.context(), path, map[string]string{"webview2": webView2Version()}); err != nil {
		return "", err
	}
	return path, nil
}

// ClearDiagnosticHistory asks for confirmation, then clears the local log and
// acknowledged history. Returns nil result when the user cancels.
func (a *App) ClearDiagnosticHistory() (*appservice.ClearResult, error) {
	if err := a.ready(); err != nil {
		return nil, err
	}
	answer, err := runtime.MessageDialog(a.context(), runtime.MessageDialogOptions{
		Type:  runtime.QuestionDialog,
		Title: "Clear diagnostic history?",
		Message: "This deletes the local diagnostic log and the history of deaths Yeetcraft has already acknowledged.\n\n" +
			"Deaths still waiting to upload or waiting for review are kept. This cannot be undone.",
		Buttons:       []string{"Yes", "No"},
		DefaultButton: "No",
	})
	if err != nil {
		return nil, err
	}
	if answer != "Yes" && answer != "Ok" {
		return nil, nil
	}
	res, err := a.svc.ClearDiagnosticHistory(a.context())
	if err != nil {
		return nil, err
	}
	return &res, nil
}

// OpenDataFolder opens the app-data folder in Explorer. It needs no
// database, so it also works when the service failed to open.
func (a *App) OpenDataFolder() error {
	return exec.Command("explorer.exe", a.svc.DataDir()).Start()
}

// OpenWebsite opens the configured Yeetcraft website.
func (a *App) OpenWebsite() error {
	if err := a.ready(); err != nil {
		return err
	}
	st := a.svc.Settings()
	if st == nil || st.WebsiteURL == "" {
		return errors.New("no Yeetcraft website address is set (Settings)")
	}
	runtime.BrowserOpenURL(a.context(), st.WebsiteURL)
	return nil
}

// ShowWindow brings the window back from the tray.
func (a *App) ShowWindow() {
	ctx := a.context()
	if ctx == nil {
		return
	}
	runtime.WindowShow(ctx)
	runtime.WindowUnminimise(ctx)
}

// HideWindow sends the window to the tray.
func (a *App) HideWindow() {
	if ctx := a.context(); ctx != nil {
		runtime.WindowHide(ctx)
	}
}

// Quit exits the app (closing the window only hides it).
func (a *App) Quit() {
	if ctx := a.context(); ctx != nil {
		runtime.Quit(ctx)
	}
}

func (a *App) refreshTray() {
	if a.tray != nil {
		a.tray.refresh()
	}
}

func webView2Version() string {
	v, err := webviewloader.GetAvailableCoreWebView2BrowserVersionString("")
	if err != nil || v == "" {
		return "not found"
	}
	return v
}

func existingDir(p string) string {
	if p == "" {
		return ""
	}
	if fi, err := statDir(p); err == nil && fi {
		return filepath.Clean(p)
	}
	return ""
}
