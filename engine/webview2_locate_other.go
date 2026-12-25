//go:build !windows

package engine

func readWebView2RegString(webView2RegScope, string, string) string {
	return ""
}
