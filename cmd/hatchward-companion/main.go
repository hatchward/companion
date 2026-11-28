// Command hatchward-companion is the helper inside a Hatchward companion
// image: `hatchward-companion configure`
// reads the broker's secret on stdin, `hatchward-companion ready` gates the
// agent's start, and, invoked as `hatchward-channel <endpoint>`, it carries one
// `C` channel; invoked as `hatchward-channel` with no endpoint, one `P`
// channel from the companion-side gateway to the runner's proxy. It is built
// into companion images, never run by the runner itself. README.md documents
// the contract for image authors.
package main

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/hatchward/companion/companionhelper"
)

func main() {
	os.Exit(run(filepath.Base(os.Args[0]), os.Args[1:]))
}

// The broker an image implements is fixed by its HATCHWARD_COMPANION_BROKER,
// never chosen by a caller: ssh-agent is the built-in broker's image, and
// custom any image built on this helper for a custom broker.
const (
	brokerSSHAgent = "ssh-agent"
	brokerCustom   = "custom"
)

func run(name string, args []string) int {
	if name == "hatchward-channel" {
		return channel(args)
	}
	if len(args) == 0 {
		return usage()
	}
	broker := os.Getenv("HATCHWARD_COMPANION_BROKER")
	if broker != brokerSSHAgent && broker != brokerCustom {
		fmt.Fprintln(os.Stderr, "hatchward-companion: unsupported broker")
		return 2
	}
	switch args[0] {
	case "configure":
		if broker == brokerCustom {
			return companionhelper.RunCustomConfigure(os.Stdin)
		}
		return companionhelper.RunSSHAgentConfigure(os.Stdin)
	case "ready":
		if broker == brokerCustom {
			return companionhelper.RunCustomReady()
		}
		return companionhelper.RunSSHAgentReady()
	case "gateway":
		if broker == brokerCustom && len(args) == 1 {
			return companionhelper.RunGateway()
		}
	case "channel":
		return channel(args[1:])
	}
	return usage()
}

// channel is `hatchward-channel [endpoint]`: with an endpoint, one C channel
// to it; with none, one P channel for the companion-side gateway.
func channel(args []string) int {
	if len(args) == 0 {
		return companionhelper.RunProxyChannel(companionhelper.GatewayDir)
	}
	return companionhelper.RunChannel(args)
}

func usage() int {
	fmt.Fprintln(os.Stderr, "usage: hatchward-companion configure|ready|gateway|channel [endpoint]")
	return 2
}
