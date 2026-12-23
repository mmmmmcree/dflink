//go:build ignore

// Cross-platform build script for dflink. Works identically on Windows, macOS, and Linux:
//
//	go run ./scripts/build.go                  # builds all targets into ./dist
//	go run ./scripts/build.go -target current  # builds native binary for current host OS/arch
//	go run ./scripts/build.go -install         # builds current target and registers `dflink` in PATH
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
	{goos: "windows", goarch: "386", output: "dflink-windows-386.exe"},
	{goos: "linux", goarch: "amd64", output: "dflink-linux-amd64"},
	{goos: "linux", goarch: "arm64", output: "dflink-linux-arm64"},
	{goos: "darwin", goarch: "arm64", output: "dflink-darwin-arm64"},
	{goos: "darwin", goarch: "amd64", output: "dflink-darwin-amd64"},
}

func main() {
	targetFlag := flag.String("target", "all", "build target: all | current | <os>/<arch>")
	outDir := flag.String("out", "dist", "output directory")
	doInstall := flag.Bool("install", false, "after building, register `dflink` command in PATH")
	installDir := flag.String("install-dir", "", "optional custom install directory for -install")
	installSystem := flag.Bool("system", false, "install system-wide when -install is set")
	updateShell := flag.Bool("update-shell", false, "unix: update shell profile PATH when -install is set")
	versionFlag := flag.String("version", "", "version string to embed via -ldflags (defaults to env DFLINK_VERSION, git tag, or dev)")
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

	ver := resolveVersion(repoRoot, *versionFlag)
	commit := resolveGitCommit(repoRoot)
	ldflags := fmt.Sprintf("-s -w -X dflink/internal/version.Version=%s", ver)
	if commit != "" {
		ldflags += fmt.Sprintf(" -X dflink/internal/version.Commit=%s", commit)
	}
	fmt.Printf("Version: %s", ver)
	if commit != "" {
		fmt.Printf(" (commit %s)", commit)
	}
	fmt.Println()

	spec := *targetFlag
	if *doInstall && (strings.TrimSpace(spec) == "" || strings.EqualFold(strings.TrimSpace(spec), "all")) {
		spec = "current"
	}

	targets := resolveTargets(spec)
	built := make([]string, 0, len(targets))
	var hostBinary string
	for _, t := range targets {
		cgo := "0"
		extraEnv := []string{}
		if t.goos == "darwin" && runtime.GOOS == "darwin" {
			cgo = "1"
			extraEnv = append(extraEnv,
				"MACOSX_DEPLOYMENT_TARGET=12.0",
				"CGO_CFLAGS=-mmacosx-version-min=12.0",
				"CGO_LDFLAGS=-mmacosx-version-min=12.0",
			)
			if t.goarch != runtime.GOARCH {
				clangArch := t.goarch
				if clangArch == "amd64" {
					clangArch = "x86_64"
				}
				extraEnv = append(extraEnv,
					"CC=clang -arch "+clangArch,
					"CXX=clang++ -arch "+clangArch,
				)
			}
		}
		outPath := filepath.Join(resolvedOut, t.output)
		fmt.Printf("Building %s/%s (CGO_ENABLED=%s) -> %s\n", t.goos, t.goarch, cgo, outPath)
		cmd := exec.Command(goBin, "build", "-trimpath", "-ldflags="+ldflags, "-o", outPath, "./cmd/dflink")
		cmd.Dir = repoRoot
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		cmd.Env = append(os.Environ(),
			"GOOS="+t.goos,
			"GOARCH="+t.goarch,
			"CGO_ENABLED="+cgo,
		)
		cmd.Env = append(cmd.Env, extraEnv...)
		if err := cmd.Run(); err != nil {
			fatalf("build failed for %s/%s: %v", t.goos, t.goarch, err)
		}
		if t.goos == "darwin" && runtime.GOOS != "darwin" {
			fmt.Printf("  note: cross-compiled %s with CGO_ENABLED=0 (network/CLI works; run `go run ./scripts/build.go -target current` on macOS for native CoreGraphics input)\n", t.output)
		}
		if t.goos == runtime.GOOS && t.goarch == runtime.GOARCH {
			hostBinary = outPath
		}
		built = append(built, outPath)
	}

	fmt.Println("\nBuild artifacts:")
	for _, p := range built {
		if info, err := os.Stat(p); err == nil {
			fmt.Printf("  %-30s %10d bytes\n", filepath.Base(p), info.Size())
		}
	}

	if *doInstall {
		if hostBinary == "" {
			fatalf("-install requires building the host target (%s/%s)", runtime.GOOS, runtime.GOARCH)
		}
		args := []string{"install"}
		if *installDir != "" {
			args = append(args, "--dir", *installDir)
		}
		if *installSystem {
			args = append(args, "--system")
		}
		if *updateShell {
			args = append(args, "--update-shell")
		}
		fmt.Printf("\nInstalling CLI via %s %s\n", filepath.Base(hostBinary), strings.Join(args, " "))
		cmd := exec.Command(hostBinary, args...)
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			fatalf("install failed: %v", err)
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

func resolveVersion(repoRoot, explicit string) string {
	if v := strings.TrimSpace(explicit); v != "" {
		return v
	}
	if v := strings.TrimSpace(os.Getenv("DFLINK_VERSION")); v != "" {
		return v
	}
	cmd := exec.Command("git", "describe", "--tags", "--exact-match")
	cmd.Dir = repoRoot
	if out, err := cmd.Output(); err == nil {
		if v := strings.TrimSpace(string(out)); v != "" {
			return v
		}
	}
	return "dev"
}

func resolveGitCommit(repoRoot string) string {
	cmd := exec.Command("git", "rev-parse", "--short", "HEAD")
	cmd.Dir = repoRoot
	if out, err := cmd.Output(); err == nil {
		return strings.TrimSpace(string(out))
	}
	return ""
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "error: "+format+"\n", args...)
	os.Exit(1)
}
