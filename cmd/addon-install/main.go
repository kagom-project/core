// addon-install stages a trusted local distribution without activating it.
package main

import (
	"flag"
	"fmt"
	"log"
	"os"

	"github.com/kagom-project/core/internal/addonmanager"
)

func main() {
	root := flag.String("root", "", "dedicated addon installation directory")
	archive := flag.String("zip", "", "trusted local addon distribution")
	flag.Parse()
	if *root == "" || *archive == "" {
		flag.Usage()
		os.Exit(2)
	}
	manifest, err := addonmanager.InstallZIP(*root, *archive)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(manifest)
}
