package engine_test

import (
	"errors"
	"testing"

	"ekesti.dev/etch/gfx/gpu"

	"ekesti.dev/etch-webview/engine"
	"ekesti.dev/etch-webview/protocol"
)

func TestProbeAndNilWindow(t *testing.T) {
	t.Parallel()

	info := engine.Probe()
	if info.Engine == "" {
		t.Fatal("Probe().Engine must not be empty")
	}
	if _, err := engine.New(nil, protocol.Options{}, protocol.Callbacks{}); !errors.Is(err, protocol.ErrClosed) {
		t.Fatalf("New(nil) err = %v, want ErrClosed", err)
	}
}

func TestTextureFrameHelpersAndIdempotentRelease(t *testing.T) {
	t.Parallel()

	extReleases := 0
	ext := engine.ExternalTextureFrame(gpu.ExternalTextureDesc{
		Kind:      gpu.ExternalHandleDMABuf,
		Width:     64,
		Height:    32,
		Format:    gpu.TexFormatBGRA8Premul,
		OnRelease: func() { extReleases++ },
	}, 2)
	if ext.Kind != engine.TextureFrameExternal || ext.Scale != 2 || ext.Desc.Width != 64 {
		t.Fatalf("unexpected external frame: %+v", ext)
	}
	ext.Release()
	ext.Release()
	if extReleases != 1 {
		t.Fatalf("extReleases = %d, want 1", extReleases)
	}

	pixReleases := 0
	pix := engine.PixelTextureFrame(4, 2, 0, gpu.TexFormatRGBA8Premul, make([]byte, 4*2*4), 1, func() {
		pixReleases++
	})
	if pix.Kind != engine.TextureFramePixels || pix.Stride != 16 {
		t.Fatalf("unexpected pixel frame: %+v", pix)
	}
	pix.Release()
	pix.Release()
	if pixReleases != 1 {
		t.Fatalf("pixReleases = %d, want 1", pixReleases)
	}
}
