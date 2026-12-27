// mink is the command-line interface for the go-mink event sourcing library.
//
// Usage:
//
//	mink <command> [flags]
//
// Commands:
//
//	init        Initialize a new mink project
//	generate    Generate code scaffolding (aggregates, events, projections)
//	migrate     Manage database migrations
//	db          Check PostgreSQL readiness, create a database or stream a dump
//	projection  Manage event projections
//	stream      Inspect and manage event streams
//	events      Read the filtered event feed
//	gdpr        Inspect subject data and plan governance actions
//	schema      Generate and manage database schema
//	diagnose    Run diagnostic checks on your setup
//	version     Show version information
//
// Examples:
//
//	# Initialize a new project
//	mink init my-project
//
//	# Generate an aggregate with events
//	mink generate aggregate Order --events Created,ItemAdded,Shipped
//
//	# Run database migrations
//	mink migrate up
//
//	# Check projection status
//	mink projection list
//
//	# Run diagnostics
//	mink diagnose
package main

import (
	"os"

	"go-mink.dev"
	"go-mink.dev/cli/commands"

	// Register PostgreSQL driver
	_ "github.com/jackc/pgx/v5/stdlib"
)

// Build information (set via ldflags)
var (
	version   string
	commit    = "none"
	buildDate = "unknown"
)

func configureBuildInfo() {
	commands.Version = version
	if commands.Version == "" {
		commands.Version = mink.Version()
	}
	commands.Commit = commit
	commands.BuildDate = buildDate
}

func main() {
	configureBuildInfo()
	if err := commands.Execute(); err != nil {
		os.Exit(commands.ExitCode(err))
	}
}
