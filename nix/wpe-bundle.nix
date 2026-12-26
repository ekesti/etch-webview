{
  lib,
  runCommand,
  wpewebkit,
  libwpe,
  libwpe-fdo,
  libsoup_3,
}:

runCommand "etch-wpe-bundle-${wpewebkit.version}"
  {
    meta = {
      description = "Self-contained $ORIGIN/wpe runtime bundle for ekesti.dev/etch-webview on Linux";
      platforms = lib.platforms.linux;
    };
  }
  ''
    mkdir -p "$out/lib" "$out/libexec"

    cp -a ${lib.getLib wpewebkit}/lib/libWPEWebKit-2.0.so* "$out/lib/"
    if [ -d "${lib.getLib wpewebkit}/lib/wpe-webkit-2.0" ]; then
      cp -a "${lib.getLib wpewebkit}/lib/wpe-webkit-2.0" "$out/lib/"
    fi
    if [ -d "${wpewebkit}/libexec/wpe-webkit-2.0" ]; then
      cp -a "${wpewebkit}/libexec/wpe-webkit-2.0" "$out/libexec/"
    fi

    cp -a ${lib.getLib libwpe}/lib/libwpe-1.0.so* "$out/lib/"
    cp -a ${lib.getLib libwpe-fdo}/lib/libWPEBackend-fdo-1.0.so* "$out/lib/"
    cp -a ${lib.getLib libsoup_3}/lib/libsoup-3.0.so* "$out/lib/"
  ''
