package vm

import (
	"errors"
	"fmt"

	"github.com/lima-vm/lima/v2/pkg/limatype"
)

// ErrNetworkOpen is returned by Start for a VM with a network besides its own
// isolated one: the network policy (netguard) applies to the connections of
// the VM's own netstack only.
var ErrNetworkOpen = errors.New("agent-vm starts no VM with a network besides its own")

// NetworkConfined fails when cfg gives the guest a network of Lima's `networks`
// (a shared usernet, a socket, vzNAT, a vmnet one), or a VM type other than
// QEMU and vz (WSL2, HCS, an external driver, which have networks of their
// own): its traffic does not go through the netstack that the policy is
// applied to.
func NetworkConfined(cfg *limatype.LimaYAML) error {
	switch {
	case cfg.VMType == nil:
		return fmt.Errorf("%w: its VM type is not known", ErrNetworkOpen)
	case *cfg.VMType != limatype.QEMU && *cfg.VMType != limatype.VZ:
		return fmt.Errorf("%w: vmType %q has a network of its own", ErrNetworkOpen, *cfg.VMType)
	}
	for i, n := range cfg.Networks {
		what := "a network"
		switch {
		case n.Lima != "":
			what = fmt.Sprintf("the shared network %q", n.Lima)
		case n.Socket != "":
			what = fmt.Sprintf("the socket %q", n.Socket)
		case n.VZNAT != nil && *n.VZNAT:
			what = "vzNAT"
		}
		return fmt.Errorf("%w: networks[%d] is %s", ErrNetworkOpen, i, what)
	}
	return nil
}
