// Command pipe is the only program in the pipe container. See internal/pipe.
package main

import (
	"fmt"
	"os"

	"github.com/shubham-sri/agentos/internal/pipe"
)

func main() {
	if err := pipe.Serve(os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "pipe:", err)
		os.Exit(1)
	}
}
