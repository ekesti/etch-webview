package engine

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func touchTestFile(t *testing.T, p string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, nil, 0o644); err != nil {
		t.Fatal(err)
	}
}

func makeFakeWebView2Runtime(t *testing.T, version, arch string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), version)
	touchTestFile(t, filepath.Join(dir, webView2BrowserExe))
	touchTestFile(t, filepath.Join(dir, webView2ClientDir, arch, webView2ClientDLL))
	return dir
}

func TestWebView2ClientDLLPath(t *testing.T) {
	t.Parallel()

	x64 := makeFakeWebView2Runtime(t, "159.0.4402.78", "x64")
	want := filepath.Join(x64, webView2ClientDir, "x64", webView2ClientDLL)
	if got := webView2ClientDLLPath(x64, "x64"); got != want {
		t.Fatalf("webView2ClientDLLPath(x64) = %q, want %q", got, want)
	}
	if got := webView2ClientDLLPath(x64, "arm64"); got != "" {
		t.Fatalf("webView2ClientDLLPath(arm64 on x64 dir) = %q, want empty", got)
	}

	// Regular Edge browser layout without msedgewebview2.exe must be rejected.
	edgeOnly := t.TempDir()
	touchTestFile(t, filepath.Join(edgeOnly, webView2ClientDir, "x64", webView2ClientDLL))
	if got := webView2ClientDLLPath(edgeOnly, "x64"); got != "" {
		t.Fatalf("webView2ClientDLLPath(dll without exe) = %q, want empty", got)
	}

	// Browser executable without EmbeddedBrowserWebView.dll must be rejected.
	exeOnly := t.TempDir()
	touchTestFile(t, filepath.Join(exeOnly, webView2BrowserExe))
	if got := webView2ClientDLLPath(exeOnly, "x64"); got != "" {
		t.Fatalf("webView2ClientDLLPath(exe without dll) = %q, want empty", got)
	}
}

