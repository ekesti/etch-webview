// Command etch-webview-gen generates strongly-typed Go bridge bindings and
// strict TypeScript clients from annotated Go interfaces using only the Go
// standard library and ekesti.dev/etch-webview/bridge/tsgen.
//
// Supported doc-comment directives on Go interfaces and types:
//   - //webview:host [prefix=...] [name=...]          JS -> Go RPC interface
//   - //webview:client [prefix=...] [name=...]        Go -> JS RPC interface
//   - //webview:events [prefix=...] [name=...]        Go -> JS events interface
//   - //webview:client-events [prefix=...] [name=...] JS -> Go events interface
//   - //webview:name <wireName>                       Per-method wire name override
//   - //webview:enum                                  Explicit enum inclusion
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"ekesti.dev/etch-webview/bridge/tsgen"
)

func main() {
	if err := run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintf(os.Stderr, "etch-webview-gen: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("etch-webview-gen", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var (
		dir            = fs.String("dir", ".", "Go package directory to scan for //webview:* directives")
		goOut          = fs.String("go", "", "output path for generated Go bindings")
		tsOut          = fs.String("ts", "", "output path for generated TypeScript client")
		contractName   = fs.String("name", "", "override generated contract / TypeScript client name")
		pkgOverride    = fs.String("pkg", "", "override generated Go package name")
		check          = fs.Bool("check", false, "verify generated files on disk match without writing (for CI)")
		includeAmbient = fs.Bool("include-ambient", true, "include ambient EtchWebViewBridge and Window.__etchWebView declarations in generated TS")
	)

	if err := fs.Parse(args); err != nil {
		return err
	}
	if *goOut == "" && *tsOut == "" {
		return errors.New("at least one of -go or -ts must be specified")
	}

	parsed, err := parsePackage(parseOptions{
		Dir:          *dir,
		ContractName: *contractName,
		SkipFile:     *goOut,
	})
	if err != nil {
		return err
	}

	var goSrc, tsSrc []byte
	if *goOut != "" {
		goSrc, err = emitGo(parsed, *pkgOverride)
		if err != nil {
			return fmt.Errorf("generate Go: %w", err)
		}
	}
	if *tsOut != "" {
		tsSrc, err = tsgen.EmitTS(parsed.Schema, tsgen.Options{
			OmitAmbient: !*includeAmbient,
		})
		if err != nil {
			return fmt.Errorf("generate TypeScript: %w", err)
		}
	}

	if *check {
		var driftErrs []error
		if *goOut != "" {
			if err := tsgen.CheckFile(*goOut, goSrc); err != nil {
				driftErrs = append(driftErrs, fmt.Errorf("Go bindings drift (%s): %w", *goOut, err))
			}
		}
		if *tsOut != "" {
			if err := tsgen.CheckFile(*tsOut, tsSrc); err != nil {
				driftErrs = append(driftErrs, fmt.Errorf("TypeScript bindings drift (%s): %w", *tsOut, err))
			}
		}
		if len(driftErrs) > 0 {
			return errors.Join(driftErrs...)
		}
		return nil
	}

	if *goOut != "" {
		if err := tsgen.WriteFile(*goOut, goSrc); err != nil {
			return fmt.Errorf("write Go bindings: %w", err)
		}
	}
	if *tsOut != "" {
		if err := tsgen.WriteFile(*tsOut, tsSrc); err != nil {
			return fmt.Errorf("write TypeScript bindings: %w", err)
		}
	}
	_ = stdout
	return nil
}
