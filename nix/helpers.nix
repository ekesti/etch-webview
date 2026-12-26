{ pkgs }:

let
  inherit (pkgs) lib;
  isLinux = pkgs.stdenv.hostPlatform.isLinux;

  wv-probe = pkgs.writeShellApplication {
    name = "wv-probe";
    runtimeInputs = [
      pkgs.go_1_27
      pkgs.coreutils
    ]
    ++ lib.optionals isLinux [
      pkgs.vulkan-tools
    ];
    text = ''
      set -euo pipefail

      echo "=== etch-webview environment ==="
      echo "go:          $(go version)"
      echo "CGO_ENABLED: ''${CGO_ENABLED:-<unset>}"
      echo "GOTOOLCHAIN: ''${GOTOOLCHAIN:-<unset>}"

      if [ "$(uname -s)" = "Linux" ]; then
        echo ""
        echo "=== Linux WPE / graphics ==="
        echo "ETCH_WPE_LIB_DIR:            ''${ETCH_WPE_LIB_DIR:-<unset>}"
        echo "WEBKIT_EXEC_PATH:            ''${WEBKIT_EXEC_PATH:-<unset>}"
        echo "WEBKIT_INJECTED_BUNDLE_PATH: ''${WEBKIT_INJECTED_BUNDLE_PATH:-<unset>}"
        echo "GIO_EXTRA_MODULES:           ''${GIO_EXTRA_MODULES:-<unset>}"
        echo "WAYLAND_DISPLAY:             ''${WAYLAND_DISPLAY:-<unset>}"
        echo "DISPLAY:                     ''${DISPLAY:-<unset>}"
        echo "LIBGL_ALWAYS_SOFTWARE:       ''${LIBGL_ALWAYS_SOFTWARE:-<unset>}"

        if [ -d /dev/dri ]; then
          drm_nodes=""
          for node in /dev/dri/*; do
            [ -e "$node" ] || continue
            drm_nodes="''${drm_nodes}''${drm_nodes:+ }$(basename "$node")"
          done
          echo "DRM nodes:                   ''${drm_nodes:-<none>}"
        else
          echo "DRM nodes:                   <none>"
        fi

        if command -v ldconfig >/dev/null 2>&1; then
          wpe_ld="$(ldconfig -p 2>/dev/null | awk '/libWPEWebKit-2\.0\.so/{print $NF; exit}' || true)"
          echo "ldconfig WPEWebKit:          ''${wpe_ld:-<not in ld.so.cache>}"
        fi

        if command -v vulkaninfo >/dev/null 2>&1; then
          vk_summary="$(vulkaninfo --summary 2>/dev/null | grep -E 'deviceName|apiVersion|driverName' | head -n 6 || true)"
          if [ -n "$vk_summary" ]; then
            echo "Vulkan:"
            printf '%s\n' "$vk_summary"
          else
            echo "Vulkan:                      <unavailable or headless>"
          fi
        fi
      fi

      if [ -f go.mod ] && [ -d engine ]; then
        echo ""
        echo "=== engine.Probe() ==="
        CGO_ENABLED=0 go test -v -count=1 -run 'Test(Darwin|Linux|Windows)Probe' ./engine
      fi
    '';
  };

  wv-test = pkgs.writeShellApplication {
    name = "wv-test";
    runtimeInputs = [
      pkgs.go_1_27
      pkgs.coreutils
    ];
    text = ''
            set -euo pipefail

            headless=0
            software=0
            quick=0
            extra=()

            while [ $# -gt 0 ]; do
              case "$1" in
                --headless) headless=1 ;;
                --software) software=1 ;;
                --quick) quick=1 ;;
                -h|--help)
                  cat <<'EOF'
      Usage: wv-test [--headless] [--software] [--quick] [-- <go test args...>]

        --headless  Unset WAYLAND_DISPLAY/DISPLAY on Linux (offscreen WPE testing)
        --software  Force llvmpipe software GL on Linux (LIBGL_ALWAYS_SOFTWARE=1)
        --quick     Skip the CGO_ENABLED=1 -race pass
      EOF
                  exit 0
                  ;;
                --)
                  shift
                  extra+=("$@")
                  break
                  ;;
                *)
                  extra+=("$1")
                  ;;
              esac
              shift
            done

            if [ "$headless" -eq 1 ]; then
              unset WAYLAND_DISPLAY DISPLAY
              if [ -z "''${XDG_RUNTIME_DIR:-}" ] || [ ! -d "$XDG_RUNTIME_DIR" ]; then
                uid="$(id -u)"
                XDG_RUNTIME_DIR="''${TMPDIR:-/tmp}/etch-webview-runtime-$uid"
                export XDG_RUNTIME_DIR
                mkdir -p "$XDG_RUNTIME_DIR"
                chmod 700 "$XDG_RUNTIME_DIR"
              fi
            fi

            if [ "$software" -eq 1 ]; then
              export LIBGL_ALWAYS_SOFTWARE=1
              export GALLIUM_DRIVER=llvmpipe
            fi

            echo "=== gofmt ==="
            unformatted="$(gofmt -l .)"
            if [ -n "$unformatted" ]; then
              printf 'Unformatted Go files:\n%s\n' "$unformatted" >&2
              exit 1
            fi

            echo "=== architecture & c0 FFI guards ==="
            CGO_ENABLED=0 go test -count=1 -run 'TestLayerImportDAG|TestEngineNoStaleFFI' .

            echo "=== CGO_ENABLED=0 go test ==="
            CGO_ENABLED=0 go test -count=1 "''${extra[@]}" ./...

            if [ "$quick" -eq 0 ]; then
              echo "=== CGO_ENABLED=1 go test -race ==="
              CGO_ENABLED=1 go test -race -count=1 "''${extra[@]}" ./...
            fi
    '';
  };

  wv-cross = pkgs.writeShellApplication {
    name = "wv-cross";
    runtimeInputs = [
      pkgs.go_1_27
      pkgs.gnugrep
    ];
    text = ''
      set -euo pipefail

      echo "=== go mod verify ==="
      CGO_ENABLED=0 go mod verify

      echo "=== check public APIs only ==="
      if go list -f '{{range .Imports}}{{$.ImportPath}} -> {{.}}{{"\n"}}{{end}}' ./... | grep -E ' -> ekesti\.dev/etch/internal/'; then
        echo "error: packages must not import ekesti.dev/etch/internal/" >&2
        exit 1
      fi

      echo "=== architecture & c0 FFI guards ==="
      CGO_ENABLED=0 go test -v -count=1 -run 'TestLayerImportDAG|TestEngineNoStaleFFI' .

      for os in linux darwin windows; do
        for arch in amd64 arm64; do
          echo "=== build & vet $os/$arch ==="
          CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" go build ./...
          CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" go vet ./...
        done
      done
    '';
  };

  wv-bundle-wpe = pkgs.writeShellApplication {
    name = "wv-bundle-wpe";
    runtimeInputs = [
      pkgs.coreutils
      pkgs.findutils
    ];
    text = ''
            set -euo pipefail

            if [ "''${1:-}" = "-h" ] || [ "''${1:-}" = "--help" ]; then
              cat <<'EOF'
      Usage: wv-bundle-wpe [OUT_DIR] [SRC_LIB_DIR]

      Stages a self-contained $ORIGIN/wpe runtime bundle (default OUT_DIR: ./dist/wpe)
      with libWPEWebKit-2.0, companion WPE/Soup libraries, and wpe-webkit-2.0 helper
      processes so an Etch Linux binary discovers WPE automatically via $ORIGIN/wpe/lib.
      EOF
              exit 0
            fi

            out_dir="''${1:-./dist/wpe}"
            src_lib="''${2:-''${ETCH_WPE_LIB_DIR:-}}"

            arch="$(uname -m)"
            case "$arch" in
              x86_64) multiarch="x86_64-linux-gnu" ;;
              aarch64|arm64) multiarch="aarch64-linux-gnu" ;;
              *) multiarch="" ;;
            esac

            if [ -z "$src_lib" ]; then
              for d in \
                "$HOME/.local/wpe/lib" \
                "$HOME/.local/wpe/root/usr/lib/$multiarch" \
                "/usr/lib/$multiarch" \
                "/usr/lib64" \
                "/usr/lib"
              do
                if [ -r "$d/libWPEWebKit-2.0.so.1" ] || [ -r "$d/libWPEWebKit-2.0.so" ]; then
                  src_lib="$d"
                  break
                fi
              done
            fi

            if [ -z "$src_lib" ] || [ ! -d "$src_lib" ]; then
              echo "error: could not locate libWPEWebKit-2.0.so.1; pass SRC_LIB_DIR or set ETCH_WPE_LIB_DIR" >&2
              exit 1
            fi

            prefix="$(dirname "$src_lib")"
            mkdir -p "$out_dir/lib" "$out_dir/libexec"

            copy_glob() {
              local dir="$1"
              local pat="$2"
              local dst="$3"
              find "$dir" -maxdepth 1 -name "$pat" -exec cp -a {} "$dst/" \;
            }

            copy_glob "$src_lib" 'libWPEWebKit-2.0.so*' "$out_dir/lib"
            copy_glob "$src_lib" 'libwpe-1.0.so*' "$out_dir/lib"
            copy_glob "$src_lib" 'libWPEBackend-fdo-1.0.so*' "$out_dir/lib"
            copy_glob "$src_lib" 'libsoup-3.0.so*' "$out_dir/lib"

            for exec_dir in \
              "''${WEBKIT_EXEC_PATH:-}" \
              "$src_lib/wpe-webkit-2.0" \
              "$prefix/libexec/wpe-webkit-2.0"
            do
              if [ -n "$exec_dir" ] && [ -d "$exec_dir" ]; then
                rm -rf "$out_dir/libexec/wpe-webkit-2.0"
                cp -a "$exec_dir" "$out_dir/libexec/wpe-webkit-2.0"
                break
              fi
            done

            for bundle_dir in \
              "''${WEBKIT_INJECTED_BUNDLE_PATH:-}" \
              "$src_lib/wpe-webkit-2.0/injected-bundle" \
              "$prefix/lib/wpe-webkit-2.0/injected-bundle"
            do
              if [ -n "$bundle_dir" ] && [ -d "$bundle_dir" ]; then
                mkdir -p "$out_dir/lib/wpe-webkit-2.0"
                rm -rf "$out_dir/lib/wpe-webkit-2.0/injected-bundle"
                cp -a "$bundle_dir" "$out_dir/lib/wpe-webkit-2.0/injected-bundle"
                break
              fi
            done

            echo "Staged WPE bundle at $out_dir (from $src_lib):"
            find "$out_dir/lib" -maxdepth 1 -mindepth 1 -print | sort
    '';
  };
in
[
  wv-probe
  wv-test
  wv-cross
]
++ lib.optionals isLinux [
  wv-bundle-wpe
]
