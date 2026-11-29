// Harmless runner used only by the opt-in local Docker interoperability test.
package main

import (
	"io"
	"os"
	"time"
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == "wait" {
		time.Sleep(time.Minute)
		return
	}
	input, err := io.ReadAll(os.Stdin)
	if err != nil || os.Geteuid() != 65534 {
		os.Exit(1)
	}
	dir, err := os.Stat("/input")
	if err != nil || !dir.IsDir() || os.WriteFile("/input/modified", nil, 0600) == nil ||
		os.WriteFile("/work/checked", nil, 0600) != nil {
		os.Exit(2)
	}
	if _, err := os.Stdout.Write(input); err != nil {
		os.Exit(3)
	}
	if len(input) > 0 && input[0] == 7 {
		os.Exit(7)
	}
}
