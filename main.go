// Command cert-manager-webhook-hostup serves the Hostup DNS-01 solver to
// cert-manager as an extension API server.
package main

import (
	"os"

	"github.com/cert-manager/cert-manager/pkg/acme/webhook/cmd"

	"github.com/AnteLund/cert-manager-webhook-hostup/internal/solver"
)

func main() {
	groupName := os.Getenv("GROUP_NAME")
	if groupName == "" {
		panic("GROUP_NAME must be specified")
	}
	cmd.RunWebhookServer(groupName, solver.New(nil, nil))
}
