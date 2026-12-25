package protocol_test

import (
	"errors"
	"testing"

	"ekesti.dev/etch-webview/protocol"
)

func TestSentinelErrorsDistinct(t *testing.T) {
	t.Parallel()

	errs := []error{
		protocol.ErrRuntimeUnavailable,
		protocol.ErrUnsupported,
		protocol.ErrClosed,
		protocol.ErrUntrustedOrigin,
	}
	for i := range errs {
		if errs[i] == nil {
			t.Fatalf("error %d is nil", i)
		}
		for j := i + 1; j < len(errs); j++ {
			if errors.Is(errs[i], errs[j]) {
				t.Fatalf("errors %d and %d unexpectedly match", i, j)
			}
		}
	}
}
