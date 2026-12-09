package main

import (
	"errors"
	"os"

	"github.com/openshift-online/gcp-hcp-ctl/internal/exit"
	osdcli "github.com/openshift-online/gcp-hcp-ctl/pkg/cli"
)

func main() {
	if err := osdcli.Execute(); err != nil {
		var coded *exit.Error
		if errors.As(err, &coded) {
			os.Exit(coded.Code)
		}
		os.Exit(1)
	}
}
