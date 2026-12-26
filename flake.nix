{
  description = "Etch WebView - pure-Go cross-platform system WebView for Etch";

  inputs.nixpkgs.url = "github:NixOS/nixpkgs/nixpkgs-unstable";

  outputs =
    { self, nixpkgs }:
    let
      linuxSystems = [
        "x86_64-linux"
        "aarch64-linux"
      ];
      devSystems = linuxSystems ++ [
        "aarch64-darwin"
      ];
      forLinuxSystems = nixpkgs.lib.genAttrs linuxSystems;
      forDevSystems = nixpkgs.lib.genAttrs devSystems;

      mkRuntimeLibs = pkgs: import ./nix/runtime-libraries.nix { inherit pkgs; };
      mkWpeWebKit = pkgs: pkgs.callPackage ./nix/wpewebkit.nix { };
      mkWpeBundle =
        pkgs: wpewebkit:
        pkgs.callPackage ./nix/wpe-bundle.nix {
          inherit wpewebkit;
        };

      mkDevShell =
        {
          pkgs,
          wpewebkit ? null,
          headless ? false,
        }:
        let
          inherit (pkgs) lib;
          isLinux = pkgs.stdenv.hostPlatform.isLinux;
          isDarwin = pkgs.stdenv.hostPlatform.isDarwin;

          runtimeLibs = lib.optionals isLinux (mkRuntimeLibs pkgs);
          helpers = import ./nix/helpers.nix { inherit pkgs; };
          fontsConf = lib.optionalString isLinux (
            pkgs.makeFontsConf {
              fontDirectories = [ pkgs.dejavu_fonts ];
            }
          );

          multiarch =
            if pkgs.stdenv.hostPlatform.isAarch64 then
              "aarch64-linux-gnu"
            else if pkgs.stdenv.hostPlatform.isx86_64 then
              "x86_64-linux-gnu"
            else
              "";

          linuxLibPath = lib.makeLibraryPath (lib.optional (wpewebkit != null) wpewebkit ++ runtimeLibs);
        in
        pkgs.mkShell (
          {
            packages =
              (with pkgs; [
                go_1_27
                gotools
                golangci-lint
                gopls
                jq
                nixfmt-tree
                vulkan-loader
                vulkan-validation-layers
              ])
              ++ helpers
              ++ lib.optionals isDarwin [
                pkgs.moltenvk
              ]
              ++ lib.optionals isLinux (
                with pkgs;
                [
                  pkg-config
                  patchelf
                  bubblewrap
                  xdg-dbus-proxy
                  vulkan-tools
                  glib-networking
                  cacert
                  fontconfig
                ]
                ++ lib.optional (wpewebkit != null) wpewebkit
              );

            GOTOOLCHAIN = "go1.27.3+auto";
            CGO_ENABLED = "0";
            VK_LAYER_PATH = "${pkgs.vulkan-validation-layers}/share/vulkan/explicit_layer.d";
          }
          // lib.optionalAttrs isDarwin {
            VK_ICD_FILENAMES = "${pkgs.moltenvk}/share/vulkan/icd.d/MoltenVK_icd.json";
            VULKAN_LIB = "${pkgs.vulkan-loader}/lib/libvulkan.1.dylib";
            DYLD_LIBRARY_PATH = "${pkgs.vulkan-loader}/lib:${pkgs.moltenvk}/lib:${pkgs.vulkan-validation-layers}/lib";
          }
          // lib.optionalAttrs isLinux (
            {
              GIO_EXTRA_MODULES = "${pkgs.glib-networking}/lib/gio/modules";
            }
            // lib.optionalAttrs (wpewebkit != null) {
              ETCH_WPE_LIB_DIR = "${wpewebkit}/lib";
              WEBKIT_EXEC_PATH = "${wpewebkit}/libexec/wpe-webkit-2.0";
              WEBKIT_INJECTED_BUNDLE_PATH = "${wpewebkit}/lib/wpe-webkit-2.0/injected-bundle";
            }
            // lib.optionalAttrs headless {
              LIBGL_ALWAYS_SOFTWARE = "1";
              GALLIUM_DRIVER = "llvmpipe";
            }
          )
          // {
            shellHook = lib.optionalString isLinux ''
              # Keep NixOS /run/opengl-driver/lib first so hardware Vulkan/EGL/DMA-BUF work.
              export LD_LIBRARY_PATH="/run/opengl-driver/lib:${linuxLibPath}''${LD_LIBRARY_PATH:+:$LD_LIBRARY_PATH}"

              if [ -z "''${SSL_CERT_FILE:-}" ] && [ -r "${pkgs.cacert}/etc/ssl/certs/ca-bundle.crt" ]; then
                export SSL_CERT_FILE="${pkgs.cacert}/etc/ssl/certs/ca-bundle.crt"
              fi

              if [ -z "''${FONTCONFIG_FILE:-}" ] && [ ! -r /etc/fonts/fonts.conf ]; then
                export FONTCONFIG_FILE="${fontsConf}"
              fi

              ${lib.optionalString (wpewebkit == null) ''
                # Auto-discover a local user WPE WebKit prefix (e.g. ~/.local/wpe) when
                # ETCH_WPE_LIB_DIR is not explicitly configured.
                if [ -z "''${ETCH_WPE_LIB_DIR:-}" ]; then
                  for _wpe_dir in \
                    "$HOME/.local/wpe/lib" \
                    "$HOME/.local/wpe/root/usr/lib/${multiarch}"
                  do
                    if [ -r "$_wpe_dir/libWPEWebKit-2.0.so.1" ] || [ -r "$_wpe_dir/libWPEWebKit-2.0.so" ]; then
                      export ETCH_WPE_LIB_DIR="$_wpe_dir"
                      export LD_LIBRARY_PATH="$_wpe_dir:$LD_LIBRARY_PATH"
                      break
                    fi
                  done
                  unset _wpe_dir
                fi

                if [ -n "''${ETCH_WPE_LIB_DIR:-}" ]; then
                  _wpe_prefix="$(dirname "$ETCH_WPE_LIB_DIR")"
                  if [ -z "''${WEBKIT_EXEC_PATH:-}" ]; then
                    for _exec_dir in \
                      "$ETCH_WPE_LIB_DIR/wpe-webkit-2.0" \
                      "$_wpe_prefix/libexec/wpe-webkit-2.0"
                    do
                      if [ -d "$_exec_dir" ]; then
                        export WEBKIT_EXEC_PATH="$_exec_dir"
                        break
                      fi
                    done
                    unset _exec_dir
                  fi
                  if [ -z "''${WEBKIT_INJECTED_BUNDLE_PATH:-}" ]; then
                    for _bundle_dir in \
                      "$ETCH_WPE_LIB_DIR/wpe-webkit-2.0/injected-bundle" \
                      "$_wpe_prefix/lib/wpe-webkit-2.0/injected-bundle"
                    do
                      if [ -d "$_bundle_dir" ]; then
                        export WEBKIT_INJECTED_BUNDLE_PATH="$_bundle_dir"
                        break
                      fi
                    done
                    unset _bundle_dir
                  fi
                  unset _wpe_prefix
                fi
              ''}

              ${lib.optionalString headless ''
                unset WAYLAND_DISPLAY DISPLAY
                if [ -z "''${XDG_RUNTIME_DIR:-}" ] || [ ! -d "$XDG_RUNTIME_DIR" ]; then
                  _etch_uid="$(id -u)"
                  XDG_RUNTIME_DIR="''${TMPDIR:-/tmp}/etch-webview-runtime-$_etch_uid"
                  export XDG_RUNTIME_DIR
                  unset _etch_uid
                  mkdir -p "$XDG_RUNTIME_DIR"
                  chmod 700 "$XDG_RUNTIME_DIR"
                fi
              ''}
            '';
          }
        );
    in
    {
      packages = forLinuxSystems (
        system:
        let
          pkgs = nixpkgs.legacyPackages.${system};
          wpewebkit = mkWpeWebKit pkgs;
          wpe-bundle = mkWpeBundle pkgs wpewebkit;
        in
        {
          inherit wpewebkit wpe-bundle;
          default = wpewebkit;
        }
      );

      devShells = forDevSystems (
        system:
        let
          pkgs = nixpkgs.legacyPackages.${system};
          isLinux = pkgs.stdenv.hostPlatform.isLinux;
        in
        {
          default = mkDevShell { inherit pkgs; };
        }
        // nixpkgs.lib.optionalAttrs isLinux {
          wpe = mkDevShell {
            inherit pkgs;
            wpewebkit = self.packages.${system}.wpewebkit;
          };
          headless = mkDevShell {
            inherit pkgs;
            headless = true;
          };
        }
      );

      overlays.default =
        final: prev:
        nixpkgs.lib.optionalAttrs prev.stdenv.hostPlatform.isLinux (
          let
            wpewebkit = mkWpeWebKit final;
          in
          {
            inherit wpewebkit;
            wpe-bundle = mkWpeBundle final wpewebkit;
            etchWebviewRuntimeLibs = mkRuntimeLibs final;
          }
        );

      formatter = forDevSystems (system: nixpkgs.legacyPackages.${system}.nixfmt-tree);
    };
}
