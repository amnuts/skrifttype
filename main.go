package main

import (
	"context"
	"embed"
	"errors"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/amnuts/skrifttype/internal/activation"
	"github.com/amnuts/skrifttype/internal/api"
	"github.com/amnuts/skrifttype/internal/library"
	"github.com/amnuts/skrifttype/internal/store"
	"github.com/amnuts/skrifttype/internal/winfont"
	"github.com/amnuts/skrifttype/pkg/helperproto"
	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"
)

// Wails uses Go's `embed` package to embed the frontend files into the binary.
// Any files in the frontend/dist folder will be embedded into the binary and
// made available to the frontend.
// See https://pkg.go.dev/embed for more information.

//go:embed all:frontend/dist
var assets embed.FS

// appIcon is the window/taskbar icon fallback. Wails builds link the icon in
// as a Windows resource, but a plain `go build` (e.g. an IDE run config) does
// not, and without this the window gets the generic Windows icon.
//
//go:embed build/windows/icon.ico
var appIcon []byte

// main is the application's entry point. It opens the SQLite store, wires
// the backend services, creates the main window (restoring its saved
// geometry), and runs the application. Restoring previously-active fonts,
// catching up with folder changes and watching folders all run in the
// background once the app has started, so the window never waits on them.
// On quit it unloads every font it activated; the next launch restores them.
func main() {
	// Open the SQLite store (creates the data dir + runs migrations).
	if err := os.MkdirAll(appDataDir(), 0o755); err != nil {
		log.Fatal(err)
	}
	logger, closeLog := openLog()
	defer closeLog()
	st, err := store.Open(context.Background(), filepath.Join(appDataDir(), "skrifttype.db"))
	if err != nil {
		log.Fatal(err)
	}
	defer st.Close()

	// ctx bounds background work (rescans) and is cancelled on shutdown.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	mgr := activation.New(st, winfont.NewGDI(), logger)
	// An instance that is quitting keeps unloading its fonts after its
	// window has gone; wait for it before touching the font table, so
	// this one does not adopt fonts that are about to be removed.
	mgr.SetGate(func(ctx context.Context) error {
		return winfont.AcquireFontLock(ctx, filepath.Join(appDataDir(), "fonts.lock"))
	})
	cat := api.NewCatalog(st)
	// restoreDone is closed when the startup restore goroutine ends;
	// restoreStarted says whether it ever began (it needs ApplicationStarted).
	restoreDone := make(chan struct{})
	var restoreStarted atomic.Bool

	// Services are constructed before the app so they can be registered in
	// Options; events are emitted through app once it exists.
	var app *application.App
	emit := func(name string, data any) {
		if app != nil {
			app.Event.Emit(name, data)
		}
	}
	libSvc := api.NewLibraryService(ctx, st, library.New(st), cat, mgr,
		winfont.NewSystemFontEnumerator(), emit, logger)

	// Runs after app.Run returns, i.e. once the window and message loop
	// are gone, so none of this can freeze the UI, and it is the one place
	// shutdown work happens (OnShutdown only cancels ctx). Deferred calls
	// run in reverse, so the store (closed by the earlier defer) is still
	// open here.
	defer func() {
		// Stop background work, then close the manager: it waits for the
		// font change in progress, and nothing can load a font after it.
		cancel()
		if keepFontsOnQuit(st) {
			// Quit at once; the next launch adopts the loaded fonts.
			if err := mgr.Detach(); err != nil {
				logger.Warn("leaving fonts active", "err", err)
			}
		} else {
			logger.Info("unloading fonts")
			if err := mgr.UnloadAll(); err != nil {
				logger.Warn("unloading fonts", "err", err)
			}
		}
		if restoreStarted.Load() {
			select {
			case <-restoreDone:
			case <-time.After(3 * time.Second):
				logger.Warn("font restore still running at exit")
			}
		}
		if !api.WaitRescans(libSvc, 3*time.Second) {
			logger.Warn("rescan still running at exit")
		}
	}()

	// "Install for everyone" goes through font-helper.exe (elevated via
	// UAC), shipped next to this executable on Windows.
	var runHelper api.HelperRunner
	if helperExe, ok := winfont.HelperPath(); ok && runtime.GOOS == "windows" {
		runHelper = func(op helperproto.Op, files []string) (helperproto.Result, error) {
			return winfont.RunHelper(helperExe, op, files)
		}
	}

	// Closing the last window would end the message loop without Wails'
	// cleanup, which keeps the single-instance lock until the process
	// exits; this process may then spend a while unloading fonts, and a
	// relaunch meanwhile would just poke the dying instance. So the window
	// closing quits the app properly instead (see the WindowClosing
	// listener below), releasing the lock before fonts are unloaded.
	winOpts := windowsOptions()
	winOpts.DisableQuitOnLastWindowClosed = true
	var win *application.WebviewWindow
	app = application.New(application.Options{
		Name:        "skrifttype",
		// A second launch focuses this window instead of starting another
		// instance that would contend for the same fonts.
		SingleInstance: &application.SingleInstanceOptions{
			UniqueID: "com.amnuts.skrifttype",
			OnSecondInstanceLaunch: func(application.SecondInstanceData) {
				if win != nil {
					win.UnMinimise()
					win.Show()
					win.Focus()
				}
			},
		},
		Description: "A local-first font library that activates fonts on demand",
		Icon:        appIcon,
		Assets: application.AssetOptions{
			Handler: application.AssetFileServerFS(assets),
			// Serves /fontfile/<id> so previews can render fonts that are
			// not installed.
			Middleware: api.FontFileMiddleware(st),
		},
		Services: []application.Service{
			application.NewService(libSvc),
			application.NewService(api.NewActivationService(st, cat, mgr, emit)),
			application.NewService(api.NewCollectionService(st, cat, mgr)),
			application.NewService(api.NewInstallService(st, cat, mgr, libSvc.Rescan, runHelper, nil)),
			application.NewService(api.NewConvertService(st)),
		},
		Mac: application.MacOptions{
			ApplicationShouldTerminateAfterLastWindowClosed: true,
		},
		Windows: winOpts,
		// Runs on the UI thread, so it only stops background work; fonts
		// are unloaded after Run returns (see the deferred call above).
		OnShutdown: func() {
			logger.Info("shutting down")
			cancel()
		},
	})

	// Build the catalogue while the window and webview start, so the
	// frontend's first ListFonts finds it ready.
	go func() {
		if err := cat.Rebuild(ctx); err != nil && ctx.Err() == nil {
			logger.Warn("building catalogue", "err", err)
		}
	}()

	// Create a new window. Size/position are restored from disk if previously
	// saved, otherwise a sensible default is used.
	opts := application.WebviewWindowOptions{
		Title:     "skrifttype",
		Width:     1180,
		Height:    760,
		MinWidth:  900,
		MinHeight: 560,
		Mac: application.MacWindow{
			InvisibleTitleBarHeight: 50,
			Backdrop:                application.MacBackdropTranslucent,
			TitleBar:                application.MacTitleBarHiddenInset,
		},
		BackgroundColour: application.NewRGB(27, 38, 54),
		URL:              "/",
	}
	ws, restored := loadWindowState()
	if restored {
		// Wails does not apply MinWidth/MinHeight to the initial size, and
		// older builds saved the 160x28 minimised size.
		opts.Width, opts.Height = max(ws.Width, opts.MinWidth), max(ws.Height, opts.MinHeight)
		if ws.HasPos {
			opts.X, opts.Y = ws.X, ws.Y
			opts.InitialPosition = application.WindowXY
		}
	}
	win = app.Window.NewWithOptions(opts)
	win.OnWindowEvent(events.Common.WindowClosing, func(*application.WindowEvent) { go app.Quit() })
	if restored && ws.HasPos {
		app.RegisterService(application.NewService(&windowPlacement{app: app, win: win, ws: ws, log: logger}))
	}

	// Live folder watching: a burst of font files appearing, changing or
	// vanishing in a watched folder triggers one rescan.
	watcher, err := library.NewWatcher(st, libSvc.Rescan, library.DefaultDebounce, logger)
	if err != nil {
		logger.Warn("folder watching unavailable", "err", err)
	}
	syncWatcher := func() {
		if watcher != nil {
			if err := watcher.Sync(ctx); err != nil {
				logger.Warn("watcher sync", "err", err)
			}
		}
	}

	// Settings needs the window for the folder picker, so it is registered
	// after the window exists. Folder changes rescan and re-point the watcher.
	app.RegisterService(application.NewService(api.NewSettingsService(st, app, win, func() {
		libSvc.Rescan()
		syncWatcher()
	})))

	// Once the app is up, in the background (listeners run on their own
	// goroutine): re-activate whatever was active when the app last closed
	// (spec §6 "Restore on launch"; the UI shows progress and already shows
	// those fonts as on). Windows paces font loads at ~200 ms each, so
	// meanwhile catch up with changes made while the app was closed (new
	// or removed files in watched folders, newly installed system fonts)
	// and start watching.
	var startOnce sync.Once
	app.Event.OnApplicationEvent(events.Common.ApplicationStarted, func(*application.ApplicationEvent) {
		startOnce.Do(func() {
			if ctx.Err() != nil {
				return
			}
			restoreStarted.Store(true)
			go func() {
				defer close(restoreDone)
				failed, err := mgr.Restore(ctx, api.RestoreReporter(emit))
				switch {
				case err != nil && ctx.Err() == nil && !errors.Is(err, activation.ErrClosed):
					logger.Warn("restoring active fonts", "err", err)
				case len(failed) > 0:
					logger.Warn("some fonts could not be restored", "count", len(failed))
				}
			}()
			api.CatchUp(libSvc)
			syncWatcher()
			if watcher != nil {
				go watcher.Run(ctx)
			}
		})
	})

	// Persist window geometry (debounced) whenever the user resizes or moves it.
	// Only normal-state geometry is kept: minimising moves the window to
	// (-32000,-32000) at 160x28 and fires both events, and maximised or
	// fullscreen bounds are not what the window should restore to.
	saver := &windowStateSaver{}
	persist := func(*application.WindowEvent) {
		if win.IsMinimised() || win.IsMaximised() || win.IsFullscreen() {
			return
		}
		w, h := win.Size()
		x, y := win.Position()
		saver.record(windowState{Width: w, Height: h, X: x, Y: y, HasPos: true})
	}
	win.OnWindowEvent(events.Common.WindowDidResize, persist)
	win.OnWindowEvent(events.Common.WindowDidMove, persist)

	// Run the application. This blocks until the application has been exited.
	if err := app.Run(); err != nil {
		logger.Error("application exited with error", "err", err)
	}
}

// keepFontsOnQuit reports the "keep fonts active after quitting"
// preference. Unloading costs Windows ~200 ms per font file, and the
// next launch must then load each again; keeping them makes both free.
// On unless the user turned it off.
func keepFontsOnQuit(st *store.Store) bool {
	v, ok, err := st.GetPreference(context.Background(), api.PrefKeepFontsOnQuit)
	return err != nil || !ok || v != "false"
}
