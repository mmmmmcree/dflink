//go:build ignore

// Cross-platform build script for dflink. Works identically on Windows, macOS, and Linux:
//
//	go run ./scripts/build.go                  # builds all targets into ./dist
//	go run ./scripts/build.go -target current  # builds native binary for current host OS/arch
//	go run ./scripts/build.go -target linux/amd64
package main

import (
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

type target struct {
	goos   string
	goarch string
	output string
}

var allTargets = []target{
	{goos: "windows", goarch: "amd64", output: "dflink-windows-amd64.exe"},
	{goos: "linux", goarch: "amd64", output: "dflink-linux-amd64"},
	{goos: "linux", goarch: "arm64", output: "dflink-linux-arm64"},
	{goos: "darwin", goarch: "arm64", output: "dflink-darwin-arm64"},
	{goos: "darwin", goarch: "amd64", output: "dflink-darwin-amd64"},
}

func main() {
	targetFlag := flag.String("target", "all", "build target: all | current | <os>/<arch>")
	outDir := flag.String("out", "dist", "output directory")
	flag.Parse()

	_, selfFile, _, ok := runtime.Caller(0)
	if !ok {
		fatalf("unable to determine script path")
	}
	repoRoot := filepath.Dir(filepath.Dir(selfFile))
	resolvedOut := *outDir
	if !filepath.IsAbs(resolvedOut) {
		resolvedOut = filepath.Join(repoRoot, resolvedOut)
	}

	goBin := findGoBinary()
	if err := os.MkdirAll(resolvedOut, 0o755); err != nil {
		fatalf("mkdir %s: %v", resolvedOut, err)
	}

	targets := resolveTargets(*targetFlag)
	built := make([]string, 0, len(targets))
	for _, t := range targets {
		cgo := "0"
		if t.goos == "darwin" && runtime.GOOS == "darwin" {
			cgo = "1"
		}
		outPath := filepath.Join(resolvedOut, t.output)
		fmt.Printf("Building %s/%s (CGO_ENABLED=%s) -> %s\n", t.goos, t.goarch, cgo, outPath)
		cmd := exec.Command(goBin, "build", "-trimpath", "-ldflags=-s -w", "-o", outPath, "./cmd/dflink")
		cmd.Dir = repoRoot
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		cmd.Env = append(os.Environ(),
			"GOOS="+t.goos,
			"GOARCH="+t.goarch,
			"CGO_ENABLED="+cgo,
		)
		if err := cmd.Run(); err != nil {
			fatalf("build failed for %s/%s: %v", t.goos, t.goarch, err)
		}
		if t.goos == "darwin" && runtime.GOOS != "darwin" {
			fmt.Printf("  note: cross-compiled %s with CGO_ENABLED=0 (network/CLI works; run `go run ./scripts/build.go -target current` on macOS for native CoreGraphics input)\n", t.output)
		}
		built = append(built, outPath)
	}

	fmt.Println("\nBuild artifacts:")
	for _, p := range built {
		if info, err := os.Stat(p); err == nil {
			fmt.Printf("  %-30s %10d bytes\n", filepath.Base(p), info.Size())
		}
	}
}

func resolveTargets(spec string) []target {
	spec = strings.ToLower(strings.TrimSpace(spec))
	switch spec {
	case "all", "":
		return allTargets
	case "current", "host":
		ext := ""
		if runtime.GOOS == "windows" {
			ext = ".exe"
		}
		return []target{{
			goos:   runtime.GOOS,
			goarch: runtime.GOARCH,
			output: fmt.Sprintf("dflink-%s-%s%s", runtime.GOOS, runtime.GOARCH, ext),
		}}
	default:
		parts := strings.Split(spec, "/")
		if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
			fatalf("invalid -target %q (expected all | current | <os>/<arch>)", spec)
		}
		ext := ""
		if parts[0] == "windows" {
			ext = ".exe"
		}
		return []target{{
			goos:   parts[0],
			goarch: parts[1],
			output: fmt.Sprintf("dflink-%s-%s%s", parts[0], parts[1], ext),
		}}
	}
}

func findGoBinary() string {
	if p, err := exec.LookPath("go"); err == nil {
		return p
	}
	if runtime.GOOS == "windows" {
		fallback := `C:\Program Files\Go\bin\go.exe`
		if _, err := os.Stat(fallback); err == nil {
			return fallback
		}
	}
	fatalf("go binary not found in PATH")
	return ""
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "error: "+format+"\n", args...)
	os.Exit(1)
}
