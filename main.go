package main

import (
	"os"
	"runtime/debug"

	"github.com/PixiBixi/kubectl-klens/internal/cli"

	_ "k8s.io/client-go/plugin/pkg/client/auth" // register oidc/gcp/azure/exec auth providers
)

var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
)

func main() {
	// klens keeps nearly all it allocates until exit, so a GC cycle mostly re-marks
	// live objects: 400 cuts CPU ~20% for ~4% RSS (openwiki/performance.md). An
	// explicit GOGC still wins.
	if os.Getenv("GOGC") == "" {
		debug.SetGCPercent(400)
	}
	app := cli.NewApp(cli.BuildInfo{Version: version, Commit: commit, Date: date})
	os.Exit(app.Run(os.Args[1:]))
}
