package engine

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

const (
	// webView2DownloadURL points users to the official Evergreen WebView2 Runtime installer.
	webView2DownloadURL = "https://go.microsoft.com/fwlink/p/?LinkId=2124703"

	webView2BrowserExe = "msedgewebview2.exe"
	webView2ClientDir  = "EBWebView"
	webView2ClientDLL  = "EmbeddedBrowserWebView.dll"
)

// webView2Channels lists EdgeUpdate client GUIDs in WebView2Loader.dll priority
// order: Stable (Evergreen), Beta, Dev, Canary.
var webView2Channels = []string{
	"{F3017226-FE2A-4295-8BDF-00C3A9A7E4C5}", // Stable (Evergreen)
	"{2CD8A007-E189-409D-A2C8-9AF4EF3C72AA}", // Beta
	"{0D50BFEC-CD6A-4F9A-964C-C7416E3ACB10}", // Dev
	"{65C35B14-6C1D-4122-AC46-7148CC9D6497}", // Canary
}

// webView2RegScope identifies a Windows registry hive and WOW64 view queried
// for EdgeUpdate ClientState entries.
type webView2RegScope uint8

const (
	regHKLM32 webView2RegScope = iota // HKLM\SOFTWARE\WOW6432Node\...
	regHKLM64                         // HKLM\SOFTWARE\...
	regHKCU32                         // HKCU\SOFTWARE\WOW6432Node\...
	regHKCU64                         // HKCU\SOFTWARE\...
)

var webView2RegScopes = []webView2RegScope{
	regHKLM32,
	regHKLM64,
	regHKCU32,
	regHKCU64,
}

// webView2Runtime describes a discovered Microsoft Edge WebView2 Runtime
// installation on disk.
type webView2Runtime struct {
	Dir       string
	ClientDLL string
	Version   string
	Fixed     bool
}

var errWebView2NotInstalled = errors.New("etch-webview: Microsoft Edge WebView2 Runtime is not installed; download from " + webView2DownloadURL)

// locateWebView2Runtime discovers the WebView2 Runtime without WebView2Loader.dll,
// honoring WEBVIEW2_BROWSER_EXECUTABLE_FOLDER first and otherwise scanning
// EdgeUpdate ClientState registry keys across Stable, Beta, Dev, and Canary.
func locateWebView2Runtime() (webView2Runtime, error) {
	return locateWebView2With(
		os.Getenv("WEBVIEW2_BROWSER_EXECUTABLE_FOLDER"),
		runtime.GOARCH,
		readWebView2RegString,
	)
}

type regReaderFunc func(scope webView2RegScope, subkey, valueName string) string

func locateWebView2With(fixedFolder, goarch string, readReg regReaderFunc) (webView2Runtime, error) {
	arch := webView2ArchDir(goarch)
	if fixed := strings.TrimSpace(fixedFolder); fixed != "" {
		dll := webView2ClientDLLPath(fixed, arch)
		if dll == "" {
			return webView2Runtime{}, fmt.Errorf(
				"etch-webview: WEBVIEW2_BROWSER_EXECUTABLE_FOLDER=%s does not contain a valid WebView2 Runtime (missing %s or %s)",
				fixed, webView2BrowserExe, filepath.Join(webView2ClientDir, arch, webView2ClientDLL),
			)
		}
		return webView2Runtime{
			Dir:       fixed,
			ClientDLL: dll,
			Version:   webView2VersionFromDir(fixed),
			Fixed:     true,
		}, nil
	}

	var staleDir string
	for _, channel := range webView2Channels {
		subkey := `SOFTWARE\Microsoft\EdgeUpdate\ClientState\` + channel
		var (
			best    webView2Runtime
			bestVer []int
		)
		for _, scope := range webView2RegScopes {
			dir := strings.TrimSpace(readReg(scope, subkey, webView2ClientDir))
			if dir == "" {
				continue
			}
			dll := webView2ClientDLLPath(dir, arch)
			if dll == "" {
				if staleDir == "" {
					staleDir = dir
				}
				continue
			}
			verStr := strings.TrimSpace(readReg(scope, subkey, "pv"))
			if len(parseWebView2Version(verStr)) == 0 {
				verStr = webView2VersionFromDir(dir)
			}
			ver := parseWebView2Version(verStr)
			if best.Dir == "" || compareWebView2Versions(ver, bestVer) > 0 {
				best = webView2Runtime{
					Dir:       dir,
					ClientDLL: dll,
					Version:   verStr,
					Fixed:     false,
				}
				bestVer = ver
			}
		}
		if best.Dir != "" {
			return best, nil
		}
	}

	if staleDir != "" {
		return webView2Runtime{}, fmt.Errorf(
			"etch-webview: WebView2 Runtime registered at %s is missing or incomplete; reinstall from %s",
			staleDir, webView2DownloadURL,
		)
	}
	return webView2Runtime{}, errWebView2NotInstalled
}

// webView2ClientDLLPath validates that dir holds both msedgewebview2.exe and
// EBWebView/<arch>/EmbeddedBrowserWebView.dll and returns the DLL path, or ""
// when either file is absent. Checking msedgewebview2.exe prevents matching a
// regular Edge browser directory whose EmbeddedBrowserWebView.dll fails with
// ERROR_NOT_SUPPORTED.
func webView2ClientDLLPath(dir, arch string) string {
	if dir == "" || arch == "" {
		return ""
	}
	if info, err := os.Stat(filepath.Join(dir, webView2BrowserExe)); err != nil || info.IsDir() {
		return ""
	}
	dll := filepath.Join(dir, webView2ClientDir, arch, webView2ClientDLL)
	if info, err := os.Stat(dll); err != nil || info.IsDir() {
		return ""
	}
	return dll
}

func webView2ArchDir(goarch string) string {
	switch goarch {
	case "arm64":
		return "arm64"
	case "386":
		return "x86"
	default:
		return "x64"
	}
}

func webView2VersionFromDir(dir string) string {
	base := filepath.Base(filepath.Clean(dir))
	if len(parseWebView2Version(base)) > 0 {
		return base
	}
	return ""
}

func parseWebView2Version(s string) []int {
	if s == "" {
		return nil
	}
	parts := strings.Split(s, ".")
	v := make([]int, 0, len(parts))
	for _, p := range parts {
		if p == "" {
			return nil
		}
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return nil
		}
		v = append(v, n)
	}
	return v
}

func compareWebView2Versions(a, b []int) int {
	for i := 0; i < len(a) || i < len(b); i++ {
		var x, y int
		if i < len(a) {
			x = a[i]
		}
		if i < len(b) {
			y = b[i]
		}
		if x < y {
			return -1
		}
		if x > y {
			return 1
		}
	}
	return 0
}
