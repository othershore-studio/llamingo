// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

//go:build windows

// Command llamingo is the Wails desktop shell: a native window whose webview
// loads the embedded Svelte SPA. The core's HTTP/SSE adapter runs on a loopback
// port that the webview calls directly — Wails' asset server cannot flush, so
// streaming (SSE) must come from a real net/http server. The UI is the same thin
// client of that API as in the browser and the v2 PWA. Windows-only for now; the
// build tag keeps the cross-platform `go test ./...` CI from compiling the GUI.
package main

import (
	"context"
	"crypto/rand"
	"embed"
	"encoding/hex"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/energye/systray"
	"github.com/wailsapp/wails/v2"
	"github.com/wailsapp/wails/v2/pkg/options"
	"github.com/wailsapp/wails/v2/pkg/options/assetserver"
	"github.com/wailsapp/wails/v2/pkg/runtime"

	"github.com/othershore-studio/llamingo/internal/autostart"
	"github.com/othershore-studio/llamingo/internal/backend"
	"github.com/othershore-studio/llamingo/internal/httpapi"
	"github.com/othershore-studio/llamingo/internal/store"
)

//go:embed all:web/dist
var assets embed.FS

//go:embed build/windows/icon.ico
var trayIcon []byte

// apiAddr is the loopback address the core API listens on inside the desktop
// app; the embedded webview fetches it directly (see web/src: window.runtime).
const apiAddr = "127.0.0.1:8766"

// webviewOrigins are the origins the webview itself uses, which the CORS gate
// allowlists so a web page you happen to visit cannot reach the loopback API.
// Verified against Wails v2: Windows serves the app at http://wails.localhost,
// macOS/Linux at wails://wails, and `wails dev` runs the Vite server at :5173.
var webviewOrigins = []string{"http://wails.localhost", "wails://wails", "http://localhost:5173"}

// Close-to-tray state. Closing the window hides it to the system tray instead of
// quitting; the app really exits only via the tray's Quit, which sets quitting
// so OnBeforeClose lets the close through. Wails v2 has no native tray, so the
// icon/menu come from energye/systray (see docs/wails-v3 note: v3 is native).
var (
	appCtx   context.Context
	quitting bool
)

// App is the Wails-bound object exposing desktop-only methods to the webview. The
// frameless window cannot open a native file dialog without crashing (see the memory
// note wails-frameless-no-native-dialogs), so images are attached by drag-and-drop
// (OS file drop, handled here) and clipboard paste (a pure webview event) — never a
// file picker.
type App struct {
	st  *store.Store
	ctx context.Context
}

// AttachedImage is a saved dropped image, returned to the webview to show and send.
type AttachedImage struct {
	Name      string `json:"name"`
	MediaType string `json:"mediaType"`
	Ref       string `json:"ref"`
}

// maxDropBytes caps a single dropped image (matches the upload endpoint's ceiling).
const maxDropBytes = 16 << 20 // 16 MiB

// AttachDropped saves the dropped image files into convID's attachments/ and returns
// their refs for the composer. Non-image, unreadable, or oversized paths are skipped,
// so a stray drop never breaks anything.
func (a *App) AttachDropped(convID string, paths []string) []AttachedImage {
	out := []AttachedImage{}
	for _, p := range paths {
		mt := dropImageMediaType(filepath.Ext(p))
		if mt == "" {
			continue
		}
		data, err := os.ReadFile(p)
		if err != nil || len(data) == 0 || len(data) > maxDropBytes {
			continue
		}
		name, err := randomHex()
		if err != nil {
			continue
		}
		fn := name + dropExt(mt)
		ref, err := a.st.SaveAttachment(convID, fn, data)
		if err != nil {
			continue
		}
		out = append(out, AttachedImage{Name: fn, MediaType: mt, Ref: ref})
	}
	return out
}

// dropImageMediaType maps a dropped file's extension to the MIME type a vision model
// accepts, or "" to skip it (non-raster or unknown).
func dropImageMediaType(ext string) string {
	switch strings.ToLower(ext) {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	}
	return ""
}

// dropExt is the stored extension for a media type (normalizing .jpeg → .jpg).
func dropExt(mt string) string {
	switch mt {
	case "image/png":
		return ".png"
	case "image/jpeg":
		return ".jpg"
	case "image/gif":
		return ".gif"
	case "image/webp":
		return ".webp"
	}
	return ""
}

