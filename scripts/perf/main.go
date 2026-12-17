// Command git-cdn-perf measures a Git CDN node against its origin with
// standard Git clients. One binary serves the whole test stack:
//
//	origin   a smart-HTTP Git origin: git http-backend run as CGI
//	shim     a delay and bandwidth shim placed in front of the origin
//	stat     the CPU and memory accounting of the container it runs in
//	run      the client driver: generates repositories, runs the scenarios
//	         with real Git clients and writes results.json
//	report   a Markdown report from results.json and the node's log
//	compare  two runs side by side, before and after a change
//
// See docs/testing.md, "Performance scenarios".
package main

import (
	"fmt"
	"os"
)

const usage = `usage: git-cdn-perf <mode> [flags]

  origin   serve bare repositories over smart HTTP
  shim     forward to the origin, delaying headers and limiting bandwidth
  stat     report this container's CPU and memory at /statz
  run      generate repositories and run the scenarios
  report   write a Markdown report from results.json and the node log
  compare  put two runs side by side
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "origin":
		err = originCommand(os.Args[2:])
	case "shim":
		err = shimCommand(os.Args[2:])
	case "stat":
		err = statCommand(os.Args[2:])
	case "run":
		err = runCommand(os.Args[2:])
	case "report":
		err = reportCommand(os.Args[2:])
	case "compare":
		err = compareCommand(os.Args[2:])
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "git-cdn-perf:", err)
		os.Exit(1)
	}
}
