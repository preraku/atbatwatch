// Command atbatwatch runs the AtBatWatch API server and background workers.
// Subcommands: run-api, run-poller, run-fanout, run-delivery, and one-shot tools.
package main

import (
	"fmt"
	"os"

	"github.com/preraku/atbatwatch/internal/api"
	"github.com/preraku/atbatwatch/internal/delivery"
	"github.com/preraku/atbatwatch/internal/fanout"
	"github.com/preraku/atbatwatch/internal/poller"
)

func main() {
	args := os.Args[1:]
	if len(args) > 0 && args[0] == "atbatwatch" {
		args = args[1:]
	}
	if len(args) == 0 {
		printHelp()
		return
	}

	switch args[0] {
	case "run-api":
		api.Main(args)
	case "run-poller", "poll-once", "parse-diff-patch":
		poller.Main(args)
	case "run-fanout", "fanout-once":
		fanout.Main(args)
	case "run-delivery", "delivery-once":
		delivery.Main(args)
	case "--help", "-h", "help":
		printHelp()
	default:
		fmt.Fprintf(os.Stderr, "unknown command: %s\n", args[0])
		printHelp()
		os.Exit(1)
	}
}

func printHelp() {
	fmt.Println("Usage: atbatwatch <command>")
	fmt.Println()
	fmt.Println("Available commands:")
	fmt.Println("  run-api           Run the HTTP API server")
	fmt.Println("  run-poller        Run the MLB polling loop")
	fmt.Println("  poll-once         Run one poll cycle and exit")
	fmt.Println("  parse-diff-patch  Parse a diffPatch response and print JSON")
	fmt.Println("  run-fanout        Run the fanout worker")
	fmt.Println("  fanout-once       Drain pending transitions once and exit")
	fmt.Println("  run-delivery      Run the delivery worker")
	fmt.Println("  delivery-once     Drain pending deliveries once and exit")
}