func TestLocateWebView2With(t *testing.T) {
	t.Parallel()

	subkey := func(ch string) string { return `SOFTWARE\Microsoft\EdgeUpdate\ClientState\` + ch }

	type regKey struct {
		scope  webView2RegScope
		subkey string
		name   string
	}
	makeReader := func(entries map[regKey]string) regReaderFunc {
		return func(scope webView2RegScope, sk, name string) string {
			return entries[regKey{scope: scope, subkey: sk, name: name}]
		}
	}

	vOld := makeFakeWebView2Runtime(t, "154.0.4258.62", "x64")
	vNew := makeFakeWebView2Runtime(t, "159.0.4402.78", "x64")
	vBeta := makeFakeWebView2Runtime(t, "160.0.100.1", "x64")
	vArm64 := makeFakeWebView2Runtime(t, "159.0.4402.78", "arm64")
	vMissing := filepath.Join(t.TempDir(), "158.0.0.1")

	tests := []struct {
		name        string
		fixed       string
		goarch      string
		entries     map[regKey]string
		wantDir     string
		wantVersion string
		wantFixed   bool
		wantErrSub  string
	}{
		{
			name:       "none installed",
			goarch:     "amd64",
			wantErrSub: "not installed",
		},
		{
			name:   "HKLM WOW6432Node stable",
			goarch: "amd64",
			entries: map[regKey]string{
				{regHKLM32, subkey(webView2Channels[0]), webView2ClientDir}: vNew,
			},
			wantDir:     vNew,
			wantVersion: "159.0.4402.78",
		},
		{
			name:   "HKLM 64-bit native stable",
			goarch: "arm64",
			entries: map[regKey]string{
				{regHKLM64, subkey(webView2Channels[0]), webView2ClientDir}: vArm64,
			},
			wantDir:     vArm64,
			wantVersion: "159.0.4402.78",
		},
		{
			name:   "picks highest version across HKLM and HKCU in same channel",
			goarch: "amd64",
			entries: map[regKey]string{
				{regHKLM32, subkey(webView2Channels[0]), webView2ClientDir}: vOld,
				{regHKCU32, subkey(webView2Channels[0]), webView2ClientDir}: vNew,
			},
			wantDir:     vNew,
			wantVersion: "159.0.4402.78",
		},
		{
			name:   "uses registry pv version when available",
			goarch: "amd64",
			entries: map[regKey]string{
				{regHKLM32, subkey(webView2Channels[0]), webView2ClientDir}: vOld,
				{regHKLM32, subkey(webView2Channels[0]), "pv"}:              "159.1.2.3",
			},
			wantDir:     vOld,
			wantVersion: "159.1.2.3",
		},
		{
			name:   "prefers stable channel over newer beta",
			goarch: "amd64",
			entries: map[regKey]string{
				{regHKLM32, subkey(webView2Channels[0]), webView2ClientDir}: vOld,
				{regHKLM32, subkey(webView2Channels[1]), webView2ClientDir}: vBeta,
			},
			wantDir:     vOld,
			wantVersion: "154.0.4258.62",
		},
		{
			name:   "falls back to beta when stable registry entry is stale",
			goarch: "amd64",
			entries: map[regKey]string{
				{regHKLM32, subkey(webView2Channels[0]), webView2ClientDir}: vMissing,
				{regHKCU64, subkey(webView2Channels[1]), webView2ClientDir}: vBeta,
			},
			wantDir:     vBeta,
			wantVersion: "160.0.100.1",
		},
		{
			name:   "reports stale directory when all entries are missing on disk",
			goarch: "amd64",
			entries: map[regKey]string{
				{regHKLM32, subkey(webView2Channels[0]), webView2ClientDir}: vMissing,
			},
			wantErrSub: vMissing,
		},
		{
			name:        "fixed WEBVIEW2_BROWSER_EXECUTABLE_FOLDER wins over registry",
			fixed:       vOld,
			goarch:      "amd64",
			entries:     map[regKey]string{{regHKLM32, subkey(webView2Channels[0]), webView2ClientDir}: vNew},
			wantDir:     vOld,
			wantVersion: "154.0.4258.62",
			wantFixed:   true,
		},
		{
			name:       "invalid WEBVIEW2_BROWSER_EXECUTABLE_FOLDER fails explicitly",
			fixed:      vMissing,
			goarch:     "amd64",
			entries:    map[regKey]string{{regHKLM32, subkey(webView2Channels[0]), webView2ClientDir}: vNew},
			wantErrSub: "WEBVIEW2_BROWSER_EXECUTABLE_FOLDER",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rt, err := locateWebView2With(tc.fixed, tc.goarch, makeReader(tc.entries))
			if tc.wantErrSub != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErrSub) {
					t.Fatalf("locateWebView2With() = (%+v, %v); want error containing %q", rt, err, tc.wantErrSub)
				}
				return
			}
			if err != nil {
				t.Fatalf("locateWebView2With() unexpected error: %v", err)
			}
			if rt.Dir != tc.wantDir || rt.Version != tc.wantVersion || rt.Fixed != tc.wantFixed || rt.ClientDLL == "" {
				t.Fatalf("locateWebView2With() = %+v; want dir=%q ver=%q fixed=%v", rt, tc.wantDir, tc.wantVersion, tc.wantFixed)
			}
		})
	}
}

func TestCompareWebView2Versions(t *testing.T) {
	t.Parallel()

	cases := []struct {
		a, b string
		want int
	}{
		{"159.0.4402.78", "159.0.4402.78", 0},
		{"159.0.4402.78", "159.0.4402.100", -1},
		{"160.0.0.0", "159.9.9.9", 1},
		{"159.0", "159.0.1", -1},
		{"invalid", "1.0.0.0", -1},
		{"", "", 0},
	}
	for _, tc := range cases {
		if got := compareWebView2Versions(parseWebView2Version(tc.a), parseWebView2Version(tc.b)); got != tc.want {
			t.Errorf("compareWebView2Versions(%q, %q) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
}