func randomHex() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func main() {
	st, err := store.Open(defaultDataDir())
	if err != nil {
		log.Fatal(err)
	}

	// Resolve the connection: an env var wins (dev override), then the saved
	// config (so it survives across launches), then the default.
	cfg, _ := st.Config()
	url := firstNonEmpty(os.Getenv("LLAMINGO_URL"), cfg.URL, "http://localhost:8080")
	var opts []backend.Option
	if tok := firstNonEmpty(os.Getenv("LLAMINGO_TOKEN"), cfg.Token); tok != "" {
		opts = append(opts, backend.WithToken(tok))
	}
	be := backend.New(url, opts...)
	be.SetSampling(cfg.Temperature, cfg.MinP)                  // the active connection's sampling (nil = server default)
	be.SetRepetition(cfg.DryMultiplier, cfg.NoRepeatNgramSize) // repetition control (DRY + n-gram), nil = server default

	// The Wails-bound object for desktop-only webview calls (drag-dropped files →
	// attachments/); its ctx is set in OnStartup.
	app := &App{st: st}

	dist, err := fs.Sub(assets, "web/dist")
	if err != nil {
		log.Fatal(err)
	}

	// Autostart launches us with --minimized so the login start comes up hidden in
	// the tray (the window opens on a tray click); a manual launch carries no flag
	// and opens normally. See internal/autostart.
	startHidden := false
	for _, arg := range os.Args[1:] {
		if arg == autostart.MinimizedFlag {
			startHidden = true
		}
	}

	// Serve the core API on loopback (a real server that streams); bind before
	// the window opens so the SPA's first request can't race the listener. A busy
	// port almost always means a second instance is launching, so don't die here:
	// fall through to wails.Run, whose SingleInstanceLock hands off to the running
	// instance (surfacing its window) and exits this one.
	if ln, lnErr := net.Listen("tcp", apiAddr); lnErr == nil {
		go func() { _ = http.Serve(ln, httpapi.CORS(httpapi.New(be, st), webviewOrigins...)) }()
	} else {
		log.Printf("API port %s busy (%v); deferring to the already-running instance", apiAddr, lnErr)
	}

	// Wails owns the main loop, so the tray runs via RunWithExternalLoop: start
	// it once the app is up (OnStartup) and stop it on shutdown.
	trayStart, trayEnd := systray.RunWithExternalLoop(onTrayReady, func() {})

	if err := wails.Run(&options.App{
		Title:       "llaminGO",
		Width:       1100,
		Height:      720,
		MinWidth:    600,
		MinHeight:   400,
		Frameless:   true,
		StartHidden: startHidden,
		Bind:        []any{app},
		DragAndDrop: &options.DragAndDrop{EnableFileDrop: true},
		AssetServer: &assetserver.Options{
			Assets: dist,
		},
		OnStartup: func(ctx context.Context) {
			appCtx = ctx
			app.ctx = ctx
			trayStart()
			// Files dropped onto the window (EnableFileDrop) arrive here as OS paths;
			// relay them to the webview, which calls App.AttachDropped with the active
			// chat id. This is the drag-and-drop half of image attach (paste is the
			// other); the frameless window can't open a native file picker.
			runtime.OnFileDrop(ctx, func(_, _ int, paths []string) {
				runtime.EventsEmit(ctx, "files:dropped", paths)
			})
			// The title-bar menu's "Close llaminGO" emits this for a real exit;
			// the window's X only hides to the tray. quitting lets OnBeforeClose pass.
			runtime.EventsOn(ctx, "app:quit", func(...interface{}) {
				quitting = true
				runtime.Quit(ctx)
			})
		},
		OnShutdown: func(ctx context.Context) {
			trayEnd()
		},
		OnBeforeClose: func(ctx context.Context) (prevent bool) {
			if quitting {
				return false // a real quit was requested from the tray
			}
			runtime.WindowHide(ctx) // close-to-tray: hide and keep running
			return true
		},
		// Single instance: a second launch exits and asks the running one to
		// surface its window (restoring it from the tray if it was hidden).
		SingleInstanceLock: &options.SingleInstanceLock{
			UniqueId: "studio.othershore.llamingo",
			OnSecondInstanceLaunch: func(options.SecondInstanceData) {
				showWindow()
			},
		},
	}); err != nil {
		log.Fatal(err)
	}
}

// onTrayReady wires the tray icon and menu once the tray is up. A left-click (or
// "Show llaminGO") restores the window; "Quit" exits the app for real.
func onTrayReady() {
	systray.SetIcon(trayIcon)
	systray.SetTooltip("llaminGO")
	systray.SetOnClick(func(systray.IMenu) { showWindow() })
	mShow := systray.AddMenuItem("Show llaminGO", "Show the window")
	mShow.Click(showWindow)
	mQuit := systray.AddMenuItem("Quit", "Quit llaminGO")
	mQuit.Click(func() {
		quitting = true
		runtime.Quit(appCtx)
	})
}

// showWindow brings the window back from the tray.
func showWindow() {
	if appCtx == nil {
		return
	}
	runtime.WindowShow(appCtx)
	runtime.WindowUnminimise(appCtx)
}

// firstNonEmpty returns the first non-empty string, or "" if all are empty.
func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func defaultDataDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ".llamingo"
	}
	return filepath.Join(home, ".llamingo")
}
