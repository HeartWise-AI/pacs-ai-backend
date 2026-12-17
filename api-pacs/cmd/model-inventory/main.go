// Command model-inventory reads a single local, projected snapshot on stdin.
// It does not connect to PACS-AI, Docker, Firestore or PostgreSQL.
package main

import (
	"flag"
	"fmt"
	"os"

	"api-pacs/module/inference/infrastructure/service/inventory"
)

func main() {
	site := flag.String("site", "", "required site alias matching the input envelope")
	flag.Parse()
	if *site == "" || flag.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "usage: model-inventory -site ALIAS < snapshot.json")
		os.Exit(2)
	}
	complete, err := inventory.Run(*site, os.Stdin, os.Stdout)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	if !complete {
		os.Exit(1)
	}
}
