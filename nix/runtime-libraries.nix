{ pkgs }:

with pkgs;
[
  # Etch Linux Wayland + Vulkan + text runtime stack.
  cairo
  fontconfig
  glib
  harfbuzz
  libxkbcommon
  pango
  vulkan-loader
  vulkan-validation-layers
  wayland

  # WPE WebKit dynamic loader, TLS/HTTP, EGL/GLES2 readback, and DMA-BUF stack.
  libdrm
  libgbm
  libglvnd
  libsoup_3
  libwpe
  libwpe-fdo
  mesa
]
