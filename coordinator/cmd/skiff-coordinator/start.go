package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"

	live "coordinator/internal/coordinator"
	"coordinator/internal/protocol"
)

func start(args []string, out, diagnostics io.Writer) int {
	if len(args) < 4 {
		fmt.Fprintln(diagnostics, "run SCRIPT LAUNCHER GENERATION NODE...")
		return 2
	}
	value := func(k string, fallback int) (int, error) {
		s := os.Getenv(k)
		if s == "" {
			return fallback, nil
		}
		return strconv.Atoi(s)
	}
	concurrency, e := value("SKIFF_STARTUP_CONCURRENCY", 8)
	if e != nil || concurrency < 1 || concurrency > 64 {
		fmt.Fprintln(diagnostics, "SKIFF_STARTUP_CONCURRENCY must be 1–64")
		return 2
	}
	bootstrap, e := value("SKIFF_BOOTSTRAP_TIMEOUT", 300)
	if e != nil || bootstrap < 1 || bootstrap > 9999 {
		fmt.Fprintln(diagnostics, "SKIFF_BOOTSTRAP_TIMEOUT must be 1–9999 seconds")
		return 2
	}
	imagePrepare, e := value("SKIFF_IMAGE_PREPARE_TIMEOUT", 600)
	if e != nil || imagePrepare < 1 || imagePrepare > 86400 {
		fmt.Fprintln(diagnostics, "SKIFF_IMAGE_PREPARE_TIMEOUT must be 1–86400 seconds")
		return 2
	}
	c := protocol.Config{
		Version: protocol.Version, Generation: args[2], Nodes: args[3:], Launcher: args[1],
		ScriptPath: args[0], StateDir: filepath.Join(os.Getenv("HOME"), ".skiff"),
		ScratchDir: os.Getenv("SKIFF_TMP_DIR"), Concurrency: concurrency,
		ProbeRoutes:             os.Getenv("SKIFF_UPLINK_MTU") == "" || os.Getenv("SKIFF_MTU_SOURCE") == "default",
		FullPreflight:           os.Getenv("SKIFF_PREFLIGHT") == "full",
		OperationTimeoutSeconds: 30, ImagePrepareTimeoutSeconds: imagePrepare,
		BootstrapTimeoutSeconds: bootstrap, CleanupTimeoutSeconds: 180, PollIntervalMilliseconds: 1000,
	}
	executable, e := os.Executable()
	if e != nil {
		fmt.Fprintln(diagnostics, e)
		return 1
	}
	if !filepath.IsAbs(c.ScratchDir) || filepath.Clean(c.ScratchDir) != c.ScratchDir || c.ScratchDir == "/" {
		fmt.Fprintln(diagnostics, "SKIFF_TMP_DIR must be an absolute path, clean and non-root")
		return 1
	}
	return live.Run(c, executable, out, diagnostics)
}
