package main

import (
	"log/slog"
	"os"

	"github.com/fuseone-io/fusescope/cmd"
	"github.com/fuseone-io/fusescope/pkg/instrumentation"
	"github.com/fuseone-io/fusescope/pkg/nativeartifact"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == nativeartifact.IndexWorkerArgument {
		if err := nativeartifact.RunIndexWorker(os.Args[2:], os.Stdin, os.Stdout); err != nil {
			os.Exit(1)
		}
		return
	}

	// initialize logger for logging in the cmd/ package. This logger is different from the logger used in the application.
	logger := instrumentation.NewLogger(instrumentation.Config{Logs: instrumentation.LogsConfig{Level: slog.LevelInfo}})

	// register a list of commands to the root command
	registerServer(cmd.RootCmd, logger)
	cmd.RegisterGenerate(cmd.RootCmd, logger)
	cmd.RegisterMetastore(cmd.RootCmd, logger, sqlstoreProviderFactories, sqlschemaProviderFactories)

	cmd.Execute(logger)
}
