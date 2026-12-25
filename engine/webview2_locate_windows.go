//go:build windows

package engine

import "golang.org/x/sys/windows/registry"

func readWebView2RegString(scope webView2RegScope, subkey, valueName string) string {
	var (
		root   registry.Key
		access uint32 = registry.QUERY_VALUE
	)
	switch scope {
	case regHKLM32:
		root = registry.LOCAL_MACHINE
		access |= registry.WOW64_32KEY
	case regHKLM64:
		root = registry.LOCAL_MACHINE
		access |= registry.WOW64_64KEY
	case regHKCU32:
		root = registry.CURRENT_USER
		access |= registry.WOW64_32KEY
	case regHKCU64:
		root = registry.CURRENT_USER
		access |= registry.WOW64_64KEY
	default:
		return ""
	}
	k, err := registry.OpenKey(root, subkey, access)
	if err != nil {
		return ""
	}
	defer k.Close()
	val, _, err := k.GetStringValue(valueName)
	if err != nil {
		return ""
	}
	return val
}
