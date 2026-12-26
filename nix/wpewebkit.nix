{
  lib,
  clangStdenv,
  fetchurl,
  bison,
  cmake,
  gettext,
  gobject-introspection,
  gperf,
  ninja,
  perl,
  pkg-config,
  python3,
  ruby,
  unifdef,
  wayland-scanner,
  at-spi2-core,
  bubblewrap,
  enchant,
  expat,
  fontconfig,
  freetype,
  glib,
  gnutls,
  gst_all_1,
  harfbuzzFull,
  hyphen,
  icu,
  lcms2,
  libGL,
  libavif,
  libbacktrace,
  libdrm,
  libepoxy,
  libgbm,
  libgcrypt,
  libgpg-error,
  libinput,
  libjpeg,
  libjxl,
  libpng,
  libpthread-stubs,
  libseccomp,
  libsoup_3,
  libsysprof-capture,
  libtasn1,
  libwebp,
  libwpe,
  libwpe-fdo,
  libxkbcommon,
  libxml2,
  libxslt,
  nettle,
  p11-kit,
  sqlite,
  systemdLibs,
  wayland,
  wayland-protocols,
  xdg-dbus-proxy,
  zlib,
  addDriverRunpath,
  enableDRM ? true,
  enableIntrospection ? false,
  enableMedia ? true,
  systemdSupport ? lib.meta.availableOn clangStdenv.hostPlatform systemdLibs,
}:

let
  cmakeBool = x: if x then "ON" else "OFF";
in
clangStdenv.mkDerivation (finalAttrs: {
  pname = "wpewebkit";
  version = "2.54.6";

  outputs = [
    "out"
    "dev"
  ];

  separateDebugInfo = !clangStdenv.hostPlatform.is32bit;

  src = fetchurl {
    url = "https://wpewebkit.org/releases/wpewebkit-${finalAttrs.version}.tar.xz";
    hash = "sha256-TxM2R0DJ+y1Ab7g49dA2nPx+noA3/uX0Kzxyg6w2/8s=";
  };

  postPatch = ''
    patchShebangs .

    # Allow WebKit's bubblewrap sandbox to read /nix/store, /run/current-system,
    # and the NixOS OpenGL/Vulkan driver link inside WebProcess/NetworkProcess.
    substituteInPlace Source/WebKit/UIProcess/Launcher/glib/BubblewrapLauncher.cpp \
      --replace-fail \
        'sandboxArgs.append("--unshare-ipc");' \
        'sandboxArgs.append("--unshare-ipc");
    sandboxArgs.appendVector(Vector<CString>({ "--ro-bind", "${builtins.storeDir}", "${builtins.storeDir}" }));
    sandboxArgs.appendVector(Vector<CString>({ "--ro-bind-try", "/run/current-system", "/run/current-system" }));
    sandboxArgs.appendVector(Vector<CString>({ "--ro-bind-try", "${addDriverRunpath.driverLink}/lib", "${addDriverRunpath.driverLink}/lib" }));
    sandboxArgs.appendVector(Vector<CString>({ "--ro-bind-try", "${addDriverRunpath.driverLink}/share", "${addDriverRunpath.driverLink}/share" }));'
  '';

  nativeBuildInputs = [
    bison
    cmake
    gettext
    glib # gdbus-codegen
    gperf
    ninja
    perl
    perl.pkgs.FileCopyRecursive
    pkg-config
    python3
    ruby
    unifdef
    wayland-scanner
  ]
  ++ lib.optionals enableIntrospection [
    gobject-introspection
  ];

  buildInputs = [
    at-spi2-core
    enchant
    expat
    fontconfig
    freetype
    gnutls
    harfbuzzFull
    hyphen
    icu
    lcms2
    libGL
    libavif
    libbacktrace
    libdrm
    libepoxy
    libgbm
    libgcrypt
    libgpg-error
    libjpeg
    libjxl
    libpng
    libpthread-stubs
    libseccomp
    libsysprof-capture
    libtasn1
    libwebp
    libwpe
    libwpe-fdo
    libxkbcommon
    libxml2
    libxslt
    nettle
    p11-kit
    sqlite
    wayland
    wayland-protocols
    zlib
  ]
  ++ lib.optionals enableDRM [
    libinput
  ]
  ++ lib.optionals enableMedia [
    gst_all_1.gstreamer
    gst_all_1.gst-plugins-base
    gst_all_1.gst-plugins-good
    gst_all_1.gst-plugins-bad
  ]
  ++ lib.optionals systemdSupport [
    systemdLibs
  ];

  propagatedBuildInputs = [
    glib
    libsoup_3
  ];

  cmakeFlags = [
    "-DPORT=WPE"
    "-DENABLE_WPE_PLATFORM=ON"
    "-DENABLE_WPE_PLATFORM_HEADLESS=ON"
    "-DENABLE_WPE_PLATFORM_WAYLAND=ON"
    "-DENABLE_WPE_PLATFORM_DRM=${cmakeBool enableDRM}"
    "-DENABLE_WPE_LEGACY_API=ON"
    "-DENABLE_DOCUMENTATION=OFF"
    "-DENABLE_MINIBROWSER=OFF"
    "-DENABLE_GAMEPAD=OFF"
    "-DENABLE_SPEECH_SYNTHESIS=OFF"
    "-DENABLE_INTROSPECTION=${cmakeBool enableIntrospection}"
    "-DENABLE_VIDEO=${cmakeBool enableMedia}"
    "-DENABLE_WEB_AUDIO=${cmakeBool enableMedia}"
    "-DENABLE_BUBBLEWRAP_SANDBOX=ON"
    "-DBWRAP_EXECUTABLE=${lib.getExe bubblewrap}"
    "-DDBUS_PROXY_EXECUTABLE=${lib.getExe xdg-dbus-proxy}"
    "-DENABLE_JOURNALD_LOG=${cmakeBool systemdSupport}"
  ];

  requiredSystemFeatures = [ "big-parallel" ];

  meta = {
    description = "WebKit web content engine for embedded and Wayland/headless Linux (WPE port)";
    homepage = "https://wpewebkit.org/";
    license = lib.licenses.bsd2;
    platforms = lib.platforms.linux;
  };
})
