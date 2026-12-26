// Package admin implements the configuration and credential operations behind
// the smokeping administrative subcommands.
//
// Functions return structured results and errors instead of printing or
// exiting, so cmd/smokeping keeps only flag parsing, output formatting and exit
// status selection.
package admin
